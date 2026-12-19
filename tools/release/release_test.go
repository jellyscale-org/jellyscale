package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	servercontract "jellyscale/internal/contract"
)

const testCommit = "0123456789abcdef0123456789abcdef01234567"

func goodInputs() inputs {
	return inputs{version: "1.2.3", commit: testCommit, image: "ghcr.io/example/jellyscale", digest: buildxIndexDigest}
}

// contractOverHTTP downloads the contract the way a client does, from the
// server's own handler on a real listener.
func contractOverHTTP(t *testing.T) []byte {
	t.Helper()
	server, err := servercontract.New(&servercontract.Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	listener := httptest.NewServer(server)
	t.Cleanup(listener.Close)
	response, err := http.Get(listener.URL + "/api/v1/contract")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("the contract answered %d", response.StatusCode)
	}
	return body
}

func TestAttestationEntriesAreSkippedAndBothPublishedPlatformsAreFound(t *testing.T) {
	got, err := platformDigests([]byte(buildxIndex), published)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"linux/amd64": buildxAMD64Digest, "linux/arm64": buildxARM64Digest}
	if !maps.Equal(got, want) {
		t.Errorf("platform digests = %v, want %v", got, want)
	}
}

const (
	ociIndex       = "application/vnd.oci.image.index.v1+json"
	ociManifest    = "application/vnd.oci.image.manifest.v1+json"
	dockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
	dockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
)

func digestOf(c byte) string { return "sha256:" + strings.Repeat(string(c), 64) }

// entry is one manifest of an index.
func entry(mediaType, os, arch, digest, variant string) string {
	if variant != "" {
		variant = fmt.Sprintf(`,"variant":%q`, variant)
	}
	return fmt.Sprintf(`{"mediaType":%q,"digest":%q,"platform":{"os":%q,"architecture":%q%s}}`, mediaType, digest, os, arch, variant)
}

func image(os, arch, digest, variant string) string {
	return entry(ociManifest, os, arch, digest, variant)
}

// attestation is the entry BuildKit adds for an image's provenance.
func attestation(os, arch, digest string) string {
	return fmt.Sprintf(`{"mediaType":%q,"digest":%q,"annotations":{"vnd.docker.reference.type":"attestation-manifest"},"platform":{"os":%q,"architecture":%q}}`, ociManifest, digest, os, arch)
}

func indexWith(schemaVersion int, mediaType string, entries ...string) []byte {
	return []byte(fmt.Sprintf(`{"schemaVersion":%d,"mediaType":%q,"manifests":[%s]}`, schemaVersion, mediaType, strings.Join(entries, ",")))
}

func indexOf(entries ...string) []byte { return indexWith(2, ociIndex, entries...) }

func TestAnIndexOfAnythingButTheTwoPublishedPlatformsIsRefused(t *testing.T) {
	amd64, arm64 := image("linux", "amd64", digestOf('a'), ""), image("linux", "arm64", digestOf('b'), "")
	for name, test := range map[string]struct {
		index []byte
		want  string
	}{
		"no arm64":                  {indexOf(amd64), "no image for linux/arm64"},
		"no amd64":                  {indexOf(arm64), "no image for linux/amd64"},
		"a platform twice":          {indexOf(amd64, arm64, amd64), "two images for linux/amd64"},
		"an unpublished platform":   {indexOf(amd64, arm64, image("linux", "s390x", digestOf('c'), "")), "linux/s390x"},
		"an unannotated unknown":    {indexOf(amd64, arm64, image("unknown", "unknown", digestOf('c'), "")), "unknown/unknown"},
		"a digest that is no hash":  {indexOf(amd64, image("linux", "arm64", "sha256:b", "")), "linux/arm64 image has the digest"},
		"something that is no JSON": {[]byte("not json"), "not JSON"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := platformDigests(test.index, published)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("error = %v, want one naming %q", err, test.want)
			}
		})
	}
}

