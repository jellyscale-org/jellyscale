//go:build integration

package playback

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// A refused ask on a retired stream answers StreamMoved without charging the
// new active stream's recovery budget or logging a new incident.
func TestWaitOutOnRetiredStreamReturnsStreamMovedAndChargesNothing(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	_, playbackID := livePlayback(t, pool)
	movedPlan, err := json.Marshal(Plan{
		Delivery:     "hls",
		ActiveStream: "p1",
		Streams: map[string]PlanStream{
			"p":  {Hash: "old-hash"},
			"p1": {Hash: "new-hash"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET plan = $2::jsonb WHERE id = $1::uuid`, playbackID, movedPlan); err != nil {
		t.Fatal(err)
	}
	expired := make(chan struct{})
	close(expired)
	startedBefore := counterValue(t, recoveries.WithLabelValues("other", "started", storeKeptFailing.code))

	var got error
	lines := logged(t, func() {
		got = (&Service{Pool: pool}).waitOut(ctx, Link{PlaybackID: playbackID}, pictureStream, segmentAsk{begin: time.Now(), expired: expired}, storeKeptFailing, bottleneckStore, false,
			func() { t.Error("retired stream waitOut ended the playback") })
	})
	if !errors.Is(got, StreamMoved) {
		t.Fatalf("waitOut on retired stream = %v, want %v", got, StreamMoved)
	}
	if len(lines) != 0 {
		t.Fatalf("retired stream waitOut logged %v, want nothing", lines)
	}
	if added := counterValue(t, recoveries.WithLabelValues("other", "started", storeKeptFailing.code)) - startedBefore; added != 0 {
		t.Fatalf("retired stream waitOut counted %v started incidents, want 0", added)
	}
	var charged bool
	if err := pool.QueryRow(ctx, `SELECT incident_used_ms IS NOT NULL OR incident_at IS NOT NULL OR incident_count <> 0 OR store_failing_since IS NOT NULL
		FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&charged); err != nil {
		t.Fatal(err)
	}
	if charged {
		t.Fatal("retired stream waitOut charged the active stream")
	}
}

// A move that loses the race (already moved or ended) rolls back its job
// reservation cleanly, distinguishes ended from already-moved, and does not
// double-count the escalated recovery metric.
func TestCommitEscalationRollsBackOnRaceOrEndAndDistinguishesEnded(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	newSpec := spec.Spec{Source: "src-race", Width: 1280, Height: 720, SourceHeight: 720, Recode: "h264", VideoBitrate: 3_000_000, AudioBitrate: 192_000}
	workerID := "worker-race-" + uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, slots, cores, locked, output_version, memory_budget, scratch_budget, seen_at)
		VALUES ($1, 'worker', 's3://bucket', 8, 64, false, $2, 1099511627776, 1099511627776, now())`, workerID, spec.OutputVersion); err != nil {
		t.Fatal(err)
	}
	jobs := &transcode.Jobs{Pool: pool, SegmentsURI: "s3://bucket"}
	service := &Service{Pool: pool, Making: jobs}

	cases := []struct {
		name        string
		setupSQL    string
		wantErr     error
		wantApplied bool
	}{
		{
			name:        "already moved rolls back reservation",
			setupSQL:    `UPDATE playbacks SET plan = jsonb_set(plan, '{activeStream}', '"p1"'::jsonb), delivery_revision = 1 WHERE id = $1::uuid`,
			wantErr:     errMoveRaceLost,
			wantApplied: false,
		},
		{
			name:        "ended playback rolls back reservation",
			setupSQL:    `UPDATE playbacks SET ended_at = now(), ended_because = 'ended' WHERE id = $1::uuid`,
			wantErr:     errMoveEnded,
			wantApplied: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			deviceID, playbackID := livePlayback(t, pool)
			oldPlan, err := json.Marshal(recordedPlan{
				Plan: Plan{
					Delivery:     "hls",
					ActiveStream: "p",
					Streams: map[string]PlanStream{
						"p": {Hash: "old-spec-hash", Reencoded: true, StreamStartMs: 0, LengthMs: 60_000},
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE playbacks SET plan = $2::jsonb WHERE id = $1::uuid`, playbackID, oldPlan); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, tc.setupSQL, playbackID); err != nil {
				t.Fatal(err)
			}

			conv := &conversion{
				made:          newSpec,
				reencoded:     true,
				streamStartMs: 0,
				lengthMs:      60_000,
				layout:        spec.EncodedLayout(60_000 * ticksPerMs),
			}
			chosen := candidate{
				version:    collection.Version{ID: uuid.NewString()},
				copy:       collection.Copy{ID: uuid.NewString(), StartMs: 0},
				conversion: conv,
			}
			who := Who{DeviceID: deviceID, ProfileID: uuid.NewString()}
			_, refusal, _, _, _, reserveErr := service.reserve(ctx, who, uuid.NewString(), conv, 0, playbackID, false, func(tx pgx.Tx, final *conversion) error {
				return service.commitEscalationTx(ctx, tx, Link{PlaybackID: playbackID}, "p", "old-spec-hash", "", "hls:old-spec-hash", nil, 60_000, streamLanguages{}, Request{}, chosen, final, 0, bottleneckWorkerLost, noWorkerTook)
			}, noJoinWait(), false)
			if refusal != "" {
				t.Fatalf("reserve refused with %q instead of invoking commit callback", refusal)
			}
			if !errors.Is(reserveErr, tc.wantErr) {
				t.Fatalf("reserve returned %v, want %v", reserveErr, tc.wantErr)
			}
			var leaked int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1`, newSpec.Hash()).Scan(&leaked); err != nil {
				t.Fatal(err)
			}
			if leaked != 0 {
				t.Fatalf("leaked %d reserved transcode jobs after rollback, want 0", leaked)
			}
		})
	}
}

// When a copy stream has fallen back to its Fallback spec, committing a stream
// move blocks and stops Fallback.Hash as well as the copy hash.
func TestCommitEscalationOnFallenBackCopyBlocksAndStopsFallbackHash(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	_, playbackID := livePlayback(t, pool)
	copyHash := "copy-hash-" + uuid.NewString()
	fallbackSpec := spec.Spec{Source: "src-fb", VideoCodec: "h264", Width: 1280, Height: 720, Recode: "h264", VideoBitrate: 3_000_000, AudioBitrate: 192_000}
	fallbackHash := fallbackSpec.Hash()
	nextSpec := spec.Spec{Source: "src-next", Width: 960, Height: 540, SourceHeight: 720, Recode: "h264", VideoBitrate: 1_500_000, AudioBitrate: 192_000}

	oldPlan, err := json.Marshal(recordedPlan{
		Plan: Plan{
			Delivery:     "hls",
			ActiveStream: "p",
			Streams: map[string]PlanStream{
				"p": {
					Hash:          copyHash,
					StreamStartMs: 0,
					LengthMs:      60_000,
					Fallback:      &PlanFallback{Hash: fallbackHash, Spec: fallbackSpec},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET plan = $2::jsonb WHERE id = $1::uuid`, playbackID, oldPlan); err != nil {
		t.Fatal(err)
	}
	// Seed a running fallback job with this playback watching it.
	var fallbackJobID int64
	if err := pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state)
		VALUES ($1, $2::jsonb, $3, 0, 1, $4, 'running') RETURNING id`, fallbackHash, mustJSON(t, fallbackSpec), playbackID, spec.OutputVersion).Scan(&fallbackJobID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, job_id)
		VALUES ($1, $2, gen_random_uuid(), $1, $3)`, playbackID, fallbackHash, fallbackJobID); err != nil {
		t.Fatal(err)
	}

	jobs := &transcode.Jobs{Pool: pool, SegmentsURI: "s3://bucket"}
	service := &Service{Pool: pool, Making: jobs}
	final := &conversion{
		made:          nextSpec,
		reencoded:     true,
		streamStartMs: 0,
		lengthMs:      60_000,
		layout:        spec.EncodedLayout(60_000 * ticksPerMs),
	}
	chosen := candidate{
		version:    collection.Version{ID: uuid.NewString()},
		copy:       collection.Copy{ID: uuid.NewString(), StartMs: 0, Reading: media.Reading{Picture: &media.Picture{Codec: "h264", Width: 1280, Height: 720}}},
		conversion: final,
	}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return service.commitEscalationTx(ctx, tx, Link{PlaybackID: playbackID}, "p", copyHash, "", "hls:"+copyHash, nil, 60_000, streamLanguages{}, Request{}, chosen, final, 0, bottleneckWorkerLost, noWorkerTook)
	}); err != nil {
		t.Fatalf("commitEscalationTx: %v", err)
	}

	var failed []string
	if err := pool.QueryRow(ctx, `SELECT failed_configs FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&failed); err != nil {
		t.Fatal(err)
	}
	hasCopy, hasFallback := false, false
	for _, k := range failed {
		if k == "hls:"+copyHash {
			hasCopy = true
		}
		if k == "hls:"+fallbackHash {
			hasFallback = true
		}
	}
	if !hasCopy || !hasFallback {
		t.Fatalf("failed_configs = %v, want both hls:%s and hls:%s", failed, copyHash, fallbackHash)
	}
	var state string
	if err := pool.QueryRow(ctx, `SELECT state FROM transcode_jobs WHERE spec_hash = $1`, fallbackHash).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "cancelled" {
		t.Fatalf("fallback job state = %q, want cancelled", state)
	}

	// Legacy HLS escalation must not bump Plan.Revision to textSubtitleLinksPlanRevision
	// and must keep per-track text/bitmap endpoints returning NotOffered.
	var movedRaw []byte
	if err := pool.QueryRow(ctx, `SELECT plan FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&movedRaw); err != nil {
		t.Fatal(err)
	}
	var movedPlan Plan
	if err := json.Unmarshal(movedRaw, &movedPlan); err != nil {
		t.Fatal(err)
	}
	if movedPlan.Revision != escalationPlanRevision {
		t.Fatalf("legacy moved plan revision = %d, want %d (< %d)", movedPlan.Revision, escalationPlanRevision, textSubtitleLinksPlanRevision)
	}
	movedLink := Link{TitleID: uuid.NewString(), Plan: movedPlan}
	if _, err := service.textSubtitleTarget(movedLink, "00000000-0000-0000-0000-000000000000.1"); !errors.Is(err, NotOffered) {
		t.Fatalf("legacy moved plan textSubtitleTarget err = %v, want NotOffered", err)
	}
	if _, err := service.bitmapStream(movedLink, "00000000-0000-0000-0000-000000000000.1"); !errors.Is(err, NotOffered) {
		t.Fatalf("legacy moved plan bitmapStream err = %v, want NotOffered", err)
	}
}

