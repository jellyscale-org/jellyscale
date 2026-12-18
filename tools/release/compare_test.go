package main

import (
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
)

func testRecord() record {
	rec := record{Schema: 1, Version: "1.2.3", Commit: testCommit}
	rec.Image = imageRef{Reference: "ghcr.io/example/jellyscale:1.2.3", Digest: buildxIndexDigest}
	rec.Contract.SHA256 = strings.Repeat("c", 64)
	return rec
}

// goodFacts are what a faithful image of the platform shows.
func goodFacts(rec record, platform string) facts {
	_, architecture, _ := strings.Cut(platform, "/")
	drivers := "none"
	if architecture == "amd64" {
		drivers = amd64Driver
	}
	return facts{
		architecture: seen(architecture),
		revision:     seen(rec.Commit),
		version:      seen(rec.Version),
		startsAs:     seen(encoded(imageConfig{Entrypoint: []string{"jellyscale"}, User: "1000:1000"})),
		environment:  seen(`["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"]`),
		refusal:      seen("exit 1: Not started: name the role as the first word: api, worker or stream."),
		ffmpeg:       seen("ffmpeg version 9.1-3 Copyright (c) 2000-2026 the FFmpeg developers"),
		ffprobe:      seen("ffprobe version 9.1-3 Copyright (c) 2007-2026 the FFmpeg developers"),
		capabilities: seen(strings.Join(wanted, " ")),
		drivers:      seen(drivers),
		contract:     seen("sha256:" + rec.Contract.SHA256),
	}
}

// failing is each check of the two images that fails, by name, and why.
func failing(rec record, platform string, published, rebuilt facts) map[string]string {
	failed := map[string]string{}
	for _, c := range checksFor(rec, platform, published, rebuilt) {
		if problem := c.problem(); problem != "" {
			failed[c.name] = problem
		}
	}
	return failed
}

func TestImagesThatShowWhatTheRecordNamesPassEveryCheckOnBothPlatforms(t *testing.T) {
	rec := testRecord()
	for _, platform := range published {
		if failed := failing(rec, platform, goodFacts(rec, platform), goodFacts(rec, platform)); len(failed) != 0 {
			t.Errorf("%s: faithful images fail %v", platform, failed)
		}
	}
}

