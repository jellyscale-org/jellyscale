package transcode

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
)

func scriptedFFmpeg(t *testing.T, body string) func(context.Context, string, ...string) *exec.Cmd {
	t.Helper()
	bin := t.TempDir()
	path := filepath.Join(bin, "ffmpeg")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return func(ctx context.Context, _ string, args ...string) *exec.Cmd {
		return exec.CommandContext(ctx, path, args...)
	}
}

func TestDiscoverGPUProbesEncodeRateControlAndVPP(t *testing.T) {
	dir := t.TempDir()
	node := filepath.Join(dir, "renderD128")
	if err := os.WriteFile(node, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("full EncSlice with VBR CBR CQP and both VPP filters", func(t *testing.T) {
		cmd := scriptedFFmpeg(t, `
case " $* " in
  *"h264_vaapi -low_power 0"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSlice (6)." >&2
    exit 0
    ;;
  *"scale_vaapi"*|*"tonemap_vaapi"*|*"-hwaccel vaapi"*)
    exit 0
    ;;
esac
exit 1
`)
		got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Open: func(string) error { return nil }, Command: cmd})
		if got.Device != node {
			t.Fatalf("device = %q, want %q", got.Device, node)
		}
		if got.Caps.EncodeFamily != "h264_vaapi" || got.Caps.Entrypoint != EntrypointEncSlice {
			t.Fatalf("caps encode = (%q, %q), want (h264_vaapi, EncSlice)", got.Caps.EncodeFamily, got.Caps.Entrypoint)
		}
		if !slices.Equal(got.Caps.RateControl, []RateControlMode{RateControlVBR, RateControlCBR, RateControlCQP}) {
			t.Fatalf("rate control = %v, want [vbr cbr cqp]", got.Caps.RateControl)
		}
		if !got.Caps.VPPScale || !got.Caps.VPPToneMap || !got.Caps.SupportsBitrateControl() || got.Caps.IsCQPOnly() {
			t.Fatalf("unexpected caps: %+v", got.Caps)
		}
		if note := got.Caps.DiagnosticNote(); note != "" {
			t.Fatalf("expected empty diagnostic note for full node, got %q", note)
		}
	})

	t.Run("LP CQP-only without HuC or tonemap_vaapi", func(t *testing.T) {
		cmd := scriptedFFmpeg(t, `
case " $* " in
  *"h264_vaapi -low_power 0"*)
    exit 1
    ;;
  *"h264_vaapi -low_power 1 -rc_mode CQP"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSliceLP (8)." >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 1"*)
    echo "Driver does not support VBR/CBR RC mode" >&2
    exit 1
    ;;
  *"tonemap_vaapi"*)
    exit 1
    ;;
  *"scale_vaapi"*|*"-hwaccel vaapi"*)
    exit 0
    ;;
esac
exit 1
`)
		got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Open: func(string) error { return nil }, Command: cmd})
		if got.Caps.Entrypoint != EntrypointEncSliceLP {
			t.Fatalf("entrypoint = %q, want EncSliceLP", got.Caps.Entrypoint)
		}
		if !got.Caps.IsCQPOnly() || got.Caps.SupportsBitrateControl() {
			t.Fatalf("expected CQP-only caps, got %+v", got.Caps)
		}
		if !got.Caps.VPPScale || got.Caps.VPPToneMap {
			t.Fatalf("unexpected VPP caps: %+v", got.Caps)
		}
		note := got.Caps.DiagnosticNote()
		for _, want := range []string{"CQP-only", "HuC", "tonemap_vaapi unavailable"} {
			if !strings.Contains(note, want) {
				t.Fatalf("expected %q in diagnostic note, got %q", want, note)
			}
		}
	})

	t.Run("rejects silent fallback to CQP and honors reported LP entrypoint", func(t *testing.T) {
		cmd := scriptedFFmpeg(t, `
case " $* " in
  *"h264_vaapi -low_power 0 -rc_mode VBR"*)
    echo "Driver does not support VBR RC mode; falling back to CQP" >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 0 -rc_mode CBR"*)
    echo "using CQP rate control" >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 0 -rc_mode CQP"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSliceLP (8)." >&2
    exit 0
    ;;
  *"-hwaccel vaapi"*)
    exit 0
    ;;
esac
exit 1
`)
		got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Open: func(string) error { return nil }, Command: cmd})
		if got.Caps.Entrypoint != EntrypointEncSliceLP {
			t.Fatalf("expected stderr-reported EncSliceLP, got %q", got.Caps.Entrypoint)
		}
		if !got.Caps.IsCQPOnly() || got.Caps.SupportsBitrateControl() {
			t.Fatalf("silent fallback must be rejected as CQP-only, got %+v", got.Caps)
		}
	})

	t.Run("decode-only node when encode fails", func(t *testing.T) {
		cmd := scriptedFFmpeg(t, `
case " $* " in
  *"-hwaccel vaapi"*) exit 0 ;;
esac
exit 1
`)
		got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Open: func(string) error { return nil }, Command: cmd})
		if got.Caps.EncodeFamily != "" || got.Caps.SupportsBitrateControl() || got.Caps.IsCQPOnly() {
			t.Fatalf("expected decode-only caps, got %+v", got.Caps)
		}
		if !strings.Contains(got.Caps.DiagnosticNote(), "decode-only") {
			t.Fatalf("expected decode-only diagnostic note, got %q", got.Caps.DiagnosticNote())
		}
	})
}

