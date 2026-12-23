package playback

import (
	"testing"

	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

func testSpec(audioIndex int, copy, prepared bool, sourceHeight, width, height int, videoCodec, toneMap, hdr string) spec.Spec {
	return spec.Spec{
		Item:         "film1",
		Source:       "src1",
		ETag:         "v1",
		AudioIndex:   audioIndex,
		AudioBitrate: 192_000,
		VideoBitrate: int64(width) * int64(height) * spec.BitsPerPixel(videoCodec),
		Width:        width,
		Height:       height,
		SourceCodec:  "hevc",
		SourceHeight: sourceHeight,
		Copy:         copy,
		Prepared:     prepared,
		VideoCodec:   videoCodec,
		ToneMap:      toneMap,
		HDR:          hdr,
		GPUDecode:    spec.DecodeHEVC10,
	}
}

func TestReplacementForMatchesCompatibleTrackSwitchOnly(t *testing.T) {
	basis := &transcode.AdmittedBasis{
		Workers: []transcode.AdmittedWorker{{ID: "w1", StartCores: 2.6, Capacity: 2.6}},
		Decode:  spec.DecodeHEVC10,
		Start:   0,
	}
	hdr4kTrack1 := testSpec(1, false, false, 2160, 1920, 1080, "", spec.PQ, "")
	hdr4kTrack2 := testSpec(2, false, false, 2160, 1920, 1080, "", spec.PQ, "")
	prepared4k := testSpec(2, false, true, 2160, 1920, 1080, "", spec.PQ, "")
	hdrHEVC4k := testSpec(2, false, false, 2160, 3840, 2160, "hevc", "", spec.PQ)
	sdr4k := testSpec(1, false, false, 2160, 1920, 1080, "", "", "")
	copySpec := testSpec(1, true, false, 2160, 3840, 2160, "", "", "")

	liveReencode := []replacedPlayback{{
		id: "pb-1",
		plan: Plan{
			Delivery: "hls",
			Streams: map[string]PlanStream{
				pictureStream: {Spec: hdr4kTrack1, Hash: hdr4kTrack1.Hash(), OutputVersion: spec.OutputVersion, Admitted: basis},
			},
		},
	}}

	t.Run("same picture with different audio track inherits admitted basis", func(t *testing.T) {
		got := replacementFor(liveReencode, hdr4kTrack2)
		if got == nil || got.PlaySessionID != "pb-1" || got.SpecHash != hdr4kTrack1.Hash() || got.Admitted != basis {
			t.Fatalf("replacementFor = %+v, want pb-1 with admitted basis", got)
		}
	})

	t.Run("heavier on-demand prepared spec does not inherit live basis", func(t *testing.T) {
		got := replacementFor(liveReencode, prepared4k)
		if got == nil || got.PlaySessionID != "pb-1" || got.Admitted != nil {
			t.Fatalf("replacementFor(prepared above live) = %+v, want roomOnly with nil Admitted", got)
		}
	})

	t.Run("heavier 4K HDR rendition does not inherit 1080p SDR basis", func(t *testing.T) {
		got := replacementFor(liveReencode, hdrHEVC4k)
		if got == nil || got.PlaySessionID != "pb-1" || got.Admitted != nil {
			t.Fatalf("replacementFor(4K HDR above 1080p SDR) = %+v, want roomOnly with nil Admitted", got)
		}
	})

	t.Run("ready whole prepared rendition without Admitted does not waive live admission", func(t *testing.T) {
		livePrepared := []replacedPlayback{{
			id: "pb-prep",
			plan: Plan{
				Delivery: "hls",
				Streams: map[string]PlanStream{
					pictureStream: {Spec: prepared4k, Hash: prepared4k.Hash(), OutputVersion: spec.OutputVersion, Admitted: nil},
				},
			},
		}}
		got := replacementFor(livePrepared, hdr4kTrack2)
		if got == nil || got.Admitted != nil {
			t.Fatalf("replacementFor(whole prepared) = %+v, want nil Admitted", got)
		}
	})

	t.Run("on-demand prepared playback steps down to live counterpart", func(t *testing.T) {
		liveOnDemand := []replacedPlayback{{
			id: "pb-ondemand",
			plan: Plan{
				Delivery: "hls",
				Streams: map[string]PlanStream{
					pictureStream: {Spec: prepared4k, Hash: prepared4k.Hash(), OutputVersion: spec.OutputVersion, Admitted: basis},
				},
			},
		}}
		got := replacementFor(liveOnDemand, hdr4kTrack2)
		if got == nil || got.Admitted != basis {
			t.Fatalf("replacementFor(prepared -> live) = %+v, want admitted basis", got)
		}
	})

	t.Run("copy playback does not grant basis to re-encode", func(t *testing.T) {
		liveCopy := []replacedPlayback{{
			id: "pb-copy",
			plan: Plan{
				Delivery: "hls",
				Streams: map[string]PlanStream{
					pictureStream: {Spec: copySpec, Hash: copySpec.Hash(), OutputVersion: spec.OutputVersion, Admitted: basis},
				},
			},
		}}
		got := replacementFor(liveCopy, hdr4kTrack2)
		if got == nil || got.Admitted != nil {
			t.Fatalf("replacementFor(copy -> reencode) = %+v, want nil Admitted", got)
		}
	})

	t.Run("file playback grants no conversion replacement", func(t *testing.T) {
		liveFile := []replacedPlayback{{id: "pb-file", plan: Plan{Delivery: "file"}}}
		if got := replacementFor(liveFile, hdr4kTrack2); got != nil {
			t.Fatalf("replacementFor(file) = %+v, want nil", got)
		}
	})

	t.Run("cross-class SDR playback does not waive tone-map class", func(t *testing.T) {
		liveSDR := []replacedPlayback{{
			id: "pb-sdr",
			plan: Plan{
				Delivery: "hls",
				Streams: map[string]PlanStream{
					pictureStream: {Spec: sdr4k, Hash: sdr4k.Hash(), OutputVersion: spec.OutputVersion, Admitted: basis},
				},
			},
		}}
		if got := replacementFor(liveSDR, hdr4kTrack2); got == nil || got.Admitted != nil {
			t.Fatalf("replacementFor(sdr4k -> tonemap4k) = %+v, want nil Admitted", got)
		}
	})

	t.Run("different output version does not inherit admitted basis", func(t *testing.T) {
		oldVersion := []replacedPlayback{{
			id: "pb-old",
			plan: Plan{
				Delivery: "hls",
				Streams: map[string]PlanStream{
					pictureStream: {Spec: hdr4kTrack1, Hash: hdr4kTrack1.Hash(), OutputVersion: spec.OutputVersion - 1, Admitted: basis},
				},
			},
		}}
		if got := replacementFor(oldVersion, hdr4kTrack2); got == nil || got.Admitted != nil {
			t.Fatalf("replacementFor(old output version) = %+v, want nil Admitted", got)
		}
	})
}
