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
	got, err := platformDigests([]byte(buildxIndex))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"linux/amd64": buildxAMD64Digest, "linux/arm64": buildxARM64Digest}
	if !maps.Equal(got, want) {
		t.Errorf("platform digests = %v, want %v", got, want)
	}
}

func digestOf(c byte) string { return "sha256:" + strings.Repeat(string(c), 64) }

func image(os, arch, digest, variant string) string {
	if variant != "" {
		variant = fmt.Sprintf(`,"variant":%q`, variant)
	}
	return fmt.Sprintf(`{"digest":%q,"platform":{"os":%q,"architecture":%q%s}}`, digest, os, arch, variant)
}

func indexOf(entries ...string) []byte {
	return []byte(`{"manifests":[` + strings.Join(entries, ",") + `]}`)
}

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
		"one image, not an index":   {[]byte(`{"config":{}}`), "no image for linux/amd64"},
		"something that is no JSON": {[]byte("not json"), "not JSON"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := platformDigests(test.index)
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Errorf("error = %v, want one naming %q", err, test.want)
			}
		})
	}
}

func TestAVariantDoesNotMakeAPlatformAnotherPlatform(t *testing.T) {
	got, err := platformDigests(indexOf(image("linux", "amd64", digestOf('a'), ""), image("linux", "arm64", digestOf('b'), "v8")))
	if err != nil {
		t.Fatal(err)
	}
	if got["linux/arm64"] != digestOf('b') {
		t.Errorf("linux/arm64 = %q, want the v8 image's digest", got["linux/arm64"])
	}
}

func TestInputsThatCouldNotBePinnedOrRebuiltAreRefused(t *testing.T) {
	for _, version := range []string{"1.2.3", "0.0.0-0123abcd", "10.20.30-rc.1"} {
		in := goodInputs()
		in.version = version
		if err := in.check(); err != nil {
			t.Errorf("version %q refused: %v", version, err)
		}
	}
	for name, change := range map[string]func(*inputs){
		"a leading v":              func(in *inputs) { in.version = "v1.2.3" },
		"two numbers":              func(in *inputs) { in.version = "1.2" },
		"a name":                   func(in *inputs) { in.version = "latest" },
		"build metadata":           func(in *inputs) { in.version = "1.2.3+build" },
		"a leading zero":           func(in *inputs) { in.version = "01.2.3" },
		"an empty prerelease":      func(in *inputs) { in.version = "1.2.3-" },
		"an abbreviated commit":    func(in *inputs) { in.commit = testCommit[:12] },
		"an upper-case commit":     func(in *inputs) { in.commit = strings.ToUpper(testCommit) },
		"no image":                 func(in *inputs) { in.image = "" },
		"an image with a digest":   func(in *inputs) { in.image = "ghcr.io/example/jellyscale@" + buildxIndexDigest },
		"a digest without sha256:": func(in *inputs) { in.digest = strings.TrimPrefix(buildxIndexDigest, "sha256:") },
		"a short digest":           func(in *inputs) { in.digest = buildxIndexDigest[:30] },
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
		"another index":   {buildxIndex, digestOf('f')},
		"a changed index": {tampered, buildxIndexDigest},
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

func TestAnAnswerThatIsNotAnOKIsNotHashedAsTheContract(t *testing.T) {
	for name, handler := range map[string]http.Handler{
		"not found": http.NotFoundHandler(),
		"unavailable": http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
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

func TestRunWritesTheReleaseFilesAndPrintsTheirSummary(t *testing.T) {
	dir := t.TempDir()
	indexFile, out := filepath.Join(dir, "index.json"), filepath.Join(dir, "release")
	if err := os.WriteFile(indexFile, []byte(buildxIndex), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"-version", "1.2.3", "-commit", testCommit, "-image", "ghcr.io/example/jellyscale", "-digest", buildxIndexDigest, "-index", indexFile, "-out", out}
	var stdout strings.Builder
	if err := run(args, &stdout); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(stdout.String(), "ghcr.io/example/jellyscale@"+buildxIndexDigest) {
		t.Errorf("the summary does not name the image to pin:\n%s", stdout.String())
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
	dir := t.TempDir()
	indexFile, out := filepath.Join(dir, "index.json"), filepath.Join(dir, "release")
	if err := os.WriteFile(indexFile, []byte(buildxIndex), 0o644); err != nil {
		t.Fatal(err)
	}
	args := []string{"-version", "1.2.3", "-commit", testCommit, "-image", "ghcr.io/example/jellyscale", "-digest", digestOf('f'), "-index", indexFile, "-out", out}
	if err := run(args, io.Discard); err == nil {
		t.Fatal("run accepted an index that does not hash to the digest")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Errorf("the output directory exists after a failed run (%v)", err)
	}
	if err := run(nil, io.Discard); err == nil {
		t.Error("run accepted no arguments")
	}
}
