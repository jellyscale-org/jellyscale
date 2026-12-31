package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

	t.Run("full EncSlice with QVBR VBR CBR CQP and both VPP filters", func(t *testing.T) {
		cmd := scriptedFFmpeg(t, `
case " $* " in
  *"h264_vaapi -low_power 0 -rc_mode QVBR -global_quality 24 -b:v 1M -maxrate 1M -bufsize 1M"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSlice (6)." >&2
    echo "[h264_vaapi] RC mode: QVBR." >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 0 -rc_mode VBR"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSlice (6)." >&2
    echo "[h264_vaapi] Driver does not support some wanted packed headers (wanted 0xd, found 0x1)." >&2
    echo "[h264_vaapi] Driver does not support BLBRC." >&2
    echo "[h264_vaapi] RC mode: VBR." >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 0 -rc_mode CBR"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSlice (6)." >&2
    echo "[h264_vaapi] RC mode: CBR." >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 0 -rc_mode CQP"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSlice (6)." >&2
    echo "[h264_vaapi] RC mode: CQP." >&2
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
		if !slices.Equal(got.Caps.RateControl, []RateControlMode{RateControlVBR, RateControlQVBR, RateControlCBR, RateControlCQP}) {
			t.Fatalf("rate control = %v, want [vbr qvbr cbr cqp]", got.Caps.RateControl)
		}
		if !got.Caps.VPPScale || !got.Caps.VPPToneMap || !got.Caps.SupportsBitrateControl() || got.Caps.IsCQPOnly() {
			t.Fatalf("unexpected caps: %+v", got.Caps)
		}
		if note := got.Caps.DiagnosticNote(); note != "" {
			t.Fatalf("expected empty diagnostic note for full node, got %q", note)
		}
	})

	t.Run("driver without QVBR falls back cleanly to VBR CBR CQP", func(t *testing.T) {
		cmd := scriptedFFmpeg(t, `
case " $* " in
  *"h264_vaapi -low_power 0 -rc_mode QVBR"*)
    echo "[h264_vaapi] Driver does not support QVBR RC mode (supported modes: CQP, CBR, VBR)." >&2
    exit 1
    ;;
  *"h264_vaapi -low_power 0 -rc_mode VBR"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSlice (6)." >&2
    echo "[h264_vaapi] RC mode: VBR." >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 0 -rc_mode CBR"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSlice (6)." >&2
    echo "[h264_vaapi] RC mode: CBR." >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 0 -rc_mode CQP"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSlice (6)." >&2
    echo "[h264_vaapi] RC mode: CQP." >&2
    exit 0
    ;;
  *"scale_vaapi"*|*"tonemap_vaapi"*|*"-hwaccel vaapi"*)
    exit 0
    ;;
esac
exit 1
`)
		got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Open: func(string) error { return nil }, Command: cmd})
		if !slices.Equal(got.Caps.RateControl, []RateControlMode{RateControlVBR, RateControlCBR, RateControlCQP}) {
			t.Fatalf("rate control = %v, want [vbr cbr cqp]", got.Caps.RateControl)
		}
		if !got.Caps.SupportsBitrateControl() || got.Caps.HasRateControl(RateControlQVBR) {
			t.Fatalf("unexpected caps without QVBR: %+v", got.Caps)
		}
	})

	t.Run("QVBR function not implemented still discovers VBR CBR CQP", func(t *testing.T) {
		cmd := scriptedFFmpeg(t, `
case " $* " in
  *"h264_vaapi -low_power 0 -rc_mode QVBR"*)
    echo "[h264_vaapi] Function not implemented" >&2
    exit 1
    ;;
  *"h264_vaapi -low_power 0 -rc_mode VBR"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSlice (6)." >&2
    echo "[h264_vaapi] RC mode: VBR." >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 0 -rc_mode CBR"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSlice (6)." >&2
    echo "[h264_vaapi] RC mode: CBR." >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 0 -rc_mode CQP"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSlice (6)." >&2
    echo "[h264_vaapi] RC mode: CQP." >&2
    exit 0
    ;;
  *"scale_vaapi"*|*"tonemap_vaapi"*|*"-hwaccel vaapi"*)
    exit 0
    ;;
esac
exit 1
`)
		got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Open: func(string) error { return nil }, Command: cmd})
		if !slices.Equal(got.Caps.RateControl, []RateControlMode{RateControlVBR, RateControlCBR, RateControlCQP}) {
			t.Fatalf("rate control = %v, want [vbr cbr cqp]", got.Caps.RateControl)
		}
		if !got.Caps.SupportsBitrateControl() || got.Caps.HasRateControl(RateControlQVBR) {
			t.Fatalf("unexpected caps when QVBR returns unimplemented: %+v", got.Caps)
		}
	})

	t.Run("rejects silent fallback from QVBR to VBR or CQP", func(t *testing.T) {
		cmd := scriptedFFmpeg(t, `