func TestEachDeviationFailsTheOneCheckItBreaksOnWhicheverImageShowsIt(t *testing.T) {
	rec := testRecord()
	other := strings.Repeat("a", 40)
	for _, tc := range []struct {
		deviation string
		platform  string
		mutate    func(*facts)
		fails     string
	}{
		{"an image that runs as the other architecture", "linux/amd64", func(f *facts) { f.architecture = seen("arm64") }, "Runs as linux/amd64"},
		{"another commit", "linux/amd64", func(f *facts) { f.revision = seen(other) }, "Labelled with the recorded commit"},
		{"no commit label", "linux/arm64", func(f *facts) { f.revision = seen("") }, "Labelled with the recorded commit"},
		{"another version", "linux/amd64", func(f *facts) { f.version = seen("9.9.9") }, "Labelled with the recorded version"},
		{"another entrypoint", "linux/amd64", func(f *facts) {
			f.startsAs = seen(encoded(imageConfig{Entrypoint: []string{"sh"}, User: "1000:1000"}))
		}, "Starts the same way"},
		{"a command added to the entrypoint", "linux/amd64", func(f *facts) {
			f.startsAs = seen(encoded(imageConfig{Entrypoint: []string{"jellyscale", "api"}, User: "1000:1000"}))
		}, "Starts the same way"},
		{"root", "linux/arm64", func(f *facts) {
			f.startsAs = seen(encoded(imageConfig{Entrypoint: []string{"jellyscale"}, User: "0:0"}))
		}, "Starts the same way"},
		{"another environment", "linux/amd64", func(f *facts) { f.environment = seen(`["PATH=/bin"]`) }, "Starts with the same environment"},
		{"a server that starts with no role named", "linux/amd64", func(f *facts) { f.refusal = seen("exit 0: serving") }, "Refuses to start with no role named"},
		{"a refusal that is not the server's", "linux/arm64", func(f *facts) { f.refusal = seen("exit 1: usage: sh") }, "Refuses to start with no role named"},
		{"an older FFmpeg", "linux/amd64", func(f *facts) { f.ffmpeg = seen("ffmpeg version 8.0.1-1 Copyright") }, "FFmpeg 9.1"},
		{"an older FFprobe", "linux/arm64", func(f *facts) { f.ffprobe = seen("ffprobe version 8.0.1-1 Copyright") }, "FFprobe 9.1"},
		{"no HEVC encoder", "linux/amd64", func(f *facts) {
			f.capabilities = seen("encoder:libx264 encoder:libsvtav1 filter:subtitles hwaccel:vaapi")
		}, "Has the encoders, filter and acceleration the server needs"},
		{"no VAAPI", "linux/arm64", func(f *facts) {
			f.capabilities = seen("encoder:libx264 encoder:libx265 encoder:libsvtav1 filter:subtitles")
		}, "Has the encoders, filter and acceleration the server needs"},
		{"no Intel driver on amd64", "linux/amd64", func(f *facts) { f.drivers = seen("none") }, "Carries the same media drivers"},
		{"the Intel driver on arm64", "linux/arm64", func(f *facts) { f.drivers = seen(amd64Driver) }, "Carries the same media drivers"},
		{"another driver on arm64", "linux/arm64", func(f *facts) { f.drivers = seen("radeonsi_drv_video.so") }, "Carries the same media drivers"},
		{"another contract", "linux/amd64", func(f *facts) { f.contract = seen("sha256:" + strings.Repeat("d", 64)) }, "Serves the recorded contract"},
		{"a contract that is not shown", "linux/arm64", func(f *facts) { f.contract = seen("") }, "Serves the recorded contract"},
	} {
		for _, side := range []string{"the published image", "the rebuilt image", "both images"} {
			t.Run(tc.deviation+" in "+side, func(t *testing.T) {
				published, rebuilt := goodFacts(rec, tc.platform), goodFacts(rec, tc.platform)
				if side != "the rebuilt image" {
					tc.mutate(&published)
				}
				if side != "the published image" {
					tc.mutate(&rebuilt)
				}
				// Two images that deviate alike agree, so only a check with an absolute want fails them.
				onlyComparesThem := tc.fails == "Starts with the same environment" || tc.deviation == "another driver on arm64"
				want := []string{tc.fails}
				if side == "both images" && onlyComparesThem {
					want = nil
				}
				if got := slices.Sorted(maps.Keys(failing(rec, tc.platform, published, rebuilt))); !slices.Equal(got, want) {
					t.Errorf("failed checks = %q, want %q", got, want)
				}
			})
		}
	}
}

func TestAnImageThatShowsNothingFailsEveryCheckAndIsNamedAsTheOneThatDid(t *testing.T) {
	rec := testRecord()
	dead := errors.New("exec format error")
	var nothing facts
	for _, o := range nothing.all() {
		*o = unseen(dead)
	}
	for _, platform := range published {
		good := goodFacts(rec, platform)
		for _, side := range []string{"published", "rebuilt"} {
			t.Run(platform+" "+side, func(t *testing.T) {
				first, second := good, nothing
				if side == "published" {
					first, second = second, first
				}
				failed := failing(rec, platform, first, second)
				if want := len(checksFor(rec, platform, good, good)); len(failed) != want {
					t.Errorf("%d checks fail, want all %d: an image that cannot run must not pass", len(failed), want)
				}
				for name, problem := range failed {
					if !strings.Contains(problem, "the "+side+" image") || !strings.Contains(problem, dead.Error()) {
						t.Errorf("%s: %q does not name the %s image and why it showed nothing", name, problem, side)
					}
				}
			})
		}
		// Two images that both cannot run agree about showing nothing, and must still fail.
		if failed := failing(rec, platform, nothing, nothing); len(failed) != len(checksFor(rec, platform, good, good)) {
			t.Errorf("%s: two images that cannot run fail %d checks, want them all", platform, len(failed))
		}
	}
}

