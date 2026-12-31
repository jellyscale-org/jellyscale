//go:build integration

package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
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

type vfrSection struct {
	seconds int
	fps     string
}

// makeVFRConcatCopy builds a variable-frame-rate clip by concatenating
// constant-rate H.264 segments (each starting on a keyframe) with a 440 Hz tone.
func makeVFRConcatCopy(t *testing.T, dir, name, ext string, sections []vfrSection) string {
	t.Helper()
	var list strings.Builder
	total := 0
	for i, sec := range sections {
		part := filepath.Join(dir, fmt.Sprintf("%s-p%d.mkv", name, i))
		run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=%s:duration=%d", sec.fps, sec.seconds),
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "240", part)
		fmt.Fprintf(&list, "file '%s'\n", part)
		total += sec.seconds
	}
	listPath := filepath.Join(dir, name+".txt")
	if err := os.WriteFile(listPath, []byte(list.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, name+"."+ext)
	audioCodec := "aac"
	if ext == "ts" {
		audioCodec = "ac3"
	}
	run(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "concat", "-safe", "0", "-i", listPath,
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", total),
		"-c:v", "copy", "-c:a", audioCodec, "-shortest", out)
	return out
}

// makeVFRConcatFilter builds a variable-frame-rate clip through ffmpeg's concat
// filter with -fps_mode vfr so keyframes are not aligned to the rate changes.
func makeVFRConcatFilter(t *testing.T, dir, name, ext string, sections []vfrSection) string {
	t.Helper()
	args := []string{"-nostdin", "-v", "error", "-y"}
	var filter strings.Builder
	total := 0
	for i, sec := range sections {
		args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=%s:duration=%d", sec.fps, sec.seconds))
		fmt.Fprintf(&filter, "[%d:v]", i)
		total += sec.seconds
	}
	args = append(args, "-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", total))
	fmt.Fprintf(&filter, "concat=n=%d:v=1:a=0[v]", len(sections))
	out := filepath.Join(dir, name+"."+ext)
	args = append(args, "-filter_complex", filter.String(),
		"-map", "[v]", "-map", fmt.Sprintf("%d:a", len(sections)), "-fps_mode", "vfr",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "240", "-c:a", "aac", "-shortest", out)
	run(t, "ffmpeg", args...)
	return out
}

func encodeWithEnc(t *testing.T, input string, spec playback.Spec, enc encoder, start int, src *media.Source) string {
	t.Helper()
	dir := t.TempDir()
	var cache probeCache
	cmd, err := commandWithSource(context.Background(), input, spec, start, dir, "", nil, enc, gpuDecode{}, &cache, probeKey{source: "vfr-test", etag: "etag"}, src)
	if err != nil {
		t.Fatalf("commandWithSource(start=%d): %v", start, err)
	}
	var errOut bytes.Buffer
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("ffmpeg start=%d: %v\n%s", start, err, errOut.String())
	}
	return dir
}