func TestADocumentThatIsNotAnIndexOfImagesIsRefused(t *testing.T) {
	amd64, arm64 := image("linux", "amd64", digestOf('a'), ""), image("linux", "arm64", digestOf('b'), "")
	for name, test := range map[string]struct {
		index []byte
		want  string
	}{
		"one image, not an index":       {[]byte(`{"config":{}}`), "schemaVersion 0"},
		"a version 1 index":             {indexWith(1, ociIndex, amd64, arm64), "schemaVersion 1"},
		"an image manifest as an index": {indexWith(2, ociManifest, amd64, arm64), ociManifest},
		"any other media type":          {indexWith(2, "application/json", amd64, arm64), "application/json"},
		"no media type":                 {indexWith(2, "", amd64, arm64), `mediaType ""`},
		"an image that is an index":     {indexOf(amd64, entry(ociIndex, "linux", "arm64", digestOf('b'), "")), "linux/arm64 image has the mediaType"},
		"an image of no media type":     {indexOf(entry("", "linux", "amd64", digestOf('a'), ""), arm64), "linux/amd64 image has the mediaType"},
		"an attestation for a real platform": {
			indexOf(amd64, arm64, attestation("linux", "amd64", digestOf('c'))), "attestation for linux/amd64",
		},
		"an attestation for no architecture": {
			indexOf(amd64, arm64, attestation("unknown", "arm64", digestOf('c'))), "attestation for unknown/arm64",
		},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := platformDigests(test.index, published)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("error = %v, want one naming %q", err, test.want)
			}
		})
	}
}

func TestOnlyAnArm64VariantOfV8IsAccepted(t *testing.T) {
	amd64, arm64 := image("linux", "amd64", digestOf('a'), ""), image("linux", "arm64", digestOf('b'), "")
	got, err := platformDigests(indexOf(amd64, image("linux", "arm64", digestOf('b'), "v8")), published)
	if err != nil || got["linux/arm64"] != digestOf('b') {
		t.Errorf("an arm64 v8 image: digests %v, error %v; want it read as linux/arm64", got, err)
	}
	for name, index := range map[string][]byte{
		"arm64 v7":  indexOf(amd64, image("linux", "arm64", digestOf('b'), "v7")),
		"amd64 v2":  indexOf(image("linux", "amd64", digestOf('a'), "v2"), arm64),
		"amd64 v8":  indexOf(image("linux", "amd64", digestOf('a'), "v8"), arm64),
		"arm64 V8":  indexOf(amd64, image("linux", "arm64", digestOf('b'), "V8")),
		"arm64 v8x": indexOf(amd64, image("linux", "arm64", digestOf('b'), "v8x")),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := platformDigests(index, published); err == nil || !strings.Contains(err.Error(), "variant") {
				t.Errorf("error = %v, want one refusing the variant", err)
			}
		})
	}
}

func TestAnIndexInDockerFormIsRead(t *testing.T) {
	got, err := platformDigests(indexWith(2, dockerList,
		entry(dockerManifest, "linux", "amd64", digestOf('a'), ""), entry(dockerManifest, "linux", "arm64", digestOf('b'), "")), published)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"linux/amd64": digestOf('a'), "linux/arm64": digestOf('b')}; !maps.Equal(got, want) {
		t.Errorf("platform digests = %v, want %v", got, want)
	}
}

