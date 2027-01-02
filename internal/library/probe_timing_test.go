package library

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/media"
)

func writeFakeFFprobe(t *testing.T, script string) {
	t.Helper()
	bin := t.TempDir()
	path := filepath.Join(bin, "ffprobe")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestProbePersistsSubMsStartRationalFPSAndVideoStartTicks(t *testing.T) {
	writeFakeFFprobe(t, `case "$*" in
*-show_format*)
	echo '{"format":{"format_name":"matroska,webm","duration":"10.000000","start_time":"0.005333"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1920,"height":1080,"avg_frame_rate":"23976/1000","r_frame_rate":"24000/1001"}]}'
	;;
*%+#1*)
	echo '{"packets":[{"pts_time":"0.041667","flags":"K__"}]}'
	;;
*)
	echo "unexpected ffprobe: $*" >&2; exit 2
	;;
esac`)

	probe, err := ProbeInput(context.Background(), "/media/film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if probe.StartTicks == nil || *probe.StartTicks != 53_330 {
		t.Fatalf("probe.StartTicks = %v, want 53330", probe.StartTicks)
	}
	if probe.Picture == nil {
		t.Fatal("probe.Picture is nil")
	}
	if probe.Picture.RFrameRate != "24000/1001" {
		t.Fatalf("picture.RFrameRate = %q, want 24000/1001", probe.Picture.RFrameRate)
	}
	if probe.Picture.StartTicks == nil || *probe.Picture.StartTicks != 416_670 {
		t.Fatalf("picture.StartTicks = %v, want 416670", probe.Picture.StartTicks)
	}

	reading := probe.Reading()
	raw, err := json.Marshal(reading)
	if err != nil {
		t.Fatal(err)
	}
	var decoded media.Reading
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.StartTicks == nil || *decoded.StartTicks != 53_330 {
		t.Fatalf("decoded.StartTicks = %v, want 53330", decoded.StartTicks)
	}
	streams := decoded.Streams()
	if len(streams) != 1 || streams[0].RFrameRate != "24000/1001" || streams[0].StartTicks == nil || *streams[0].StartTicks != 416_670 {
		t.Fatalf("decoded video stream = %+v", streams)
	}
}

func TestFrameRateRejectsNonFiniteAndNonPositive(t *testing.T) {
	for _, raw := range []string{"", "24", "0/0", "0/1", "24/0", "-24/1", "NaN/1", "Inf/1", "1/NaN", "1/Inf", "1e308/1e-308"} {
		if got := frameRate(raw); got != 0 {
			t.Errorf("frameRate(%q) = %v, want 0", raw, got)
		}
	}
	if got := frameRate("24000/1001"); got <= 23.9 || got >= 24.0 {
		t.Errorf("frameRate(24000/1001) = %v, want ~23.976", got)
	}
}

func TestProbeZeroStartTicksAndNegativeKeyframeFallback(t *testing.T) {
	writeFakeFFprobe(t, `case "$*" in
*-show_format*)
	echo '{"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","duration":"10.000000","start_time":"0.000000"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1280,"height":720,"r_frame_rate":"24/1"}]}'
	;;
*%+#1*)
	echo '{"packets":[{"pts_time":"-0.041667","flags":"K__"}]}'
	;;
*0.000000%2.000000*)
	printf '%s\n' '-0.041667,' '0.000000,' '0.041667,'
	;;
*)
	echo "unexpected ffprobe: $*" >&2; exit 2
	;;
esac`)

	probe, err := ProbeInput(context.Background(), "/media/film.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if probe.StartTicks == nil || *probe.StartTicks != 0 {
		t.Fatalf("probe.StartTicks = %v, want non-nil 0", probe.StartTicks)
	}
	if probe.Picture == nil || probe.Picture.StartTicks == nil || *probe.Picture.StartTicks != 0 {
		t.Fatalf("picture.StartTicks = %v, want non-nil 0", probe.Picture)
	}
	raw, err := json.Marshal(probe.Reading())
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		t.Fatal(err)
	}
	if v, ok := obj["startTicks"]; !ok || v != float64(0) {
		t.Fatalf("startTicks must be persisted even when zero, got ok=%v v=%v raw=%s", ok, v, raw)
	}
}

