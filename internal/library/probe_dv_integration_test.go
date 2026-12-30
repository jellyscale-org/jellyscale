//go:build integration

package library

import (
	"context"
	"path/filepath"
	"testing"

	"jellyscale/internal/media"
	"jellyscale/internal/testenv"
)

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
