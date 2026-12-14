//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// surroundFilm is a film of seconds with a keyframe every gopSeconds, 5.1 AC-3
// sound, and its source as the scan reads it.
func surroundFilm(t *testing.T, gopSeconds, seconds int) (string, playback.Source) {
	t.Helper()
	testenv.FFmpeg(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "film.mkv")
	gop := strconv.Itoa(gopSeconds * 24)
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=24:duration=%d", seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", seconds),
		"-map", "0:v", "-map", "1:a", "-af", "pan=5.1|FL=c0|FR=c0|FC=c0|LFE=c0|BL=c0|BR=c0",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", gop, "-keyint_min", gop, "-sc_threshold", "0",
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
	return path, playback.Source{RunTimeTicks: probe.RunTimeTicks, Keyframes: keyframes, VideoEnd: end, Streams: reading.Streams()}
}

// A copied picture whose sound is encoded to a declared surround format
// makes that sound, in every segment, and a run restarted at a later
// segment puts its packets where a run from the start puts them: the
// encoder's frame grid (1536 samples for E-AC-3) is the one the restart
// seeks on, as AAC's is for stereo.
func TestEncodedSurroundSoundIsMadeAndSplices(t *testing.T) {
	path, source := surroundFilm(t, 2, 12)
	returned := playback.Spec{AudioIndex: 1, AudioBitrate: 640_000, Copy: true, Width: 320, Height: 180,
		AudioEncode: "eac3", AudioEncodeChannels: 6}

	whole, layout := copySegmentsSpec(t, path, source, 0, returned)
	joined := join(t, filepath.Join(whole, "init.mp4"), segmentFiles(whole, 0, layout.Count())...)
	if got := strings.TrimSpace(run(t, "ffprobe", "-v", "error", "-select_streams", "a:0",
		"-show_entries", "stream=codec_name,channels", "-of", "csv=p=0", joined)); got != "eac3,6" {
		t.Fatalf("the sound made is %s, want eac3,6", got)
	}

	// Restarted at segments 1 and 2: the second restart's sound opens 6 s in,
	// where a 1024-sample grid floors to a different seek than E-AC-3's
	// 1536-sample grid, so a wrong grid cannot pass by coincidence. Packet
	// times may differ by the source clock's rounding (about a millisecond
	// on Matroska), and no more.
	for _, start := range []int{1, 2} {
		restarted, _ := copySegmentsSpec(t, path, source, start, returned)
		for n := start; n < layout.Count(); n++ {
			want := times(t, join(t, filepath.Join(whole, "init.mp4"), segmentFiles(whole, n, n+1)...), "a:0", "packet=pts_time")
			got := times(t, join(t, filepath.Join(restarted, "init.mp4"), segmentFiles(restarted, n, n+1)...), "a:0", "packet=pts_time")
			compare(t, "restarted segment audio times", want, got, 0.0015)
		}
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

	// A fallback that follows a stored copy segment starts its sound where
	// that segment's sound ended: its first packet is the copy's next packet
	// in time, with no frame of silence between them. sent is that segment's
	// last packet time plus a millisecond, as the worker computes it.
	copySeg0 := times(t, join(t, filepath.Join(whole, "init.mp4"), segmentFiles(whole, 0, 1)...), "a:0", "packet=pts_time")
	sent := copySeg0[len(copySeg0)-1] - tsOffset + 0.001
	out := t.TempDir()
	video, audio := recodeStart(source.Keyframes, layout, 1)
	cmd, err := RecodeCommand(context.Background(), path, fallback, "h264", video, audio, recodeCuts(source.Keyframes, layout, 1), sent, out)
	if err != nil {
		t.Fatal(err)
	}
	var errOut strings.Builder
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("the fallback following a stored segment: %v\n%s", err, errOut.String())
	}
	files, err := filepath.Glob(filepath.Join(out, "g*.m4s"))
	if err != nil || len(files) == 0 {
		t.Fatalf("the following fallback made no fragments: %v", err)
	}
	sort.Strings(files)
	following := times(t, join(t, filepath.Join(out, "init.mp4"), files[0]), "a:0", "packet=pts_time")
	wantFirst := times(t, join(t, filepath.Join(whole, "init.mp4"), segmentFiles(whole, 1, 2)...), "a:0", "packet=pts_time")[0]
	if len(following) == 0 || following[0] < wantFirst-0.002 || following[0] > wantFirst+0.002 {
		t.Errorf("the following fallback's first sound packet is at %v, want the copy's next packet at %v (no gap, no overlap)", following, wantFirst)
	}
}

// A run restarted at a segment whose keyframe before it is more than 2 s
// earlier still makes a stream the player can open: its init segment names
// the sound, and every segment it makes from the restart on holds E-AC-3
// packets on the run from the start's grid.
func TestEncodedSurroundRestartAtAnyKeyframeInterval(t *testing.T) {
	returned := playback.Spec{AudioIndex: 1, AudioBitrate: 640_000, Copy: true, Width: 320, Height: 180,
		AudioEncode: "eac3", AudioEncodeChannels: 6}
	for _, gop := range []int{3, 6} {
		t.Run(fmt.Sprint(gop), func(t *testing.T) {
			path, source := surroundFilm(t, gop, 24)
			whole, layout := copySegmentsSpec(t, path, source, 0, returned)
			for start := 1; start < layout.Count(); start++ {
				restarted, _ := copySegmentsSpec(t, path, source, start, returned)
				init := filepath.Join(restarted, "init.mp4")
				if got := strings.TrimSpace(run(t, "ffprobe", "-v", "error", "-show_entries", "stream=codec_name", "-of", "csv=p=0", init)); !strings.Contains(got, "eac3") {
					t.Fatalf("restart at segment %d (keyframe every %ds): init streams %q, want eac3 among them", start, gop, got)
				}
				for n := start; n < layout.Count(); n++ {
					want := times(t, join(t, filepath.Join(whole, "init.mp4"), segmentFiles(whole, n, n+1)...), "a:0", "packet=pts_time")
					got := times(t, join(t, init, segmentFiles(restarted, n, n+1)...), "a:0", "packet=pts_time")
					if len(got) == 0 {
						t.Fatalf("restart at segment %d: segment %d has no sound", start, n)
					}
					// Packet times may differ by 5 ms: the muxer's priming
					// residue on E-AC-3 (see the fallback comparison above).
					// What must hold at every spacing is a named sound in the
					// init and sound in every segment, roughly on the grid.
					compare(t, fmt.Sprintf("restart at %d segment %d audio times", start, n), want, got, 0.006)
				}
			}
		})
	}
}
