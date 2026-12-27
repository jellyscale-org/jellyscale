//go:build integration

package playback

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// When video is already made ahead of the viewer but the active audio stream
// stalls behind the viewer's playback position, dual-frontier fall-behind
// detection must report the trailing audio frontier.
func TestSeparateAudioFallBehindJudgesTrailingAudioFrontier(t *testing.T) {
	pool := ownPlaybackPool(t)
	ctx := context.Background()
	vSpec := spec.Spec{Item: "itemfb", Source: "srcfb", ETag: "etagfb", AudioIndex: -1, VideoCodec: "h264", Level: 41, Width: 1280, Height: 720, VideoBitrate: 4_000_000}
	aSpec := spec.Spec{Item: "itemfb", Source: "srcfb", ETag: "etagfb", AudioIndex: 1, AudioEncode: "aac", AudioEncodeChannels: 2, AudioBitrate: 128_000, AudioOnly: true}
	vHash, aHash := vSpec.Hash(), aSpec.Hash()
	rawV, _ := json.Marshal(vSpec)
	rawA, _ := json.Marshal(aSpec)

	// Video has segments 0..10 ready; audio has only segment 0 ready.
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state, kind)
		VALUES ($1, $2, 'ps-fb', 0, 10, $3, 'done', 'muxed'),
		       ($4, $5, 'ps-fb', 0, 1, $3, 'running', 'audio')`,
		vHash, rawV, spec.OutputVersion, aHash, rawA); err != nil {
		t.Fatal(err)
	}

	plan := Plan{
		Revision:      separateAudioPlanRevision,
		Delivery:      "hls",
		SeparateAudio: true,
		AudioGroups: []PlanAudioGroup{{
			GroupID: "audio-aac",
			Members: []PlanAudioMember{{Stream: "a0", TrackID: "t.0", HLSRenditionID: "t.0", Codec: "aac", Channels: 2, Default: true}},
		}},
		Streams: map[string]PlanStream{
			"v":  {Spec: vSpec, Hash: vHash, OutputVersion: spec.OutputVersion, LengthMs: 40_000, Reencoded: true},
			"a0": {Spec: aSpec, Hash: aHash, OutputVersion: spec.OutputVersion, LengthMs: 40_000},
		},
	}
	rawPlan, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Pool: pool, Making: &transcode.Jobs{Pool: pool}}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	sample, _ := svc.fallBehindForAudio(ctx, tx, rawPlan, "t.0", "t.0", 2_000, 0, false, time.Now(), nil)
	if !sample.valid {
		t.Fatal("expected valid made sample from dual-frontier check")
	}
	if sample.hash != aHash || sample.madeMs != 4_000 {
		t.Fatalf("expected trailing audio frontier (%s, 4000ms), got (%s, %dms)", aHash, sample.hash, sample.madeMs)
	}
}