func TestInputsThatCouldNotBePinnedOrRebuiltAreRefused(t *testing.T) {
	longest := "1.2.3-" + strings.Repeat("a", maxTagLength-len("1.2.3-"))
	for _, version := range []string{
		"1.2.3", "0.0.0-g0123abcd", "10.20.30-rc.1", "1.2.3-0", "1.0.0-alpha.1", "1.0.0-0.3.7", "1.0.0-x.7.z.92", "1.0.0-x-y-z.--", longest,
	} {
		in := goodInputs()
		in.version = version
		if err := in.check(); err != nil {
			t.Errorf("version %q refused: %v", version, err)
		}
	}
	for _, repository := range []string{
		"ghcr.io/example/jellyscale", "localhost:5000/jellyscale", "registry.example.org:5000/team/jelly_scale-v2.x",
	} {
		in := goodInputs()
		in.image = repository
		if err := in.check(); err != nil {
			t.Errorf("image %q refused: %v", repository, err)
		}
	}
	for name, change := range map[string]func(*inputs){
		"a leading v":                func(in *inputs) { in.version = "v1.2.3" },
		"two numbers":                func(in *inputs) { in.version = "1.2" },
		"a name":                     func(in *inputs) { in.version = "latest" },
		"build metadata":             func(in *inputs) { in.version = "1.2.3+build" },
		"a leading zero":             func(in *inputs) { in.version = "01.2.3" },
		"an empty prerelease":        func(in *inputs) { in.version = "1.2.3-" },
		"a numeric prerelease 01":    func(in *inputs) { in.version = "1.2.3-01" },
		"a numeric identifier 01":    func(in *inputs) { in.version = "1.2.3-rc.01" },
		"an empty identifier":        func(in *inputs) { in.version = "1.2.3-rc..1" },
		"a trailing dot":             func(in *inputs) { in.version = "1.2.3-rc." },
		"a leading dot":              func(in *inputs) { in.version = "1.2.3-.rc" },
		"a space":                    func(in *inputs) { in.version = "1.2.3-rc 1" },
		"a version too long to tag":  func(in *inputs) { in.version = longest + "a" },
		"an abbreviated commit":      func(in *inputs) { in.commit = testCommit[:12] },
		"an upper-case commit":       func(in *inputs) { in.commit = strings.ToUpper(testCommit) },
		"no image":                   func(in *inputs) { in.image = "" },
		"an image with a digest":     func(in *inputs) { in.image = "ghcr.io/example/jellyscale@" + buildxIndexDigest },
		"an image with a tag":        func(in *inputs) { in.image = "ghcr.io/example/jellyscale:latest" },
		"an image with two tags":     func(in *inputs) { in.image = "ghcr.io/example/jellyscale:1.2.3:latest" },
		"an upper-case repository":   func(in *inputs) { in.image = "ghcr.io/Example/jellyscale" },
		"no registry":                func(in *inputs) { in.image = "jellyscale" },
		"no repository":              func(in *inputs) { in.image = "ghcr.io/" },
		"an empty path component":    func(in *inputs) { in.image = "ghcr.io//jellyscale" },
		"a trailing slash":           func(in *inputs) { in.image = "ghcr.io/example/" },
		"a space in the repository":  func(in *inputs) { in.image = "ghcr.io/example/jelly scale" },
		"a separator that starts it": func(in *inputs) { in.image = "ghcr.io/example/-jellyscale" },
	} {
		t.Run(name, func(t *testing.T) {
			in := goodInputs()
			change(&in)
			if in.check() == nil {
				t.Errorf("%+v accepted", in)
			}
		})
	}
}

func TestAnIndexThatDoesNotHashToTheBuildDigestIsRefused(t *testing.T) {
	// One platform renamed: still an index the parser would take if the hash were not checked first.
	tampered := strings.Replace(buildxIndex, `"arm64"`, `"arm65"`, 1)
	for name, test := range map[string]struct {
		index  string
		digest string
	}{
		"another index":            {buildxIndex, digestOf('f')},
		"a changed index":          {tampered, buildxIndexDigest},
		"a digest without sha256:": {buildxIndex, strings.TrimPrefix(buildxIndexDigest, "sha256:")},
		"a short digest":           {buildxIndex, buildxIndexDigest[:30]},
		"no digest":                {buildxIndex, ""},
	} {
		t.Run(name, func(t *testing.T) {
			in := goodInputs()
			in.digest = test.digest
			_, _, err := build(in, []byte(test.index), []byte("{}"))
			if err == nil || !strings.Contains(err.Error(), "hashes to") {
				t.Errorf("error = %v, want one saying the index hashes to another digest", err)
			}
		})
	}
}