func TestVFRRestartMatchesContinuousTimeline(t *testing.T) {
	testenv.FFmpeg(t)
	work := t.TempDir()
	sections := []vfrSection{
		{4, "24"}, {4, "30"}, {4, "15"}, {4, "24"}, {4, "30"},
	}
	first15 := []vfrSection{
		{4, "15"}, {4, "24"}, {4, "30"}, {4, "24"}, {4, "15"},
	}
	sparse8 := []vfrSection{
		{8, "24"}, {8, "30"}, {8, "15"},
	}
	ts30to15 := []vfrSection{
		{8, "30"}, {8, "15"}, {8, "30"},
	}
	ts60to30 := []vfrSection{
		{8, "60"}, {8, "30"}, {8, "60"},
	}
	ts24to60 := []vfrSection{
		{8, "24"}, {8, "60"}, {8, "24"},
	}
	mkv15to60 := []vfrSection{
		{8, "15"}, {8, "60"}, {8, "15"},
	}
	mp4_15to60 := []vfrSection{
		{8, "15"}, {8, "60"}, {8, "15"},
	}

	cases := []struct {
		name     string
		source   string
		totalSeg int
		restarts []int
		enc      encoder
	}{
		{
			name:     "mkv 24-30-15 concat copy",
			source:   makeVFRConcatCopy(t, work, "copy24", "mkv", sections),
			totalSeg: 5,
			restarts: []int{1, 2, 3},
			enc:      x264,
		},
		{
			name:     "mp4 24-30-15 concat copy",
			source:   makeVFRConcatCopy(t, work, "copy24", "mp4", sections),
			totalSeg: 5,
			restarts: []int{1, 2, 3},
			enc:      x264,
		},
		{
			name:     "mp4 15-24-30 concat copy",
			source:   makeVFRConcatCopy(t, work, "copy15", "mp4", first15),
			totalSeg: 5,
			restarts: []int{1, 2, 3},
			enc:      x264,
		},
		{
			name:     "mp4 15-60 concat copy",
			source:   makeVFRConcatCopy(t, work, "copy15-60", "mp4", mp4_15to60),
			totalSeg: 6,
			restarts: []int{3},
			enc:      x264,
		},
		{
			name:     "mkv 15-60 concat copy",
			source:   makeVFRConcatCopy(t, work, "copy15-60", "mkv", mkv15to60),
			totalSeg: 6,
			restarts: []int{3},
			enc:      x264,
		},
		{
			name:     "ts 24-30-15 concat copy",
			source:   makeVFRConcatCopy(t, work, "copy24", "ts", sections),
			totalSeg: 5,
			restarts: []int{1, 2, 3},
			enc:      x264,
		},
		{
			name:     "ts 30-15 concat copy",
			source:   makeVFRConcatCopy(t, work, "copy30-15", "ts", ts30to15),
			totalSeg: 6,
			restarts: []int{3},
			enc:      x264,
		},
		{
			name:     "ts 60-30 concat copy",
			source:   makeVFRConcatCopy(t, work, "copy60-30", "ts", ts60to30),
			totalSeg: 6,
			restarts: []int{3},
			enc:      x264,
		},
		{
			name:     "ts 24-60 concat copy",
			source:   makeVFRConcatCopy(t, work, "copy24-60", "ts", ts24to60),
			totalSeg: 6,
			restarts: []int{3},
			enc:      x264,
		},
		{
			name:     "mkv 24-30-15 sparse keyframes",
			source:   makeVFRConcatFilter(t, work, "sparse8", "mkv", sparse8),
			totalSeg: 6,
			restarts: []int{3},
			enc:      x264,
		},
		{
			name:     "mp4 24-30-15 concat filter",
			source:   makeVFRConcatFilter(t, work, "filter24", "mp4", sections),
			totalSeg: 5,
			restarts: []int{3},
			enc:      x264,
		},
		{
			name:     "mp4 24-30-15 hevc x265",
			source:   makeVFRConcatCopy(t, work, "copy24-hevc", "mp4", sections),
			totalSeg: 5,
			restarts: []int{3},
			enc:      x265,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := playback.Spec{AudioIndex: 1, VideoBitrate: 1_500_000, AudioBitrate: 128_000, Width: 320, Height: 180}
			if tc.enc.codec == "hevc" {
				spec.VideoCodec = "hevc"
				spec.HDR = playback.PQ
			}
			whole := encodeWithEnc(t, tc.source, spec, tc.enc, 0, nil)
			wholeInit := readFile(t, filepath.Join(whole, "init.mp4"))
			for _, restart := range tc.restarts {
				resumed := encodeWithEnc(t, tc.source, spec, tc.enc, restart, nil)
				if gotInit := readFile(t, filepath.Join(resumed, "init.mp4")); !bytes.Equal(wholeInit, gotInit) {
					t.Errorf("restart %d: init.mp4 differs from continuous run", restart)
				}
				for n := restart; n < tc.totalSeg; n++ {
					want := join(t, filepath.Join(whole, "init.mp4"), filepath.Join(whole, fmt.Sprintf("%d.m4s", n)))
					got := join(t, filepath.Join(resumed, "init.mp4"), filepath.Join(resumed, fmt.Sprintf("%d.m4s", n)))
					wantV := times(t, want, "v:0", "frame=pts_time")
					gotV := times(t, got, "v:0", "frame=pts_time")
					if len(wantV) == 0 || len(gotV) == 0 {
						t.Fatalf("restart %d seg %d: missing video frames (want %d, got %d)", restart, n, len(wantV), len(gotV))
					}
					compare(t, fmt.Sprintf("restart %d seg %d video", restart, n), wantV, gotV, 0.001)
					if n == tc.totalSeg-1 {
						continue
					}
					compare(t, fmt.Sprintf("restart %d seg %d audio", restart, n),
						times(t, want, "a:0", "packet=pts_time"),
						times(t, got, "a:0", "packet=pts_time"), 0.0005)
				}
			}
		})
	}
}