func TestGPUCapabilitiesFlagRoundTripAndPlacement(t *testing.T) {
	fullCaps := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlVBR, RateControlCBR, RateControlCQP},
		VPPScale:     true,
		VPPToneMap:   true,
	}
	cqpOnlyCaps := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSliceLP,
		RateControl:  []RateControlMode{RateControlCQP},
		VPPScale:     true,
	}

	merge := func(base map[string]float64, caps GPUCapabilities) map[string]float64 {
		out := make(map[string]float64, len(base)+8)
		for k, v := range base {
			out[k] = v
		}
		for k, v := range caps.ToFlags() {
			out[k] = v
		}
		return out
	}

	// Empty flags marshal as "{}" (never "null") so Postgres jsonb || stays an object.
	emptyRaw, err := json.Marshal((GPUCapabilities{}).ToFlags())
	if err != nil || string(emptyRaw) != "{}" {
		t.Fatalf("empty flags JSON = %q err=%v, want {}", string(emptyRaw), err)
	}

	// Round-trip preserves capacity classes and is readable as map[string]float64.
	encoded, err := json.Marshal(merge(map[string]float64{"live-sdr-hd": 4.0}, fullCaps))
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]float64
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("old-pod map[string]float64 decode failed: %v", err)
	}
	if decoded["live-sdr-hd"] != 4.0 {
		t.Fatalf("capacity class lost: %v", decoded)
	}
	gotCaps := gpuCapabilitiesFromClasses(decoded)
	if !gotCaps.SupportsBitrateControl() || !gotCaps.VPPScale || !gotCaps.VPPToneMap || gotCaps.Entrypoint != EntrypointEncSlice {
		t.Fatalf("round-trip caps mismatch: %+v", gotCaps)
	}

	// Mixed-cluster placement: CQP-only node has MORE cores than VBR node.
	cqpNode := capNode{
		ID: "cqp-only", Cores: 8, Start: 8, Memory: 8 * playback.GiB, Scratch: 8 * playback.GiB,
		GPU:     []string{string(DecodeH264), string(DecodeHEVC10)},
		Classes: merge(map[string]float64{"live-sdr-hd": 8}, cqpOnlyCaps),
	}
	vbrNode := capNode{
		ID: "vbr-full", Cores: 4, Start: 4, Memory: 8 * playback.GiB, Scratch: 8 * playback.GiB,
		GPU:     []string{string(DecodeH264), string(DecodeHEVC10)},
		Classes: merge(map[string]float64{"live-sdr-hd": 4}, fullCaps),
	}
	oldNode := capNode{
		ID: "old-pod", Cores: 6, Start: 6, Memory: 8 * playback.GiB, Scratch: 8 * playback.GiB,
		GPU:     []string{string(DecodeH264)},
		Classes: map[string]float64{"live-sdr-hd": 6},
	}

	cappedHW := capJob{
		Cost: 1.4, Memory: playback.GiB, Scratch: playback.GiB, Class: "live-sdr-hd",
		HWEncode: encodeFamilyH264VAAPI, BitrateCapped: true, RequireVPPScale: true,
	}
	// Must choose vbr-full, never cqp-only or old-pod.
	if adm := judge([]capNode{cqpNode, vbrNode, oldNode}, nil, cappedHW); adm.Reason != "" || !slices.Equal(adm.Workers, []string{"vbr-full"}) {
		t.Fatalf("capped HW encode admission = %+v, want [vbr-full]", adm)
	}
	// Without vbr-full, capped HW encode is refused — never silently relaxed onto CQP-only.
	if adm := judge([]capNode{cqpNode, oldNode}, nil, cappedHW); adm.Reason != playback.NoWorkerHoldsIt {
		t.Fatalf("capped HW encode without bitrate control = %+v, want %s", adm, playback.NoWorkerHoldsIt)
	}

	// Uncapped HW encode may run on CQP-only (and never on old pod without encode caps).
	uncappedHW := cappedHW
	uncappedHW.BitrateCapped = false
	if adm := judge([]capNode{cqpNode, oldNode}, nil, uncappedHW); adm.Reason != "" || !slices.Equal(adm.Workers, []string{"cqp-only"}) {
		t.Fatalf("uncapped HW encode admission = %+v, want [cqp-only]", adm)
	}

	// Tone-map VPP requirement excludes CQP-only (lacks tonemap_vaapi) and picks vbr-full.
	vppTMJob := uncappedHW
	vppTMJob.RequireVPPToneMap = true
	if adm := judge([]capNode{cqpNode, vbrNode}, nil, vppTMJob); adm.Reason != "" || !slices.Equal(adm.Workers, []string{"vbr-full"}) {
		t.Fatalf("VPP tonemap admission = %+v, want [vbr-full]", adm)
	}

	// Decode + CPU encode stays eligible on CQP-only and old pods.
	cpuDecode := capJob{
		Cost: 1.4, GPUCost: 1.246, RestartGPUCost: 1.4, Memory: playback.GiB, Scratch: playback.GiB,
		Class: "live-sdr-hd", Decode: DecodeH264,
	}
	if adm := judge([]capNode{cqpNode}, nil, cpuDecode); adm.Reason != "" || !slices.Equal(adm.Workers, []string{"cqp-only"}) {
		t.Fatalf("decode+CPU encode on cqp-only = %+v, want admitted", adm)
	}
	if adm := judge([]capNode{oldNode}, nil, cpuDecode); adm.Reason != "" || !slices.Equal(adm.Workers, []string{"old-pod"}) {
		t.Fatalf("decode+CPU encode on old-pod = %+v, want admitted", adm)
	}
}

