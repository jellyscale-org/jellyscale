//go:build integration

package library

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

func TestReadDolbyVisionP7LayerMatchesProbeInput(t *testing.T) {
	testenv.FFmpeg(t)
	cases := []struct {
		name string
		rpu  *testenv.DVRPU
		want string
	}{
		{"mel", &testenv.DVRPU{CoefLog2Denom: 14}, media.DolbyVisionMEL},
		{"fel", &testenv.DVRPU{CoefLog2Denom: 14, ELSpatial: true, NLQOffset: 512, SlopeFrac: 1024, ThresholdFrac: 64}, media.DolbyVisionFEL},
		{"disable residual unknown", &testenv.DVRPU{DisableResidual: true, CoefLog2Denom: 14}, media.DolbyVisionUnknown},
		{"missing rpu unknown", nil, media.DolbyVisionUnknown},
	}
	dir := t.TempDir()
	posix := store.NewPosix(dir)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			name := "sample-" + tc.name + ".mp4"
			path := filepath.Join(dir, name)
			if err := testenv.MakeDVProfile7Film(path, tc.rpu); err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			obj, err := posix.Stat(context.Background(), name)
			if err != nil {
				t.Fatal(err)
			}
			obj.Size = info.Size()
			got, err := ReadDolbyVisionP7Layer(context.Background(), posix, obj, 0)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("ReadDolbyVisionP7Layer = %q, want %q", got, tc.want)
			}
		})
	}
	if _, err := ReadDolbyVisionP7Layer(context.Background(), posix, store.Object{Key: "x.mp4"}, -1); err == nil {
		t.Fatal("expected error for negative stream index")
	}
}

func TestReadDolbyVisionP7LayerNonZeroStreamIndexAndMKV(t *testing.T) {
	testenv.FFmpeg(t)
	dir := t.TempDir()
	posix := store.NewPosix(dir)

	cases := []struct {
		name string
		ext  string
		rpu  *testenv.DVRPU
		want string
	}{
		{"mp4 mel index 1", ".mp4", &testenv.DVRPU{CoefLog2Denom: 14}, media.DolbyVisionMEL},
		{"mkv mel index 1", ".mkv", &testenv.DVRPU{CoefLog2Denom: 14}, media.DolbyVisionMEL},
		{"mkv fel index 1", ".mkv", &testenv.DVRPU{CoefLog2Denom: 14, ELSpatial: true, NLQOffset: 512, SlopeFrac: 1024, ThresholdFrac: 64}, media.DolbyVisionFEL},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := filepath.Join(dir, "src-"+string(rune('a'+i))+".mp4")
			if err := testenv.MakeDVProfile7Film(src, tc.rpu); err != nil {
				t.Fatal(err)
			}
			// Place audio at stream index 0 and Dolby Vision video at stream index 1.
			outName := "nonzero-" + string(rune('a'+i)) + tc.ext
			outPath := filepath.Join(dir, outName)
			args := []string{
				"-nostdin", "-v", "error", "-y",
				"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=1",
				"-i", src,
				"-map", "0:a:0", "-map", "1:v:0",
				"-c:a", "aac", "-c:v", "copy",
			}
			if tc.ext == ".mp4" {
				args = append(args, "-tag:v", "hvc1", "-strict", "unofficial")
			}
			args = append(args, outPath)
			if out, err := testenv.Command(t, "ffmpeg", args...).CombinedOutput(); err != nil {
				t.Fatalf("ffmpeg: %v: %s", err, out)
			}
			info, err := os.Stat(outPath)
			if err != nil {
				t.Fatal(err)
			}
			obj, err := posix.Stat(context.Background(), outName)
			if err != nil {
				t.Fatal(err)
			}
			obj.Size = info.Size()
			got, err := ReadDolbyVisionP7Layer(context.Background(), posix, obj, 1)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("ReadDolbyVisionP7Layer(streamIndex=1) = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProbeInputClassifiesRealFFprobeDolbyVisionProfile7RPUs(t *testing.T) {
	testenv.FFmpeg(t)
	cases := []struct {
		name string
		rpu  *testenv.DVRPU
		want string
	}{
		{"mel denom 14", &testenv.DVRPU{CoefLog2Denom: 14}, media.DolbyVisionMEL},
		{"mel denom 23", &testenv.DVRPU{CoefLog2Denom: 23}, media.DolbyVisionMEL},
		{"mel float", &testenv.DVRPU{CoefDataType: 1}, media.DolbyVisionMEL},
		{"fel nlq", &testenv.DVRPU{CoefLog2Denom: 14, ELSpatial: true, NLQOffset: 512, SlopeFrac: 1024, ThresholdFrac: 64}, media.DolbyVisionFEL},
		{"fel float", &testenv.DVRPU{CoefDataType: 1, NLQOffset: 512, SlopeFrac: 1, ThresholdFrac: 1}, media.DolbyVisionFEL},
		{"disable residual unknown", &testenv.DVRPU{DisableResidual: true, CoefLog2Denom: 14}, media.DolbyVisionUnknown},
		{"missing rpu unknown", nil, media.DolbyVisionUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sample.mp4")
			if err := testenv.MakeDVProfile7Film(path, tc.rpu); err != nil {
				t.Fatal(err)
			}
			probe, err := ProbeInput(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			if probe.Picture == nil || probe.Picture.DolbyVision == nil {
				t.Fatalf("missing dolbyVision: %+v", probe.Picture)
			}
			if probe.Picture.DolbyVision.Profile != 7 {
				t.Fatalf("profile = %d, want 7", probe.Picture.DolbyVision.Profile)
			}
			if got := probe.Picture.DolbyVision.EnhancementLayer; got != tc.want {
				t.Errorf("EnhancementLayer = %q, want %q", got, tc.want)
			}
		})
	}
}