func TestVFRPersistedTimingFallsBackAndSplices(t *testing.T) {
	testenv.FFmpeg(t)
	r := newRig(t, nil)
	work := t.TempDir()
	path := makeVFRConcatCopy(t, work, "persisted-vfr", "mp4", []vfrSection{
		{4, "24"}, {4, "30"}, {4, "15"}, {4, "24"}, {4, "30"},
	})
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
	if len(reading.Streams()) == 0 {
		t.Fatal("probe returned no streams")
	}

	var src media.Source
	src.Container = probe.Container
	src.StartTicks = probe.StartTicks
	src.Streams = reading.Streams()
	// Confirm persistedTiming rejects the mismatched VFR metadata stored from ffprobe.
	if _, _, ok := persistedTiming(&src); ok {
		t.Fatalf("expected persistedTiming to reject VFR source (%s vs %.3f)",
			src.Streams[0].RFrameRate, src.Streams[0].AverageFrameRate)
	}

	// Store the source row in disposable Postgres and read it back via library.Sources.
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	films := store.NewPosix(work)
	stat, err := films.Stat(context.Background(), "persisted-vfr.mp4")
	if err != nil {
		t.Fatal(err)
	}
	itemID, srcID, readingID := "00000000-0000-0000-0000-000000000111", "00000000-0000-0000-0000-000000000211", "00000000-0000-0000-0000-000000000311"
	r.exec(t, `INSERT INTO items (id) VALUES ($1::uuid)`, itemID)
	r.exec(t, `INSERT INTO media_sources (id, item_id, store_key, object_etag, location, size, state)
		VALUES ($1::uuid, $2::uuid, 'persisted-vfr.mp4', $3, 'films', $4, 'present')`, srcID, itemID, stat.ETag, info.Size())
	r.exec(t, `INSERT INTO readings (id, kind, media_source_id, token, state, container, tracks, length_ms, start_ms)
		VALUES ($1::uuid, 'video', $2::uuid, $3, 'read', $4, $5::jsonb, $6, 0)`,
		readingID, srcID, stat.ETag, probe.Container, string(raw), probe.RunTimeTicks/10_000)
	r.exec(t, `UPDATE media_sources SET reading_id = $2::uuid, checked_token = object_etag WHERE id = $1::uuid`, srcID, readingID)
	loaded, found, err := (&library.Sources{Pool: r.pool, Made: "made"}).Source(context.Background(), strings.ReplaceAll(itemID, "-", ""), strings.ReplaceAll(srcID, "-", ""))
	if err != nil || !found {
		t.Fatalf("loading source from Postgres failed: found=%v err=%v", found, err)
	}

	spec := playback.Spec{AudioIndex: 1, VideoBitrate: 1_500_000, AudioBitrate: 128_000, Width: 320, Height: 180}
	whole := encodeWithEnc(t, path, spec, x264, 0, &loaded)
	resumed := encodeWithEnc(t, path, spec, x264, 3, &loaded)
	want := join(t, filepath.Join(whole, "init.mp4"), filepath.Join(whole, "3.m4s"))
	got := join(t, filepath.Join(resumed, "init.mp4"), filepath.Join(resumed, "3.m4s"))
	wantV := times(t, want, "v:0", "frame=pts_time")
	gotV := times(t, got, "v:0", "frame=pts_time")
	if math.Abs(gotV[0]-wantV[0]) > 1.0/24 {
		t.Fatalf("restart seg 3 starts at %.4f, want %.4f (within one frame)", gotV[0], wantV[0])
	}
	compare(t, "postgres-backed restart seg 3 video", wantV, gotV, 0.001)
	compare(t, "postgres-backed restart seg 3 audio",
		times(t, want, "a:0", "packet=pts_time"),
		times(t, got, "a:0", "packet=pts_time"), 0.0005)
}

