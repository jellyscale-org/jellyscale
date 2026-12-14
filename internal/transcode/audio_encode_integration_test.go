//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// A copied picture whose sound is encoded to a declared surround format
// makes that sound, in every segment, and a run restarted at a later
// segment puts its packets where a run from the start puts them: the
// encoder's frame grid (1536 samples for E-AC-3) is the one the restart
// seeks on, as AAC's is for stereo.
func TestEncodedSurroundSoundIsMadeAndSplices(t *testing.T) {
	testenv.FFmpeg(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "film.mkv")
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=12",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=12",
		"-map", "0:v", "-map", "1:a", "-af", "pan=5.1|FL=c0|FR=c0|FC=c0|LFE=c0|BL=c0|BR=c0",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-c:a", "ac3", path)
	keyframes, err := library.ReadKeyframes(context.Background(), store.NewPosix(dir), "film.mkv", 1<<40, "mkv")
	if err != nil {
		t.Fatal(err)
	}
	end, err := library.ReadVideoEnd(context.Background(), path, keyframes[len(keyframes)-1])
	if err != nil {
		t.Fatal(err)
	}
	probe, err := library.ProbeInput(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(probe.Reading())
	if err != nil {
		t.Fatal(err)
	}
	var reading media.Reading
	if err := json.Unmarshal(raw, &reading); err != nil {
		t.Fatal(err)
	}
	source := playback.Source{RunTimeTicks: probe.RunTimeTicks, Keyframes: keyframes, VideoEnd: end, Streams: reading.Streams()}
	returned := playback.Spec{AudioIndex: 1, AudioBitrate: 640_000, Copy: true, Width: 320, Height: 180,
		AudioEncode: "eac3", AudioEncodeChannels: 6}

	whole, layout := copySegmentsSpec(t, path, source, 0, returned)
	joined := join(t, filepath.Join(whole, "init.mp4"), segmentFiles(whole, 0, layout.Count())...)
	if got := strings.TrimSpace(run(t, "ffprobe", "-v", "error", "-select_streams", "a:0",
		"-show_entries", "stream=codec_name,channels", "-of", "csv=p=0", joined)); got != "eac3,6" {
		t.Fatalf("the sound made is %s, want eac3,6", got)
	}

	restarted, _ := copySegmentsSpec(t, path, source, 1, returned)
	for n := 1; n < layout.Count(); n++ {
		want := times(t, join(t, filepath.Join(whole, "init.mp4"), segmentFiles(whole, n, n+1)...), "a:0", "packet=pts_time")
		got := times(t, join(t, filepath.Join(restarted, "init.mp4"), segmentFiles(restarted, n, n+1)...), "a:0", "packet=pts_time")
		compare(t, "restarted segment audio times", want, got, 0.002)
	}

	// The fallback of a copy whose index proves wrong goes on with the same
	// sound choice, cut on the same grid.
	fallback := returned.Recoded("h264", "")
	fragments := func(from int) (init string, files []string) {
		out := t.TempDir()
		video, audio := recodeStart(source.Keyframes, layout, from)
		if from == 0 {
			video, audio = -1, -1
		}
		cmd, err := RecodeCommand(context.Background(), path, fallback, "h264", video, audio, recodeCuts(source.Keyframes, layout, from), -1, out)
		if err != nil {
			t.Fatal(err)
		}
		var errOut strings.Builder
		cmd.Stderr = &errOut
		if err := cmd.Run(); err != nil {
			t.Fatalf("the fallback from segment %d: %v\n%s", from, err, errOut.String())
		}
		files, err = filepath.Glob(filepath.Join(out, "g*.m4s"))
		if err != nil || len(files) == 0 {
			t.Fatalf("the fallback from segment %d made no fragments: %v", from, err)
		}
		sort.Strings(files)
		return filepath.Join(out, "init.mp4"), files
	}
	wholeInit, wholeFiles := fragments(0)
	restartInit, restartFiles := fragments(1)
	want := times(t, join(t, wholeInit, wholeFiles[1]), "a:0", "packet=pts_time")
	got := times(t, join(t, restartInit, restartFiles[0]), "a:0", "packet=pts_time")
	// Packet times may differ by 5 ms: the muxer timestamps a run from the
	// start's E-AC-3 packets 240 samples later than a restarted run's, whose
	// first packet lands mid-stream. The restart's seek puts its packets on
	// the run from the start's encoder grid, so their content partitions the
	// same samples; only the muxed timestamps carry the residue.
	compare(t, "fallback restarted segment audio times", want, got, 0.006)
	if probe := strings.TrimSpace(run(t, "ffprobe", "-v", "error", "-select_streams", "a:0",
		"-show_entries", "stream=codec_name,channels", "-of", "csv=p=0", join(t, restartInit, restartFiles[0]))); probe != "eac3,6" {
		t.Fatalf("the fallback's sound is %s, want eac3,6", probe)
	}
}
