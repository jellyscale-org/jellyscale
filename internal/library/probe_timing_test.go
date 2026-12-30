package library

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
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
