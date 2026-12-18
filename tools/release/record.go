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

var (
	versionForm = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z][0-9A-Za-z.-]*)?$`)
	// shortcut: SHA-1 commit ids only; widen if the repository ever uses SHA-256 objects.
	commitForm = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestForm = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	imageForm  = regexp.MustCompile(`^[^\s@]+$`)
)

// check refuses an input that would write a record nobody could pin or
// rebuild from. The version is a tag-safe semantic version without build
// metadata, which an image tag cannot carry.
func (in inputs) check() error {
	switch {
	case !versionForm.MatchString(in.version):
		return fmt.Errorf("version %q is not a version like 1.2.3 or 1.2.3-rc.1 (without a leading v)", in.version)
	case !commitForm.MatchString(in.commit):
		return fmt.Errorf("commit %q is not a 40-character lowercase git commit id", in.commit)
	case !imageForm.MatchString(in.image):
		return fmt.Errorf("image %q is not a repository such as ghcr.io/owner/jellyscale", in.image)
	case !digestForm.MatchString(in.digest):
		return fmt.Errorf("digest %q is not sha256: and 64 lowercase hex characters", in.digest)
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
	if got := "sha256:" + hexSum(index); got != in.digest {
		return nil, "", fmt.Errorf("the registry's index for %s hashes to %s, not the %s the build pushed", in.image, got, in.digest)
	}
	platforms, err := platformDigests(index)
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

// platformDigests reads the digest of each published platform's image from
// the index. A build that pushes with attestations adds entries for them,
// annotated as such; those are not images and are skipped. Any other entry
// that is not one of the published platforms, a platform twice, or a platform
// missing is an error.
func platformDigests(index []byte) (map[string]string, error) {
	var document struct {
		Manifests []struct {
			Digest      string            `json:"digest"`
			Annotations map[string]string `json:"annotations"`
			Platform    struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal(index, &document); err != nil {
		return nil, fmt.Errorf("the image index is not JSON: %w", err)
	}
	found := map[string]string{}
	for _, manifest := range document.Manifests {
		if manifest.Annotations["vnd.docker.reference.type"] == "attestation-manifest" {
			continue
		}
		// A variant such as arm64's v8 is not told apart: one image per platform.
		platform := manifest.Platform.OS + "/" + manifest.Platform.Architecture
		switch {
		case !slices.Contains(published, platform):
			return nil, fmt.Errorf("the image index holds an image for %s, which is not one of %s", platform, strings.Join(published, ", "))
		case found[platform] != "":
			return nil, fmt.Errorf("the image index holds two images for %s", platform)
		case !digestForm.MatchString(manifest.Digest):
			return nil, fmt.Errorf("the image index's %s image has the digest %q", platform, manifest.Digest)
		}
		found[platform] = manifest.Digest
	}
	for _, platform := range published {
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
