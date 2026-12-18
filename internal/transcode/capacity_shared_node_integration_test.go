//go:build integration

package transcode

import (
	"math"
	"testing"

	playback "jellyscale/internal/spec"
)

// gpuHDRSpec is a 4K HDR HEVC10 tone-map: 3.6 cores on the CPU, and 3.276 at a restart on a worker that found
// hevc10. It is pointed at the rig's film, so a helper's row is a real one.
func gpuHDRSpec(t *testing.T, r *rig) playback.Spec {
	t.Helper()
	film := playback.Spec{Item: r.spec.Item, Source: r.spec.Source, ETag: r.spec.ETag,
		SourceCodec: "hevc", SourceHeight: 2160, Width: 1920, Height: 1080, ToneMap: playback.PQ,
		VideoBitrate: 8_000_000, AudioBitrate: 128_000 + specSerial.Add(1), GPUDecode: playback.DecodeHEVC10}
	if film.Cost() != 3.6 || math.Abs(film.RestartGPUCost(film.GPUDecode)-3.276) > 1e-9 {
		t.Fatalf("the film is %+v at %v cores, want 3.6 and a restart GPU price of 3.276", film, film.Cost())
	}
	return film
}

// gpupairCores is above the share of the restart GPU price (0.65 * 3.276 = 2.1294), below the CPU one (0.65 * 3.6 = 2.34).
const gpuPairCores = 2.2

// A helper that seeks before its input is charged what it costs the worker that will claim it, not the CPU price of
// its spec: a partner that found hevc10 has room for its share at 3.276, and has none at 3.6 or when 2.1294 does not
// fit. The helper's start is set from the segment it is asked for, so costFor picks the restart price. Mutant:
// roomForHelper that prices the helper at the CPU cost, or tryHelper that leaves the price's start at zero (the
// from-start GPU price of 2.628, whose share of 1.708 fits 2.0).
func TestRoomForHelperChargesTheGPUPrice(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cores float64
		gpu   bool
		want  int
	}{
		{"the partner found hevc10", gpuPairCores, true, 1},
		{"the partner has no GPU", gpuPairCores, false, 0},
		{"the partner found hevc10 but is below the restart share", 2.0, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, nil)
			r.addNode(t, "a", tc.cores, playback.OutputVersion)
			r.addNode(t, "b", tc.cores, playback.OutputVersion)
			if tc.gpu {
				r.exec(t, "UPDATE transcode_nodes SET gpu_decode_profiles = '{hevc10}' WHERE id = 'b'")
			}
			film := gpuHDRSpec(t, r)
			id := r.addJob(t, film, "running", "a", false, 0)
			r.watchedBy(t, film, "device")
			r.askHelpers(t, &Worker{Pool: r.pool, ID: "a", Cores: tc.cores}, film, id, 3)
			if got := r.helperRowsAll(t); got != tc.want {
				t.Errorf("%d helper rows, want %d (each worker holds %v cores)", got, tc.want, tc.cores)
			}
		})
	}
}