func TestTheReleaseFilesCheckThemselves(t *testing.T) {
	document := contractOverHTTP(t)
	files, summary, err := build(goodInputs(), []byte(buildxIndex), document)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := slices.Sorted(maps.Keys(files)), []string{"SHA256SUMS", "contract.json", "image-index.json", "release.json"}; !slices.Equal(got, want) {
		t.Fatalf("files = %v, want %v", got, want)
	}
	if !bytes.Equal(files["image-index.json"], []byte(buildxIndex)) || !bytes.Equal(files["contract.json"], document) {
		t.Error("the index and the contract are not copied byte for byte")
	}

	// What sha256sum -c does: every file but SHA256SUMS has exactly one line, naming its hash.
	var named []string
	for _, line := range strings.Split(strings.TrimSuffix(string(files["SHA256SUMS"]), "\n"), "\n") {
		sum, name, ok := strings.Cut(line, "  ")
		if !ok || sum != hexSum(files[name]) {
			t.Errorf("SHA256SUMS line %q does not hold the hash of the file it names", line)
		}
		named = append(named, name)
	}
	if want := []string{"contract.json", "image-index.json", "release.json"}; !slices.Equal(named, want) {
		t.Errorf("SHA256SUMS names %v, want %v", named, want)
	}

	// Anyone can tie the record's claims to the files that carry them.
	wantRecord := fmt.Sprintf(`{
  "schema": 1,
  "version": "1.2.3",
  "commit": %q,
  "image": {
    "reference": "ghcr.io/example/jellyscale:1.2.3",
    "digest": %q,
    "platforms": {
      "linux/amd64": %q,
      "linux/arm64": %q
    }
  },
  "contract": {
    "sha256": %q
  }
}
`, testCommit, "sha256:"+hexSum(files["image-index.json"]), buildxAMD64Digest, buildxARM64Digest, hexSum(files["contract.json"]))
	if got := string(files["release.json"]); got != wantRecord {
		t.Errorf("release.json:\n%s\nwant:\n%s", got, wantRecord)
	}
	for _, want := range []string{
		"ghcr.io/example/jellyscale@" + buildxIndexDigest, testCommit, buildxAMD64Digest, buildxARM64Digest, hexSum(document),
	} {
		if !strings.Contains(summary, want) {
			t.Errorf("the summary does not show %s:\n%s", want, summary)
		}
	}
}

func TestTheSameBuildWritesTheSameBytes(t *testing.T) {
	document := contractOverHTTP(t)
	first, firstSummary, err := build(goodInputs(), []byte(buildxIndex), document)
	if err != nil {
		t.Fatal(err)
	}
	// Map order is random per range, so one repeat could agree by luck.
	for range 20 {
		again, againSummary, err := build(goodInputs(), []byte(buildxIndex), document)
		if err != nil {
			t.Fatal(err)
		}
		if againSummary != firstSummary || !maps.EqualFunc(first, again, bytes.Equal) {
			t.Fatal("building the same release twice wrote different bytes")
		}
	}
}

func TestAnAnswerThatIsNotAContractDocumentIsNotHashedAsTheContract(t *testing.T) {
	// The server not yet ready: its refusal is JSON too, so only the status tells it from the contract.
	unready, err := servercontract.New(&servercontract.Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	refusal := func(status int) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"reason":"refused"}`))
		})
	}
	for name, handler := range map[string]http.Handler{
		"a server that is not ready": unready,
		"a JSON not found":           refusal(http.StatusNotFound),
		"a JSON unavailable":         refusal(http.StatusServiceUnavailable),
		"an empty answer":            http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}),
		"an answer that is not JSON": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("<html>welcome</html>"))
		}),
		"JSON cut short": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"openapi":"3.1.0","paths":{`))
		}),
	} {
		t.Run(name, func(t *testing.T) {
			if body, err := served(handler, "/api/v1/contract"); err == nil {
				t.Errorf("served %q as the contract", body)
			}
		})
	}
}

func TestTheContractIsTheDocumentAClientDownloads(t *testing.T) {
	got, err := servedContract()
	if err != nil {
		t.Fatal(err)
	}
	if want := contractOverHTTP(t); !bytes.Equal(got, want) {
		t.Errorf("the in-process contract is %d bytes with hash %s; a client downloads %d bytes with hash %s", len(got), hexSum(got), len(want), hexSum(want))
	}
}

