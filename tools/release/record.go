package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
)

// published are the platforms every release image is built for: the index
// must hold exactly these, so a release never ships a missing architecture
// unnoticed.
var published = []string{"linux/amd64", "linux/arm64"}

type inputs struct{ version, commit, image, digest string }

// record is release.json. It holds no time, run or machine, so the same
// build always writes the same bytes.
type record struct {
	Schema   int      `json:"schema"`
	Version  string   `json:"version"`
	Commit   string   `json:"commit"`
	Image    imageRef `json:"image"`
	Contract struct {
		// SHA256 is the hash of the body GET /api/v1/contract answers.
		SHA256 string `json:"sha256"`
	} `json:"contract"`
}

type imageRef struct {
	Reference string `json:"reference"`
	// Digest is the multi-architecture index's: what to pin.
	Digest    string            `json:"digest"`
	Platforms map[string]string `json:"platforms"`
}

// maxTagLength is the longest tag a registry accepts, and so the longest version.
const maxTagLength = 128

var (
	// SemVer 2.0.0 without build metadata, which an image tag cannot carry: a
	// prerelease is dot-separated identifiers, none empty, and a number in one
	// has no leading zero.
	versionForm = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)(\.(0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*))*)?$`)
	// shortcut: SHA-1 commit ids only; widen if the repository ever uses SHA-256 objects.
	commitForm = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestForm = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// A lowercase registry, with an optional port, and a repository path: no tag
	// and no digest. shortcut: no IPv6 registry address, nobody pushes to one.
	imageForm = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*(:[0-9]+)?(/[a-z0-9]+(([._]|__|-+)[a-z0-9]+)*)+$`)
)

// check refuses a version, commit or image that would write a record nobody
// could pin or rebuild from. The release workflow runs it before the build
// pushes anything.
func (in inputs) check() error {
	switch {
	case !versionForm.MatchString(in.version):
		return fmt.Errorf("version %q is not a SemVer version without build metadata, such as 1.2.3 or 1.2.3-rc.1, and without a leading v", in.version)
	case len(in.version) > maxTagLength:
		return fmt.Errorf("version %q is longer than the %d characters of an image tag", in.version, maxTagLength)
	case !commitForm.MatchString(in.commit):
		return fmt.Errorf("commit %q is not a 40-character lowercase git commit id", in.commit)
	case !imageForm.MatchString(in.image):
		return fmt.Errorf("image %q is not a lowercase registry and repository without a tag or digest, such as ghcr.io/owner/jellyscale", in.image)
	}
	return nil
}

// build returns the files to attach to the release, by name, and a summary of
// them. The index and the contract are copied byte for byte, so the hash of
// each file is the image digest and the contract hash the record names, and
// SHA256SUMS lets anyone check that without a registry.
func build(in inputs, index, contract []byte) (files map[string][]byte, summary string, err error) {
	if err := in.check(); err != nil {
		return nil, "", err
	}
	// Equal to a hash, so a digest that is not one is refused here too.
	if got := "sha256:" + hexSum(index); got != in.digest {
		return nil, "", fmt.Errorf("the registry's index for %s hashes to %s, not the %q the build pushed", in.image, got, in.digest)
	}
	platforms, err := platformDigests(index, published)
	if err != nil {
		return nil, "", err
	}
	rec := record{Schema: 1, Version: in.version, Commit: in.commit}
	rec.Image = imageRef{Reference: in.image + ":" + in.version, Digest: in.digest, Platforms: platforms}
	rec.Contract.SHA256 = hexSum(contract)
	encoded, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return nil, "", err
	}
	files = map[string][]byte{
		"release.json":     append(encoded, '\n'),
		"image-index.json": index,
		"contract.json":    contract,
	}
	files["SHA256SUMS"] = checksums(files)
	return files, summarize(rec, in.image), nil
}

// What the index and the images in it may be, in the OCI form BuildKit pushes
// and the Docker form older tools do.
var (
	indexTypes    = []string{"application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json"}
	manifestTypes = []string{"application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json"}
)

