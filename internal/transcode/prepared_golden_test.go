package transcode

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
)

var updatePrepared = flag.Bool("update-prepared-golden", false, "rewrite testdata/prepared.golden from the code under test")

// The commands that make prepared copies. A finished copy outlives the release
// that made it, so a change here is a question about those already on disk.
func preparedGoldenCases() []goldenCase {
	sdr := playback.Spec{AudioIndex: 1, AudioBitrate: 192_000, SourceHeight: 2160}.Framed(1920, 1080, 40, "hevc")
	sdr.Prepared = true
	video := sdr
	video.AudioIndex, video.AudioBitrate = -1, 0
	mapped := sdr
	mapped.ToneMap = playback.PQ
	hevc := playback.Spec{AudioIndex: 1, AudioBitrate: 192_000, SourceHeight: 2160}.FramedHDR(3840, 2160, 153, "hevc", "hevc", playback.PQ)
	hevc.Prepared = true
	av1 := playback.Spec{AudioIndex: 1, AudioBitrate: 192_000, SourceHeight: 2160}.FramedHDR(3840, 2160, 13, "hevc", "av1", playback.PQ)
	av1.Prepared = true
	// A container that declares 30 frames a second and averages 24.
	variable := probes{start: "0.000000", fps: "30/1", avg: "24/1", outputTB: "1/30",
		first: "20.000000", later: "20.033333", grid: "-1024"}
	var cases []goldenCase
	for _, made := range []struct {
		name string
		spec playback.Spec
	}{{"1080p", sdr}, {"1080p-video-only", video}, {"1080p-hdr-to-sdr", mapped}, {"4k-hdr-hevc", hevc}, {"4k-hdr-av1", av1}} {
		cases = append(cases,
			goldenCase{name: made.name + "/from-the-start", p: atZero, spec: made.spec},
			goldenCase{name: made.name + "/restart", p: atZero, spec: made.spec, start: 5},
			goldenCase{name: made.name + "/variable-frame-rate-restart", p: variable, spec: made.spec, start: 5},
		)
	}
	return cases
}

func TestPreparedCopyCommandsAreUnchanged(t *testing.T) {
	var b strings.Builder
	fmt.Fprintf(&b, "prepared output version %d\n", playback.PreparedOutputVersion)
	for _, c := range preparedGoldenCases() {
		fmt.Fprintf(&b, "=== %s\n%s", c.name, goldenRun(t, c))
	}
	path := filepath.Join("testdata", "prepared.golden")
	if *updatePrepared {
		if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := b.String(); got != string(want) {
		was, now := strings.Split(string(want), "\n"), strings.Split(got, "\n")
		at := 0
		for at < min(len(was), len(now)) && was[at] == now[at] {
			at++
		}
		section := "the version line"
		for _, line := range was[:at] {
			if name, ok := strings.CutPrefix(line, "=== "); ok {
				section = name
			}
		}
		t.Errorf(`the commands that make prepared copies changed, first at line %d (%s):
was: %s
now: %s
If a copy already made would be wrong, or new pieces could not join a partly made one, raise spec.PreparedOutputVersion: every copy is then made again.
Otherwise record the change as harmless, and say why in the commit.
Either way: go test ./internal/transcode -run TestPreparedCopyCommandsAreUnchanged -update-prepared-golden`,
			at+1, section, strings.Join(was[at:min(at+1, len(was))], ""), strings.Join(now[at:min(at+1, len(now))], ""))
	}
}