// indexIn writes the fixture index into a fresh directory.
func indexIn(t *testing.T) (dir, indexFile string) {
	t.Helper()
	dir = t.TempDir()
	indexFile = filepath.Join(dir, "index.json")
	if err := os.WriteFile(indexFile, []byte(buildxIndex), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, indexFile
}

func releaseArgs(indexFile, out, digest string) []string {
	return []string{"-version", "1.2.3", "-commit", testCommit, "-image", "ghcr.io/example/jellyscale", "-digest", digest, "-index", indexFile, "-out", out}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, item := range entries {
		found = append(found, item.Name())
	}
	return found
}

func TestRunWritesTheReleaseFilesAndPrintsTheirSummary(t *testing.T) {
	dir, indexFile := indexIn(t)
	out := filepath.Join(dir, "release")
	var summary strings.Builder
	if err := run(releaseArgs(indexFile, out, buildxIndexDigest), &summary); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(summary.String(), "ghcr.io/example/jellyscale@"+buildxIndexDigest) {
		t.Errorf("the summary does not name the image to pin:\n%s", summary.String())
	}
	if got, want := names(t, out), []string{"SHA256SUMS", "contract.json", "image-index.json", "release.json"}; !slices.Equal(got, want) {
		t.Errorf("the output directory holds %v, want %v", got, want)
	}
	if got, want := names(t, dir), []string{"index.json", "release"}; !slices.Equal(got, want) {
		t.Errorf("beside the output directory there is %v, want %v: no staging left behind", got, want)
	}
	index, err := os.ReadFile(filepath.Join(out, "image-index.json"))
	if err != nil || string(index) != buildxIndex {
		t.Errorf("image-index.json = %q, %v; want the index as given", index, err)
	}
	written, err := os.ReadFile(filepath.Join(out, "contract.json"))
	if err != nil || !bytes.Equal(written, contractOverHTTP(t)) {
		t.Errorf("contract.json is not the document a client downloads (%v)", err)
	}
	var record record
	recordFile, err := os.ReadFile(filepath.Join(out, "release.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(recordFile, &record); err != nil || record.Contract.SHA256 != hexSum(written) {
		t.Errorf("release.json holds contract hash %q (%v), want the hash of contract.json", record.Contract.SHA256, err)
	}
}

func TestRunWritesNothingWhenACheckFails(t *testing.T) {
	dir, indexFile := indexIn(t)
	if err := run(releaseArgs(indexFile, filepath.Join(dir, "release"), digestOf('f')), io.Discard); err == nil {
		t.Fatal("run accepted an index that does not hash to the digest")
	}
	if got := names(t, dir); !slices.Equal(got, []string{"index.json"}) {
		t.Errorf("after a failed run the directory holds %v, want the index alone", got)
	}
	if err := run(nil, io.Discard); err == nil {
		t.Error("run accepted no arguments")
	}
}

func TestRunWillNotWriteIntoADirectoryThatExists(t *testing.T) {
	dir, indexFile := indexIn(t)
	out := filepath.Join(dir, "release")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "stale.json"), []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := run(releaseArgs(indexFile, out, buildxIndexDigest), io.Discard); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("error = %v, want one saying the directory already exists", err)
	}
	if got := names(t, out); !slices.Equal(got, []string{"stale.json"}) {
		t.Errorf("the existing directory now holds %v, want only what was there", got)
	}
	if got := names(t, dir); !slices.Equal(got, []string{"index.json", "release"}) {
		t.Errorf("the directory holds %v, want no staging left behind", got)
	}
}

func TestAFailedWriteLeavesNeitherTheDirectoryNorItsStaging(t *testing.T) {
	parent := t.TempDir()
	// The second name has no directory to go in, so one file may be written before the other cannot be.
	files := map[string][]byte{"release.json": []byte("{}"), "missing/SHA256SUMS": []byte("sums")}
	if err := writeNewDir(filepath.Join(parent, "release"), files); err == nil {
		t.Fatal("a file that cannot be written was reported as written")
	}
	if got := names(t, parent); len(got) != 0 {
		t.Errorf("after the failed write there is %v, want nothing", got)
	}
}

func TestCheckOnlyChecksTheInputsTheBuildNeedsBeforeItPushes(t *testing.T) {
	good := []string{"-check", "-version", "1.2.3", "-commit", testCommit, "-image", "ghcr.io/example/jellyscale"}
	var stdout strings.Builder
	if err := run(good, &stdout); err != nil || stdout.Len() != 0 {
		t.Errorf("run -check on good inputs = %v with output %q, want no error and no output", err, stdout.String())
	}
	for name, args := range map[string][]string{
		"a version a tag cannot hold": {"-check", "-version", "1.2.3+build", "-commit", testCommit, "-image", "ghcr.io/example/jellyscale"},
		"no commit":                   {"-check", "-version", "1.2.3", "-image", "ghcr.io/example/jellyscale"},
		"an image with a tag":         {"-check", "-version", "1.2.3", "-commit", testCommit, "-image", "ghcr.io/example/jellyscale:1.2.3"},
		"something besides the flags": append(slices.Clone(good), "extra"),
	} {
		t.Run(name, func(t *testing.T) {
			if err := run(args, io.Discard); err == nil {
				t.Errorf("run %v accepted", args)
			}
		})
	}
}