// platformDigests reads the digest of the image of each of platforms from the
// index. A build that pushes with attestations adds entries for them,
// annotated as such and for the platform unknown/unknown; those are not images
// and are skipped. Anything else in the index that is not the image of a
// published platform, a platform twice, or one of platforms missing is an error.
func platformDigests(index []byte, platforms []string) (map[string]string, error) {
	var document struct {
		SchemaVersion int    `json:"schemaVersion"`
		MediaType     string `json:"mediaType"`
		Manifests     []struct {
			MediaType   string            `json:"mediaType"`
			Digest      string            `json:"digest"`
			Annotations map[string]string `json:"annotations"`
			Platform    struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
				Variant      string `json:"variant"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(index, &document); err != nil {
		return nil, fmt.Errorf("the image index is not JSON: %w", err)
	}
	if document.SchemaVersion != 2 || !slices.Contains(indexTypes, document.MediaType) {
		return nil, fmt.Errorf("the image index has schemaVersion %d and mediaType %q, not schemaVersion 2 and one of %s", document.SchemaVersion, document.MediaType, strings.Join(indexTypes, ", "))
	}
	found := map[string]string{}
	for _, manifest := range document.Manifests {
		platform := manifest.Platform.OS + "/" + manifest.Platform.Architecture
		if manifest.Annotations["vnd.docker.reference.type"] == "attestation-manifest" {
			if platform != "unknown/unknown" {
				return nil, fmt.Errorf("the image index holds an attestation for %s, not for unknown/unknown", platform)
			}
			continue
		}
		// An arm64 image may say v8; no published platform has another variant.
		switch variant := manifest.Platform.Variant; {
		case !slices.Contains(published, platform):
			return nil, fmt.Errorf("the image index holds an image for %s, which is not one of %s", platform, strings.Join(published, ", "))
		case !slices.Contains(manifestTypes, manifest.MediaType):
			return nil, fmt.Errorf("the image index's %s image has the mediaType %q, not one of %s", platform, manifest.MediaType, strings.Join(manifestTypes, ", "))
		case variant != "" && (platform != "linux/arm64" || variant != "v8"):
			return nil, fmt.Errorf("the image index's %s image has the variant %q", platform, variant)
		case found[platform] != "":
			return nil, fmt.Errorf("the image index holds two images for %s", platform)
		case !digestForm.MatchString(manifest.Digest):
			return nil, fmt.Errorf("the image index's %s image has the digest %q", platform, manifest.Digest)
		}
		found[platform] = manifest.Digest
	}
	for _, platform := range platforms {
		if found[platform] == "" {
			return nil, fmt.Errorf("the image index holds no image for %s", platform)
		}
	}
	return found, nil
}

// checksums is a SHA256SUMS that sha256sum -c accepts: one line a file, in
// name order, and nothing else, since not every sha256sum skips comments.
func checksums(files map[string][]byte) []byte {
	var sums strings.Builder
	for _, name := range slices.Sorted(maps.Keys(files)) {
		fmt.Fprintf(&sums, "%s  %s\n", hexSum(files[name]), name)
	}
	return []byte(sums.String())
}

func summarize(rec record, repository string) string {
	var text strings.Builder
	fmt.Fprintf(&text, "### jellyscale %s\n\n", rec.Version)
	fmt.Fprintf(&text, "Pin the image by digest: `%s@%s`\n\n", repository, rec.Image.Digest)
	text.WriteString("| | |\n|---|---|\n")
	fmt.Fprintf(&text, "| Commit | `%s` |\n", rec.Commit)
	fmt.Fprintf(&text, "| Image index, all platforms | `%s` |\n", rec.Image.Digest)
	for _, platform := range published {
		fmt.Fprintf(&text, "| %s | `%s` |\n", platform, rec.Image.Platforms[platform])
	}
	fmt.Fprintf(&text, "| Served contract, SHA-256 | `%s` |\n", rec.Contract.SHA256)
	return text.String()
}

func hexSum(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}