func TestVFRCopyAndRecodeRestartAudioSync(t *testing.T) {
	testenv.FFmpeg(t)
	work := t.TempDir()
	for _, tc := range []struct {
		name     string
		sections []vfrSection
		restart  int
	}{
		{"mp4 24-30-15", []vfrSection{{4, "24"}, {4, "30"}, {4, "15"}, {4, "24"}, {4, "30"}}, 3},
		{"mp4 15-60", []vfrSection{{8, "15"}, {8, "60"}, {8, "15"}}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fileName := strings.ReplaceAll(tc.name, " ", "-") + ".mp4"
			path := makeVFRConcatCopy(t, work, strings.TrimSuffix(fileName, ".mp4"), "mp4", tc.sections)
			keyframes, err := library.ReadKeyframes(context.Background(), store.NewPosix(work), fileName, 1<<40, "mp4")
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

			// Stream copy restarts preserve video MD5, timestamps, and init.mp4.
			copySpec := playback.Spec{AudioIndex: 1, AudioBitrate: 128_000, Copy: true, Width: 320, Height: 180}
			wholeCopy, layout := copySegmentsSpec(t, path, source, 0, copySpec)
			restart := tc.restart
			resumedCopy, _ := copySegmentsSpec(t, path, source, restart, copySpec)
			if !bytes.Equal(readFile(t, filepath.Join(wholeCopy, "init.mp4")), readFile(t, filepath.Join(resumedCopy, "init.mp4"))) {
				t.Error("copy restart init.mp4 differs")
			}
			wantCopySeg := join(t, filepath.Join(wholeCopy, "init.mp4"), filepath.Join(wholeCopy, fmt.Sprintf("%d.m4s", restart)))
			gotCopySeg := join(t, filepath.Join(resumedCopy, "init.mp4"), filepath.Join(resumedCopy, fmt.Sprintf("%d.m4s", restart)))
			if videoMD5(t, wantCopySeg) != videoMD5(t, gotCopySeg) {
				t.Error("copy restart video bytes differ")
			}
			compare(t, "copy restart video", times(t, wantCopySeg, "v:0", "packet=pts_time"), times(t, gotCopySeg, "v:0", "packet=pts_time"), 0.001)
			compare(t, "copy restart audio", times(t, wantCopySeg, "a:0", "packet=pts_time"), times(t, gotCopySeg, "a:0", "packet=pts_time"), 0.001)

			// RecodeCommand fallback restart uses the resolved output frame duration
			// rather than r_frame_rate, keeping audio aligned within 1 ms.
			fallback := copySpec.Recoded("h264", "")
			runRecode := func(from int) (string, []string) {
				out := t.TempDir()
				video, audio := -1.0, -1.0
				if from > 0 {
					video, audio = recodeStart(source.Keyframes, layout, from)
				}
				cmd, err := RecodeCommand(context.Background(), path, fallback, "h264", video, audio, recodeCuts(source.Keyframes, layout, from), -1, out)
				if err != nil {
					t.Fatal(err)
				}
				var errOut bytes.Buffer
				cmd.Stderr = &errOut
				if err := cmd.Run(); err != nil {
					t.Fatalf("RecodeCommand(from=%d): %v\n%s", from, err, errOut.String())
				}
				files, err := filepath.Glob(filepath.Join(out, "g*.m4s"))
				if err != nil || len(files) == 0 {
					t.Fatalf("RecodeCommand(from=%d) produced no fragments", from)
				}
				sort.Strings(files)
				return filepath.Join(out, "init.mp4"), files
			}
			wInit, wFiles := runRecode(0)
			rInit, rFiles := runRecode(restart)
			if !bytes.Equal(readFile(t, wInit), readFile(t, rInit)) {
				t.Error("recode restart init.mp4 differs")
			}
			wantR := join(t, wInit, wFiles[restart])
			gotR := join(t, rInit, rFiles[0])
			compare(t, "recode restart video", times(t, wantR, "v:0", "frame=pts_time"), times(t, gotR, "v:0", "frame=pts_time"), 0.001)
			compare(t, "recode restart audio", times(t, wantR, "a:0", "packet=pts_time"), times(t, gotR, "a:0", "packet=pts_time"), 0.001)
		})
	}
}