func TestLiveGPUProfilesUpdatesCapabilityFlags(t *testing.T) {
	w := &Worker{
		ID: "w1",
		GPU: &GPUDecode{
			Device:   "/dev/dri/renderD128",
			Profiles: map[DecodeProfile]bool{DecodeH264: true},
			Caps: GPUCapabilities{
				EncodeFamily: encodeFamilyH264VAAPI,
				Entrypoint:   EntrypointEncSliceLP,
				RateControl:  []RateControlMode{RateControlCQP},
				VPPScale:     true,
			},
		},
	}
	nodes := []capNode{{
		ID: "w1", Cores: 4, Start: 4,
		GPU:     []string{"h264", "hevc10"},
		Classes: map[string]float64{"live-sdr-hd": 4, gpuEncH264VAAPIFull: 1, gpuRCVBRKey: 1},
	}}
	w.liveGPUProfiles(nodes)
	caps := nodes[0].GPUCapabilities()
	if !caps.IsCQPOnly() || caps.SupportsBitrateControl() || !caps.VPPScale {
		t.Fatalf("liveGPUProfiles did not replace stale flags: %+v", caps)
	}
	if nodes[0].Classes["live-sdr-hd"] != 4 {
		t.Fatalf("liveGPUProfiles clobbered capacity rating: %v", nodes[0].Classes)
	}
	if !slices.Equal(nodes[0].GPU, []string{"h264"}) {
		t.Fatalf("liveGPUProfiles did not refresh decode profiles: %v", nodes[0].GPU)
	}
}
