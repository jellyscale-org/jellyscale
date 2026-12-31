package transcode

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
)

func TestFrameRateMismatch(t *testing.T) {
	for _, tc := range []struct {
		name, r, avg string
		want         bool
	}{
		{"cfr ntsc", "24000/1001", "24000/1001", false},
		{"cfr pal", "25/1", "25/1", false},
		{"cfr 60000/1001 mkv", "19001/317", "19001/317", false},
		{"cfr with dropped frames", "24000/1001", "22500/1001", true},
		{"vfr 30/24/15 close average", "30/1", "123/5", true},
		{"vfr mp4 15/60 ratio 1.176", "60/1", "51/1", true},
		{"vfr exact 30/24 ratio 1.25", "30/1", "24/1", true},
		{"missing avg", "120/1", "0/0", false},
		{"empty avg", "120/1", "", false},
		{"invalid r", "0/0", "24/1", false},
		{"vfr mp4 24/30/15 lcm", "120/1", "93/4", true},
		{"vfr mp4 15/24/30 lcm", "120/1", "21/1", true},
		{"vfr ts 24/30/15", "120/1", "30/1", true},
		{"vfr ts ntsc", "60000/1001", "30000/1001", true},
		{"vfr ts 30/15", "30/1", "45/2", true},
		{"avg above r", "15/1", "24/1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := frameRateMismatch(tc.r, tc.avg); got != tc.want {
				t.Errorf("frameRateMismatch(%q, %q) = %v, want %v", tc.r, tc.avg, got, tc.want)
			}
			avgDur, ok := parseFrameDuration(tc.avg)
			avgFPS := 0.0
			if ok {
				avgFPS = 1 / avgDur
			}
			if got := frameRateMismatchFloat(tc.r, avgFPS); got != tc.want {
				t.Errorf("frameRateMismatchFloat(%q, %v) = %v, want %v", tc.r, avgFPS, got, tc.want)
			}
		})
	}
}

func TestParseTimebase(t *testing.T) {
	for _, tc := range []struct {
		raw      string
		wantRate string
		wantDur  float64
		wantOK   bool
	}{
		{"1/24", "24/1", 1.0 / 24, true},
		{"1/15", "15/1", 1.0 / 15, true},
		{"1001/24000", "24000/1001", 1001.0 / 24000, true},
		{"1/120", "120/1", 1.0 / 120, true},
		{"1/1", "1/1", 1.0, true},
		{"1001/1000", "", 0, false},
		{"2/1", "", 0, false},
		{"1/1000", "", 0, false},
		{"1/90000", "", 0, false},
		{"0/24", "", 0, false},
		{"1/0", "", 0, false},
		{"bad", "", 0, false},
	} {
		dur, rate, ok := parseTimebase(tc.raw)
		if ok != tc.wantOK || rate != tc.wantRate || (ok && math.Abs(dur-tc.wantDur) > 1e-12) {
			t.Errorf("parseTimebase(%q) = (%v, %q, %v), want (%v, %q, %v)",
				tc.raw, dur, rate, ok, tc.wantDur, tc.wantRate, tc.wantOK)
		}
	}
}

func TestPersistedTimingRejectsMismatchedVFR(t *testing.T) {
	zero := int64(0)
	cfr := &media.Source{
		StartTicks: &zero,
		Streams:    []media.MediaStream{{Type: "Video", RFrameRate: "24000/1001", AverageFrameRate: 24000.0 / 1001.0}},
	}
	if _, _, ok := persistedTiming(cfr); !ok {
		t.Error("expected persistedTiming to accept matching CFR source")
	}
	vfr := &media.Source{
		StartTicks: &zero,
		Streams:    []media.MediaStream{{Type: "Video", RFrameRate: "120/1", AverageFrameRate: 23.25}},
	}
	if _, _, ok := persistedTiming(vfr); ok {
		t.Error("expected persistedTiming to reject mismatched VFR source")
	}
}