case " $* " in
  *"h264_vaapi -low_power 0 -rc_mode QVBR"*)
    echo "[h264_vaapi] RC mode: VBR." >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 0 -rc_mode VBR"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSlice (6)." >&2
    echo "[h264_vaapi] RC mode: VBR." >&2
    exit 0
    ;;
  *"-hwaccel vaapi"*)
    exit 0
    ;;
esac
exit 1
`)
		got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Open: func(string) error { return nil }, Command: cmd})
		if got.Caps.HasRateControl(RateControlQVBR) || !got.Caps.HasRateControl(RateControlVBR) {
			t.Fatalf("silent QVBR->VBR fallback must be rejected, got %+v", got.Caps)
		}
	})

	t.Run("LP CQP-only without HuC or tonemap_vaapi", func(t *testing.T) {
		cmd := scriptedFFmpeg(t, `
case " $* " in
  *"h264_vaapi -low_power 0"*)
    echo "[h264_vaapi] No usable encoding entrypoint found for profile VAProfileH264High (7)." >&2
    exit 1
    ;;
  *"h264_vaapi -low_power 1 -rc_mode CQP"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSliceLP (8)." >&2
    echo "[h264_vaapi] RC mode: CQP." >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 1"*)
    echo "Driver does not support VBR RC mode" >&2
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
    echo "Driver does not support VBR RC mode; assuming CQP only" >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 0 -rc_mode CBR"*)
    echo "[h264_vaapi] RC mode: CQP." >&2
    exit 0
    ;;
  *"h264_vaapi -low_power 0 -rc_mode CQP"*)
    echo "[h264_vaapi] Using VAAPI entrypoint VAEntrypointEncSliceLP (8)." >&2
    echo "[h264_vaapi] RC mode: CQP." >&2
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

	t.Run("skips redundant RC probes when entrypoint is absent", func(t *testing.T) {
		callLog := filepath.Join(t.TempDir(), "calls.log")
		cmd := scriptedFFmpeg(t, `
echo "$*" >> `+shellQuote(callLog)+`
case " $* " in
  *"h264_vaapi -low_power 0"*)
    echo "[h264_vaapi] No usable encoding entrypoint found for profile VAProfileH264High (7)." >&2
    exit 1
    ;;
  *"h264_vaapi -low_power 1"*)
    echo "[h264_vaapi] Function not implemented" >&2
    exit 1
    ;;
  *"-hwaccel vaapi"*)
    exit 0
    ;;
esac
exit 1
`)
		got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Open: func(string) error { return nil }, Command: cmd})
		if got.Caps.EncodeFamily != "" {
			t.Fatalf("expected no encode family, got %+v", got.Caps)
		}
		raw, err := os.ReadFile(callLog)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		lp0, lp1 := 0, 0
		for _, l := range lines {
			if strings.Contains(l, "-low_power 0") {
				lp0++
			}
			if strings.Contains(l, "-low_power 1") {
				lp1++
			}
		}
		if lp0 != 1 || lp1 != 1 {
			t.Fatalf("expected 1 probe per absent entrypoint, got lp0=%d lp1=%d", lp0, lp1)
		}
	})

	t.Run("logs warning when capability probe times out", func(t *testing.T) {
		cmd := scriptedFFmpeg(t, `
case " $* " in
  *"h264_vaapi"*)
    exec sleep 30
    ;;
  *"-hwaccel vaapi"*)
    exit 0
    ;;
esac
exit 1
`)
		var buf bytes.Buffer
		log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn}))
		got := DiscoverGPU(context.Background(), GPUProbe{Dir: dir, Timeout: 120 * time.Millisecond, Log: log, Open: func(string) error { return nil }, Command: cmd})
		if got.Device != node {
			t.Fatalf("expected device %q to remain discovered after decode succeeded, got %q", node, got.Device)
		}
		if !strings.Contains(buf.String(), "GPU capability probe timed out") {
			t.Fatalf("expected capability timeout warning, got: %s", buf.String())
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
		RateControl:  []RateControlMode{RateControlQVBR, RateControlVBR, RateControlCBR, RateControlCQP},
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
	if !gotCaps.SupportsBitrateControl() || !gotCaps.HasRateControl(RateControlQVBR) || !gotCaps.VPPScale || !gotCaps.VPPToneMap || gotCaps.Entrypoint != EntrypointEncSlice {
		t.Fatalf("round-trip caps mismatch: %+v", gotCaps)
	}
	qvbrOnly := GPUCapabilities{
		EncodeFamily: encodeFamilyH264VAAPI,
		Entrypoint:   EntrypointEncSlice,
		RateControl:  []RateControlMode{RateControlQVBR},
	}
	if !qvbrOnly.SupportsBitrateControl() || qvbrOnly.IsCQPOnly() {
		t.Fatalf("QVBR-only caps must report SupportsBitrateControl=true and IsCQPOnly=false: %+v", qvbrOnly)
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