func TestOnlyTheFFmpegNineDotOneReleaseIsAccepted(t *testing.T) {
	accept := versionIs("ffmpeg")
	for line, ok := range map[string]bool{
		"ffmpeg version 9.1-3 Copyright (c) 2000-2026 the FFmpeg developers": true,
		"ffmpeg version 9.1 Copyright (c) 2000-2026 the FFmpeg developers":   true,
		"ffmpeg version 9.1":               true,
		"ffmpeg version 9.1.2-1 Copyright": true,
		"ffmpeg version 9.10-1 Copyright":  false,
		"ffmpeg version 9.0-1 Copyright":   false,
		"ffmpeg version 8.1-1 Copyright":   false,
		"ffprobe version 9.1-3 Copyright":  false,
		"":                                 false,
	} {
		if got := accept(line) == nil; got != ok {
			t.Errorf("%q accepted = %v, want %v", line, got, ok)
		}
	}
}

func TestAnImageIsOnlyEverAskedForTheDriverItsPlatformCarries(t *testing.T) {
	rec := testRecord()
	// Both arm64 images carry none, and agree: nothing to fail on.
	if failed := failing(rec, "linux/arm64", goodFacts(rec, "linux/arm64"), goodFacts(rec, "linux/arm64")); len(failed) != 0 {
		t.Errorf("arm64 images without the Intel driver fail %v", failed)
	}
	// An amd64 image without it fails even when both agree.
	none := goodFacts(rec, "linux/amd64")
	none.drivers = seen("none")
	if got := failing(rec, "linux/amd64", none, none); got["Carries the same media drivers"] == "" {
		t.Errorf("amd64 images without the Intel driver pass: %v", got)
	}
}

func TestTheReportSaysPassOrFailForEachRecordFindingPlatformAndCheck(t *testing.T) {
	rec := testRecord()
	broken := goodFacts(rec, "linux/arm64")
	broken.contract = seen("sha256:" + strings.Repeat("d", 64))
	rep := report{
		rec: rec, published: "ghcr.io/example/jellyscale@" + rec.Image.Digest, rebuilt: "localhost:5000/rebuilt@sha256:" + strings.Repeat("e", 64),
		record: []finding{{"The files are as written", ""}, {"The tag is where it was", "it moved"}},
		platforms: []platformResult{
			{"linux/amd64", checksFor(rec, "linux/amd64", goodFacts(rec, "linux/amd64"), goodFacts(rec, "linux/amd64"))},
			{"linux/arm64", checksFor(rec, "linux/arm64", goodFacts(rec, "linux/arm64"), broken)},
		},
		skipped: []string{"linux/s390x"},
	}
	text := rep.markdown()
	for _, want := range []string{
		"| The files are as written | PASS |",
		"| The tag is where it was | FAIL: it moved |",
		"| linux/amd64 | PASS |",
		"| linux/arm64 | FAIL: 1 of 11 checks failed |",
		"| linux/s390x | NOT CHECKED: it was not asked for |",
		"| Serves the recorded contract | `sha256:" + strings.Repeat("c", 64) + "` | `sha256:" + strings.Repeat("d", 64) + "` | FAIL: ",
		"not the same bytes",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the report lacks %q:\n%s", want, text)
		}
	}
	failed, total := rep.failures()
	if failed != 2 || total != 2+11+11 {
		t.Errorf("failures() = %d of %d, want 2 of 24", failed, total)
	}
}

func TestAMessageCannotBreakOrFloodTheTableItIsShownIn(t *testing.T) {
	if got, want := cell("a | b\n  c\t`d`"), "a / b c `d`"; got != want {
		t.Errorf("cell = %q, want %q", got, want)
	}
	long := cell(strings.Repeat("é", maxCell*3))
	if runes := []rune(long); len(runes) != maxCell+1 || !strings.HasSuffix(long, "…") {
		t.Errorf("a long message is %d characters long, want %d and a mark that it was cut", len(runes), maxCell+1)
	}
	if got := shown(seen("a`b")); got != "`a'b`" {
		t.Errorf("shown = %q, want a backtick inside it replaced", got)
	}
	if got := shown(seen("")); got != "(nothing)" {
		t.Errorf("shown(empty) = %q", got)
	}
	if got := shown(unseen(errors.New("x"))); got != "—" {
		t.Errorf("shown(unseen) = %q", got)
	}
}