func TestProbeCacheCachesPinRate(t *testing.T) {
	var c probeCache
	key := probeKey{source: "src-vfr", etag: "etag-1", confined: true}
	// A prior timing() call (such as start=0 with burned subtitles) must not
	// mask timingWithRate() on a subsequent restart.
	if base, fd, err := c.timing(key, func() (float64, float64, error) {
		return 1.4, 1.0 / 120, nil
	}); err != nil || base != 1.4 || math.Abs(fd-1.0/120) > 1e-12 {
		t.Fatalf("timing() = (%v, %v, %v), want (1.4, 1/120, nil)", base, fd, err)
	}
	calls := 0
	for range 2 {
		base, fd, pin, err := c.timingWithRate(key, func() (float64, float64, string, error) {
			calls++
			return 1.4, 1.0 / 24, "24/1", nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if base != 1.4 || math.Abs(fd-1.0/24) > 1e-12 || pin != "24/1" {
			t.Fatalf("got (%v, %v, %q), want (1.4, 1/24, 24/1)", base, fd, pin)
		}
	}
	if calls != 1 {
		t.Fatalf("loader called %d times, want 1", calls)
	}
	// A subsequent timing() call sees the refined duration and preserves pinRate.
	if _, fd, err := c.timing(key, func() (float64, float64, error) {
		t.Fatal("timing() should hit cached rate-checked entry")
		return 0, 0, nil
	}); err != nil || math.Abs(fd-1.0/24) > 1e-12 {
		t.Fatalf("timing() after timingWithRate = (%v, %v), want (1/24, nil)", fd, err)
	}
	if _, fd, pin, err := c.timingWithRate(key, func() (float64, float64, string, error) {
		t.Fatal("timingWithRate() should remain cached")
		return 0, 0, "", nil
	}); err != nil || math.Abs(fd-1.0/24) > 1e-12 || pin != "24/1" {
		t.Fatalf("timingWithRate() after timing = (%v, %q, %v), want (1/24, 24/1, nil)", fd, pin, err)
	}
}

func writeVFRShim(t *testing.T, rRate, avgRate, tbLine, grid string, failRate bool) string {
	t.Helper()
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "log")
	rateScript := `echo "#tb 0: ` + tbLine + `"`
	if failRate {
		rateScript = `echo "rate boom" >&2; exit 1`
	}
	script := `#!/bin/sh
case "$0" in
*ffprobe)
	case " $* " in
	*format=format_name*)
		echo '{"packets":[{"pts_time":"0.000000","flags":"K__"}],"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2"}}'
		;;
	*format=start_time*)
		echo "ffprobe timing" >> "` + log + `"
		echo '{"format":{"start_time":"0.000000"},"streams":[{"r_frame_rate":"` + rRate + `","avg_frame_rate":"` + avgRate + `"}]}'
		;;
	*-read_intervals*)
		echo "12.000000,"
		echo "12.041667,"
		;;
	*) echo "unexpected ffprobe: $*" >&2; exit 2 ;;
	esac
	;;
*ffmpeg)
	case " $* " in
	*rawvideo*)
		echo "ffmpeg rate" >> "` + log + `"
		` + rateScript + `
		;;
	*framecrc*)
		echo "#format: frame checksums"
		echo "1, ` + grid + `, ` + grid + `, 1024, 100, 0x00000000"
		;;
	*) echo "unexpected ffmpeg: $*" >&2; exit 2 ;;
	esac
	;;
esac
`
	for _, name := range []string{"ffprobe", "ffmpeg"} {
		path := filepath.Join(bin, name)
		if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return log
}

func TestSourceTimingWithRateAndCommandPin(t *testing.T) {
	t.Run("matching rates skip output probe", func(t *testing.T) {
		log := writeVFRShim(t, "24/1", "24/1", "1/24", "-1024", false)
		base, fd, pin, err := sourceTimingWithRate(context.Background(), "/media/film.mkv")
		if err != nil {
			t.Fatal(err)
		}
		if base != 0 || math.Abs(fd-1.0/24) > 1e-12 || pin != "" {
			t.Fatalf("got (%v, %v, %q), want (0, 1/24, \"\")", base, fd, pin)
		}
		if raw, _ := os.ReadFile(log); strings.Contains(string(raw), "ffmpeg rate") {
			t.Fatalf("unexpected output rate probe for matching rates:\n%s", raw)
		}
	})

	t.Run("mismatched vfr pins output rate and uses output frame duration", func(t *testing.T) {
		log := writeVFRShim(t, "120/1", "93/4", "1/24", "-1024", false)
		spec := playback.Spec{AudioIndex: 1, VideoBitrate: 1_500_000, AudioBitrate: 128_000, Width: 320, Height: 180}
		cmd, err := Command(context.Background(), "/media/vfr.mp4", spec, 3, t.TempDir(), "", nil, x264, gpuDecode{})
		if err != nil {
			t.Fatal(err)
		}
		if raw, _ := os.ReadFile(log); !strings.Contains(string(raw), "ffmpeg rate") {
			t.Fatalf("expected output rate probe for mismatched rates:\n%s", raw)
		}
		rIdx := slices.Index(cmd.Args, "-r")
		if rIdx < 0 || rIdx+1 >= len(cmd.Args) || cmd.Args[rIdx+1] != "24/1" {
			t.Fatalf("expected -r 24/1 in args: %v", cmd.Args)
		}
		// Audio cut at 12.0s with 24 fps reorder (2/24s = 83.33ms) -> 11.91667s -> 572000 samples -> ceil((572000+1024)/1024)*1024-1024 = 572416.
		// With the old 120 fps r_frame_rate it was 11.98333s -> 575488 (3 AAC packets / 64 ms late).
		if got := strings.Join(cmd.Args, " "); !strings.Contains(got, `noise=drop=lt(pts\,572416)`) {
			t.Fatalf("expected audio drop threshold 572416 (24 fps), args: %s", got)
		}
		if got := strings.Join(cmd.Args, " "); !strings.Contains(got, "round(t/0.041666666666666664)+288") {
			t.Fatalf("expected keyframesAt at 24 fps (framesBefore=288), args: %s", got)
		}
	})

	t.Run("mismatched vfr where ffmpeg picks r_frame_rate still pins -r", func(t *testing.T) {
		writeVFRShim(t, "120/1", "23/1", "1/120", "-1024", false)
		_, fd, pin, err := sourceTimingWithRate(context.Background(), "/media/vfr.mp4")
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(fd-1.0/120) > 1e-12 || pin != "120/1" {
			t.Fatalf("got (%v, %q), want (1/120, 120/1)", fd, pin)
		}
	})

	t.Run("start 0 subtitle burn reuses persistedBase on mismatched vfr", func(t *testing.T) {
		log := writeVFRShim(t, "120/1", "93/4", "1/24", "-1024", false)
		zero := int64(0)
		src := &media.Source{
			StartTicks: &zero,
			Streams:    []media.MediaStream{{Type: "Video", RFrameRate: "120/1", AverageFrameRate: 23.25}},
		}
		sub := 2
		spec := playback.Spec{AudioIndex: 1, Subtitle: &sub, VideoBitrate: 1_500_000, AudioBitrate: 128_000, Width: 320, Height: 180}
		if _, err := commandWithSource(context.Background(), "/media/vfr.mp4", spec, 0, t.TempDir(), sampleASS, nil, x264, gpuDecode{}, nil, probeKey{}, src); err != nil {
			t.Fatal(err)
		}
		if raw, _ := os.ReadFile(log); len(raw) > 0 {
			t.Fatalf("expected zero probes for start=0 burn with persistedBase:\n%s", raw)
		}
	})

	t.Run("fragmentCommand caches recode timing probes across restarts", func(t *testing.T) {
		log := writeVFRShim(t, "120/1", "93/4", "1/24", "-1024", false)
		var cache probeCache
		pkey := probeKey{source: "src-vfr", etag: "etag-1", confined: true}
		spec := playback.Spec{AudioIndex: 1, VideoBitrate: 1_500_000, AudioBitrate: 128_000, Width: 320, Height: 180, Recode: "h264"}
		for range 2 {
			cmd, err := fragmentCommand(context.Background(), "/media/vfr.mp4", spec, "h264", 12, 12, t.TempDir(), []float64{12, 16}, -1, nil, &cache, pkey)
			if err != nil {
				t.Fatal(err)
			}
			rIdx := slices.Index(cmd.Args, "-r")
			if rIdx < 0 || rIdx+1 >= len(cmd.Args) || cmd.Args[rIdx+1] != "24/1" {
				t.Fatalf("expected -r 24/1 in recode args: %v", cmd.Args)
			}
		}
		raw, _ := os.ReadFile(log)
		if got := strings.Count(string(raw), "ffprobe timing"); got != 1 {
			t.Fatalf("expected 1 timing probe across 2 calls, got %d:\n%s", got, raw)
		}
		if got := strings.Count(string(raw), "ffmpeg rate"); got != 1 {
			t.Fatalf("expected 1 output rate probe across 2 calls, got %d:\n%s", got, raw)
		}
	})

	t.Run("implausible container timebase keeps r_frame_rate", func(t *testing.T) {
		writeVFRShim(t, "120/1", "23/1", "1/90000", "-1024", false)
		_, fd, pin, err := sourceTimingWithRate(context.Background(), "/media/vfr.mp4")
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(fd-1.0/120) > 1e-12 || pin != "" {
			t.Fatalf("got (%v, %q), want (1/120, \"\")", fd, pin)
		}
	})

	t.Run("output rate probe failure surfaces error", func(t *testing.T) {
		writeVFRShim(t, "120/1", "93/4", "", "-1024", true)
		if _, _, _, err := sourceTimingWithRate(context.Background(), "/media/vfr.mp4"); err == nil {
			t.Fatal("expected error when output rate probe fails")
		}
	})

	t.Run("start 0 does not probe output rate", func(t *testing.T) {
		log := writeVFRShim(t, "120/1", "93/4", "1/24", "-1024", false)
		spec := playback.Spec{AudioIndex: 1, VideoBitrate: 1_500_000, AudioBitrate: 128_000, Width: 320, Height: 180}
		cmd, err := Command(context.Background(), "/media/vfr.mp4", spec, 0, t.TempDir(), "", nil, x264, gpuDecode{})
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(cmd.Args, "-r") {
			t.Fatalf("unexpected -r at start 0: %v", cmd.Args)
		}
		if raw, _ := os.ReadFile(log); len(raw) > 0 {
			t.Fatalf("unexpected probes at start 0:\n%s", raw)
		}
	})
}