func TestFirstVideoStartTicksScansPastLeadingNonKeyframe(t *testing.T) {
	writeFakeFFprobe(t, `case "$*" in
*%+#1024*)
	echo '{"packets":[{"pts_time":"0.000000","flags":"___"},{"pts_time":"0.500000","flags":"K__"}]}'
	;;
*%+#1*)
	echo '{"packets":[{"pts_time":"0.000000","flags":"___"}]}'
	;;
*)
	echo "unexpected ffprobe: $*" >&2; exit 2
	;;
esac`)

	ticks, err := firstVideoStartTicks(context.Background(), "/media/film.ts", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ticks == nil || *ticks != 5_000_000 {
		t.Fatalf("ticks = %v, want 5000000", ticks)
	}
}

func TestFirstVideoStartTicksUsesVideoOrdinalNotStreamIndex(t *testing.T) {
	log := filepath.Join(t.TempDir(), "args")
	writeFakeFFprobe(t, `echo "$*" >> "`+log+`"
case "$*" in
*-show_format*)
	echo '{"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","duration":"10.000000","start_time":"0.0"},"streams":[{"index":0,"codec_type":"video","codec_name":"png","disposition":{"attached_pic":1}},{"index":1,"codec_type":"video","codec_name":"h264","width":640,"height":360,"r_frame_rate":"30/1"}]}'
	;;
*%+#1*)
	echo '{"packets":[{"pts_time":"0.033333","flags":"K__"}]}'
	;;
*)
	echo "unexpected ffprobe: $*" >&2; exit 2
	;;
esac`)

	probe, err := ProbeInput(context.Background(), "/media/film.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if probe.Picture == nil || probe.Picture.StartTicks == nil || *probe.Picture.StartTicks != 333_330 {
		t.Fatalf("picture.StartTicks = %v, want 333330", probe.Picture)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(data); !contains(got, "-select_streams v:1") {
		t.Fatalf("expected packet probe to select v:1 (skipping cover art), got:\n%s", got)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestProbeBatchesVideoAndMultipleAudioStartTicks(t *testing.T) {
	log := filepath.Join(t.TempDir(), "calls")
	writeFakeFFprobe(t, `echo "$*" >> "`+log+`"
case "$*" in
*-show_format*)
	echo '{"format":{"format_name":"matroska,webm","duration":"20.000000","start_time":"0.0"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1920,"height":1080,"r_frame_rate":"24/1"},{"index":1,"codec_type":"audio","codec_name":"aac","channels":2,"sample_rate":"48000"},{"index":2,"codec_type":"audio","codec_name":"ac3","channels":6,"sample_rate":"48000"},{"index":3,"codec_type":"audio","codec_name":"eac3","channels":6,"sample_rate":"48000"},{"index":4,"codec_type":"audio","codec_name":"flac","channels":2,"sample_rate":"48000"}]}'
	;;
*%+#128*)
	echo '{"packets":[{"stream_index":0,"pts_time":"0.000000","flags":"___"},{"stream_index":1,"pts_time":"0.021000","flags":"K__"},{"stream_index":2,"pts_time":"0.032000","flags":"K__"},{"stream_index":0,"pts_time":"0.083333","flags":"K__"},{"stream_index":3,"pts_time":"0.010000","flags":"K__"},{"stream_index":4,"pts_time":"0.005000","flags":"K__"}]}'
	;;
*)
	echo "unexpected ffprobe: $*" >&2; exit 2
	;;
esac`)

	probe, err := ProbeInput(context.Background(), "/media/multiaudio.mkv")
	if err != nil {
		t.Fatal(err)
	}
	if probe.Picture == nil || probe.Picture.StartTicks == nil || *probe.Picture.StartTicks != 833_330 {
		t.Fatalf("video StartTicks = %v, want 833330", probe.Picture)
	}
	want := map[int]int64{1: 210_000, 2: 320_000, 3: 100_000, 4: 50_000}
	for _, tr := range probe.Tracks {
		if w, ok := want[tr.Index]; ok {
			if tr.StartTicks == nil || *tr.StartTicks != w {
				t.Errorf("audio stream %d StartTicks = %v, want %d", tr.Index, tr.StartTicks, w)
			}
			delete(want, tr.Index)
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing audio tracks: %v", want)
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for _, b := range data {
		if b == '\n' {
			calls++
		}
	}
	if calls != 2 {
		t.Fatalf("expected exactly 2 ffprobe calls (metadata + batched packets), got %d:\n%s", calls, data)
	}
}

func TestProbeBatchedTimingFallsBackOnlyForMissingAudioAndNegativeVideo(t *testing.T) {
	log := filepath.Join(t.TempDir(), "calls")
	writeFakeFFprobe(t, `echo "$*" >> "`+log+`"
case "$*" in
*-show_format*)
	echo '{"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","duration":"20.000000","start_time":"0.0"},"streams":[{"index":0,"codec_type":"video","codec_name":"png","disposition":{"attached_pic":1}},{"index":1,"codec_type":"video","codec_name":"h264","width":1280,"height":720,"r_frame_rate":"24/1"},{"index":2,"codec_type":"audio","codec_name":"aac","channels":2,"sample_rate":"48000"},{"index":3,"codec_type":"audio","codec_name":"aac","channels":2,"sample_rate":"48000"}]}'
	;;
*%+#128*)
	echo '{"packets":[{"stream_index":1,"pts_time":"-0.041667","flags":"K__"},{"stream_index":2,"pts_time":"0.015000","flags":"K__"}]}'
	;;
*0.000000%2.000000*)
	printf '%s\n' '-0.041667,' '0.000000,'
	;;
*"-select_streams 3"*)
	echo '{"packets":[{"pts_time":"1.250000"}]}'
	;;
*)
	echo "unexpected ffprobe: $*" >&2; exit 2
	;;
esac`)

	probe, err := ProbeInput(context.Background(), "/media/late.mp4")
	if err != nil {
		t.Fatal(err)
	}
	if probe.Picture == nil || probe.Picture.StartTicks == nil || *probe.Picture.StartTicks != 0 {
		t.Fatalf("video StartTicks = %v, want 0", probe.Picture)
	}
	want := map[int]int64{2: 150_000, 3: 12_500_000}
	for _, tr := range probe.Tracks {
		if w, ok := want[tr.Index]; ok {
			if tr.StartTicks == nil || *tr.StartTicks != w {
				t.Errorf("audio stream %d StartTicks = %v, want %d", tr.Index, tr.StartTicks, w)
			}
		}
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	got := string(data)
	if !contains(got, "-select_streams v:1") {
		t.Errorf("expected negative video fallback on v:1 (skipping cover art), got:\n%s", got)
	}
	if contains(got, "-select_streams 2") {
		t.Errorf("stream 2 was settled in batch and must not be re-probed:\n%s", got)
	}
	if !contains(got, "-select_streams 3") {
		t.Errorf("missing stream 3 must fall back to targeted probe:\n%s", got)
	}
}

// Each run of the tool costs requests of the film, so the tracks the first
// packets did not hold are read together, and only one that is still missing is
// looked for on its own.
func TestProbeReadsTheSoundTracksTheFirstPacketsMissedTogether(t *testing.T) {
	log := filepath.Join(t.TempDir(), "calls")
	writeFakeFFprobe(t, `echo "$*" >> "`+log+`"
case "$*" in
*-show_format*)
	echo '{"format":{"format_name":"matroska,webm","duration":"20.000000","start_time":"0.0"},"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":1920,"height":1080,"r_frame_rate":"24/1"},{"index":1,"codec_type":"audio","codec_name":"eac3"},{"index":2,"codec_type":"audio","codec_name":"eac3"},{"index":3,"codec_type":"audio","codec_name":"eac3"},{"index":4,"codec_type":"audio","codec_name":"eac3"}]}'
	;;
*%+#128*)
	echo '{"packets":[{"stream_index":0,"pts_time":"0.000000","flags":"K__"},{"stream_index":1,"pts_time":"0.000000","flags":"K__"}]}'
	;;
*"-select_streams a -read_intervals %+5"*)
	printf '%s\n' '1,0.000000' '2,0.250000' '3,2.000000,' '2,0.282000'
	;;
*"-select_streams 4"*)
	echo '{"packets":[{"pts_time":"9.000000"}]}'
	;;
*)
	echo "unexpected ffprobe: $*" >&2; exit 2
	;;
esac`)

	probe, err := ProbeInput(context.Background(), "/media/dubbed.mkv")
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]int64{1: 0, 2: 2_500_000, 3: 20_000_000, 4: 90_000_000}
	for _, track := range probe.Tracks {
		if track.StartTicks == nil || *track.StartTicks != want[track.Index] {
			t.Errorf("audio stream %d StartTicks = %v, want %d", track.Index, track.StartTicks, want[track.Index])
		}
	}
	data, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if calls := strings.Count(string(data), "\n"); calls != 4 {
		t.Errorf("%d ffprobe calls, want 4 (the file, the first packets, the rest together, the straggler):\n%s", calls, data)
	}
}
