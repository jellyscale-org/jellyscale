package playback

import (
	"slices"
	"testing"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

func TestDistinctIncidentsCountAndResetAfterHealthyWindow(t *testing.T) {
	var row incident
	// Incident 1 at t=0: initial refusal begins incident #1.
	row, began, spent := refused(row, 0, 5*time.Millisecond)
	if !began || spent || row.count != 1 {
		t.Fatalf("first refusal: began=%v spent=%v count=%d, want true false 1", began, spent, row.count)
	}
	// Retry inside open incident 1 must NOT increment count.
	row, began, spent = refused(row, 8.005, 5*time.Millisecond)
	if began || spent || row.count != 1 {
		t.Fatalf("retry inside open incident: began=%v spent=%v count=%d, want false false 1", began, spent, row.count)
	}
	// Incident 2 after ReportEvery past wait end (t=30) begins incident #2.
	row, began, spent = row.refuse(clockAt(30), 0, 2*time.Second, testBudget)
	if !began || row.count != 2 {
		t.Fatalf("second distinct incident: began=%v count=%d, want true 2", began, row.count)
	}
	if got := row.columns().incident().count; got != 2 {
		t.Fatalf("column round-trip count=%d, want 2", got)
	}

	// Pause and seek must NOT reset count or budget.
	row, reset := row.reported(clockAt(40), 40_000, reportInterval{elapsed: 10 * time.Second, paused: true})
	if reset || row.count != 2 {
		t.Fatalf("pause reset incident: reset=%v count=%d, want false 2", reset, row.count)
	}
	row, reset = row.reported(clockAt(50), 120_000, reportInterval{elapsed: 10 * time.Second, advance: 80 * time.Second})
	if reset || row.count != 2 {
		t.Fatalf("seek reset incident: reset=%v count=%d, want false 2", reset, row.count)
	}

	// 40 s of continuous real-time playback clears count and budget.
	row, resets := playedAtSpeed(row, 1, 60, 70, 80, 90, 100)
	if len(resets) != 1 || resets[0] != 100 || row.count != 0 || row.used != 0 {
		t.Fatalf("healthy reset: resets=%v count=%d used=%v, want [100] 0 0", resets, row.count, row.used)
	}
}

func TestEscalationAllowedEnforcesLocksBottleneckAndAntiOscillation(t *testing.T) {
	baseSpec := spec.Spec{VideoCodec: "h264", Width: 1280, Height: 720, Recode: "h264", VideoBitrate: 3_000_000, AudioBitrate: 192_000}
	hdrSpec := spec.Spec{VideoCodec: "hevc", Width: 1920, Height: 1080, Recode: "hevc", HDR: spec.PQ, VideoBitrate: 4_000_000, AudioBitrate: 192_000}
	prepSpec := baseSpec
	prepSpec.Prepared = true
	copySpec := spec.Spec{Copy: true, AudioCopy: "aac", AudioBitrate: 192_000}

	cand := func(versionID string, s spec.Spec, reencoded, prepared bool, peakBps int64) candidate {
		return candidate{
			version: collection.Version{ID: versionID},
			copy:    collection.Copy{ID: "c-" + versionID, Peak: media.Peak{Bps: peakBps, Exact: true}},
			conversion: &conversion{
				made:      s,
				reencoded: reencoded,
				prepared:  prepared,
			},
		}
	}

	reencCurrent := PlanStream{Hash: "current-reenc", Reencoded: true}
	copyCurrent := PlanStream{Hash: "current-copy", Reencoded: false}
	lockedRend := "re-encoded-1920x1080"

	tests := []struct {
		name       string
		cand       candidate
		current    PlanStream
		bottleneck bottleneckKind
		esc        EscalationContext
		blocked    map[string]bool
		want       bool
	}{
		{
			name:       "explicit renditionId blocks downgrade",
			cand:       cand("v1", baseSpec, true, false, 0),
			current:    reencCurrent,
			bottleneck: bottleneckStarvation,
			esc:        EscalationContext{RenditionID: &lockedRend},
			want:       false,
		},
		{
			name:       "explicit version blocks other version",
			cand:       cand("v2", baseSpec, true, false, 0),
			current:    reencCurrent,
			bottleneck: bottleneckStarvation,
			esc:        EscalationContext{VersionID: "v1"},
			want:       false,
		},
		{
			name:       "explicit version allows same version",
			cand:       cand("v1", baseSpec, true, false, 0),
			current:    reencCurrent,
			bottleneck: bottleneckStarvation,
			esc:        EscalationContext{VersionID: "v1"},
			want:       true,
		},
		{
			name:       "blocked config prevents oscillation",
			cand:       cand("v1", baseSpec, true, false, 0),
			current:    reencCurrent,
			bottleneck: bottleneckStarvation,
			blocked:    map[string]bool{"hls:" + baseSpec.Hash(): true},
			want:       false,
		},
		{
			name:       "storage bottleneck never turns copy into live re-encode",
			cand:       cand("v1", baseSpec, true, false, 0),
			current:    copyCurrent,
			bottleneck: bottleneckStore,
			want:       false,
		},
		{
			name:       "storage bottleneck never turns copy into prepared re-encode",
			cand:       cand("v1", prepSpec, true, true, 0),
			current:    copyCurrent,
			bottleneck: bottleneckStore,
			want:       false,
		},
		{
			name:       "storage bottleneck blocks new live re-encode from re-encode",
			cand:       cand("v1", baseSpec, true, false, 0),
			current:    reencCurrent,
			bottleneck: bottleneckStore,
			want:       false,
		},
		{
			name:       "storage bottleneck allows ready prepared rendition from re-encode",
			cand:       cand("v1", prepSpec, true, true, 0),
			current:    reencCurrent,
			bottleneck: bottleneckStore,
			want:       true,
		},
		{
			name:       "maxBitrate blocks re-encode over cap ceiling",
			cand:       cand("v1", hdrSpec, true, false, 0),
			current:    reencCurrent,
			bottleneck: bottleneckStarvation,
			esc:        EscalationContext{MaxBitrate: 5_000_000}, // needs 4.192M * 1.25 = 5.24M
			want:       false,
		},
		{
			name:       "maxBitrate allows re-encode under cap ceiling",
			cand:       cand("v1", baseSpec, true, false, 0),
			current:    reencCurrent,
			bottleneck: bottleneckStarvation,
			esc:        EscalationContext{MaxBitrate: 5_000_000}, // 3.192M * 1.25 = 3.99M
			want:       true,
		},
		{
			name:       "maxBitrate blocks copy with unmeasured or over-cap peak",
			cand:       cand("v1", copySpec, false, false, 0),
			current:    reencCurrent,
			bottleneck: bottleneckStarvation,
			esc:        EscalationContext{MaxBitrate: 5_000_000},
			want:       false,
		},
		{
			name:       "direct file candidate excluded on in-place HLS link",
			cand:       candidate{version: collection.Version{ID: "v1"}},
			current:    reencCurrent,
			bottleneck: bottleneckStarvation,
			want:       false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := escalationAllowed(tc.cand, tc.current, "v1", tc.bottleneck, tc.esc, tc.blocked)
			if got != tc.want {
				t.Errorf("escalationAllowed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRankEscalationCandidatesPrefersKeptThenHDRThenPreparedThenSize(t *testing.T) {
	device := Device{
		Delivery: []string{"hls"},
		Video: []VideoCapability{
			{Codec: "hevc", Profiles: []string{"main-10"}, MaxWidth: 3840, MaxHeight: 2160, Ranges: []string{"hdr10"}},
			{Codec: "h264", Profiles: []string{"high"}, MaxWidth: 1920, MaxHeight: 1080, Ranges: []string{"sdr"}},
		},
		Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	film := &media.Picture{Codec: "hevc", Width: 3840, Height: 2160, Transfer: "smpte2084"}
	makeCand := func(id string, reencoded, prepared bool, codec, shown string, w, h int) candidate {
		return candidate{
			version: collection.Version{ID: id},
			copy:    collection.Copy{ID: id, Reading: media.Reading{Picture: film}},
			shown:   shown,
			conversion: &conversion{
				reencoded: reencoded,
				prepared:  prepared,
				picture:   PictureSent{Codec: codec, Width: w, Height: h, HDR: "hdr10", Shown: shown},
			},
		}
	}

	cands := []candidate{
		makeCand("sdr-live-1080", true, false, "h264", "sdr", 1920, 1080),
		makeCand("sdr-prep-1080", true, true, "h264", "sdr", 1920, 1080),
		makeCand("hdr-live-1440", true, false, "hevc", "hdr10", 2560, 1440),
		makeCand("hdr-prep-1080", true, true, "hevc", "hdr10", 1920, 1080),
		makeCand("hdr-live-1080", true, false, "hevc", "hdr10", 1920, 1080),
		makeCand("hdr-copy-4k", false, false, "hevc", "hdr10", 3840, 2160),
	}
	order := rankEscalationCandidates(device, cands)
	var got []string
	for _, idx := range order {
		got = append(got, cands[idx].version.ID)
	}
	want := []string{"hdr-copy-4k", "hdr-prep-1080", "hdr-live-1440", "hdr-live-1080", "sdr-prep-1080", "sdr-live-1080"}
	if !slices.Equal(got, want) {
		t.Fatalf("rankEscalationCandidates = %v, want %v", got, want)
	}
}

func TestNextStreamNameAndNo720pOverloadRung(t *testing.T) {
	plan := Plan{Streams: map[string]PlanStream{"p": {}, "p1": {}}}
	if got := nextStreamName(plan); got != "p2" {
		t.Fatalf("nextStreamName = %q, want p2", got)
	}
	for _, box := range hdrStepBoxes {
		if box.Height == 720 {
			t.Fatalf("hdrStepBoxes contains unmeasured 720p overload rung: %+v", hdrStepBoxes)
		}
	}
	if _, ok := causeCodes[renditionLockedUnsustainable.code]; !ok {
		t.Fatalf("renditionLockedUnsustainable code %q missing from causeCodes", renditionLockedUnsustainable.code)
	}
	if got := configKeyFor("v1", "file", nil); got != "file:v1" {
		t.Fatalf("configKeyFor(file) = %q, want file:v1", got)
	}
	if got := configKeyFor("v1", "hls", &PlanStream{Hash: "abc"}); got != "hls:abc" {
		t.Fatalf("configKeyFor(hls) = %q, want hls:abc", got)
	}
}

func TestEscalatedRecoveryEventCountedAndLogged(t *testing.T) {
	const playbackID = "10000000-0000-4000-8000-000000000099"
	service := &Service{}
	before := counterValue(t, recoveries.WithLabelValues("escalated", noWorkerTook.code))
	lines := logged(t, func() {
		service.recordRecovery(recoveryEscalated, playbackID, noWorkerTook, 7*time.Second)
	})
	if got := counterValue(t, recoveries.WithLabelValues("escalated", noWorkerTook.code)) - before; got != 1 {
		t.Fatalf("escalated counter delta = %v, want 1", got)
	}
	if len(lines) != 1 || lines[0]["event"] != "escalated" || lines[0]["playback"] != playbackID {
		t.Fatalf("unexpected escalated log line: %v", lines)
	}
}