// reencodeFailuresFor attributes a failure to the active stream's codec and HDR
// range, never the retired stream's.
func TestReencodeFailuresForReadsActiveStreamSpec(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	deviceID, playbackID := livePlayback(t, pool)
	versionID := uuid.NewString()
	retiredSpec := spec.Spec{VideoCodec: "hevc", HDR: spec.PQ, Recode: "hevc", Width: 1920, Height: 1080}
	activeSpec := spec.Spec{VideoCodec: "h264", HDR: "", Recode: "h264", Width: 1280, Height: 720}
	movedPlan, err := json.Marshal(Plan{
		Delivery:     "hls",
		Reencoded:    true,
		ActiveStream: "p1",
		StartMs:      0,
		Streams: map[string]PlanStream{
			"p":  {Spec: retiredSpec, Hash: retiredSpec.Hash(), Reencoded: true},
			"p1": {Spec: activeSpec, Hash: activeSpec.Hash(), Reencoded: true},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET version_id = $2::uuid, plan = $3::jsonb, reported_position_ms = 2000 WHERE id = $1::uuid`,
		playbackID, versionID, movedPlan); err != nil {
		t.Fatal(err)
	}
	device := Device{CannotPlay: []CannotPlay{{VersionID: versionID, Picture: "re-encoded"}}}
	service := &Service{Pool: pool}
	failures, err := service.reencodeFailuresFor(ctx, deviceID, device, versionID)
	if err != nil {
		t.Fatalf("reencodeFailuresFor: %v", err)
	}
	if !failures.withholds("h264", "sdr", true) {
		t.Errorf("failures does not withhold h264 sdr (active stream p1 is H.264 SDR): %+v", failures)
	}
	if failures.withholds("hevc", "hdr10", true) {
		t.Errorf("failures unexpectedly withholds hevc hdr10 (retired stream p must not be blamed): %+v", failures)
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A limited profile whose stream move targets an unapproved version is refused
// errMoveAccessChanged inside commitEscalationTx.
func TestCommitEscalationRefusesUnapprovedVersionForLimitedProfile(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	_, playbackID := livePlayback(t, pool)
	if _, err := pool.Exec(ctx, `UPDATE profiles SET limited = true
		WHERE id = (SELECT profile_id FROM playbacks WHERE id = $1::uuid)`, playbackID); err != nil {
		t.Fatal(err)
	}
	planRaw := mustJSON(t, recordedPlan{
		Plan: Plan{
			Delivery:     "hls",
			ActiveStream: "p",
			Streams: map[string]PlanStream{
				"p": {Hash: "old-spec-hash", Reencoded: true, StreamStartMs: 0, LengthMs: 60_000},
			},
		},
	})
	if _, err := pool.Exec(ctx, `UPDATE playbacks SET plan = $2::jsonb WHERE id = $1::uuid`, playbackID, planRaw); err != nil {
		t.Fatal(err)
	}
	service := &Service{Pool: pool}
	titleID := uuid.NewString()
	chosen := candidate{
		version:    collection.Version{ID: uuid.NewString()},
		copy:       collection.Copy{ID: uuid.NewString(), StartMs: 0},
		conversion: &conversion{made: spec.Spec{Source: "src-unapproved", Width: 1280, Height: 720, Recode: "h264"}},
	}
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return service.commitEscalationTx(ctx, tx, Link{PlaybackID: playbackID}, "p", "old-spec-hash", "", "hls:old-spec-hash", nil, 60_000, streamLanguages{}, Request{TitleID: titleID}, chosen, chosen.conversion, 0, bottleneckWorkerLost, noWorkerTook)
	})
	if !errors.Is(err, errMoveAccessChanged) {
		t.Fatalf("commitEscalationTx(unapproved version) = %v, want errMoveAccessChanged", err)
	}
}
