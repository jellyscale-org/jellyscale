//go:build integration

package transcode

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
)

func TestNextEpisodePriorityOrderingYieldingAndPromotion(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, map[string]string{"nas": "nas"})

	backfillKey := "subtitles/" + uuid.NewString() + "/bf/text"
	proKey := "subtitles/" + uuid.NewString() + "/pro/text"
	nextKey := "subtitles/" + uuid.NewString() + "/next/text"

	for _, j := range []subtitleJob{
		{Key: backfillKey, Kind: "track", Item: "i-bf", Source: "s-bf", Index: 2, Priority: SubtitlePriorityBackfill, Location: "local"},
		{Key: proKey, Kind: "track", Item: "i-pro", Source: "s-pro", Index: 2, Priority: SubtitlePriorityProactive, Location: "local"},
		{Key: nextKey, Kind: "track", Item: "i-next", Source: "s-next", Index: 2, Priority: SubtitlePriorityNextEpisode, Location: "local"},
	} {
		if err := enqueueJob(ctx, r.pool, j, failureMemory); err != nil {
			t.Fatal(err)
		}
	}

	// Viewer queue must never claim next-episode priority 5 work.
	if _, ok, err := w.claimSubtitle(ctx, "viewer", ""); err != nil || ok {
		t.Fatalf("claimSubtitle(viewer) claimed speculative job: ok=%v err=%v", ok, err)
	}

	// Active live transcode blocks claiming priority 5.
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, prepare, state, worker, lease_expires_at, output_version)
		VALUES ('live-spec', '{}'::jsonb, 'viewer', 0, 0, false, 'running', $1, now() + interval '1 minute', 1)`, w.ID)
	if _, ok, err := w.claimProactiveSubtitle(ctx, ""); err != nil || ok {
		t.Fatalf("claimProactiveSubtitle succeeded during live transcode: ok=%v err=%v", ok, err)
	}
	r.exec(t, `DELETE FROM transcode_jobs WHERE spec_hash = 'live-spec'`)

	// Once idle, priority 5 beats priority 10 and priority 20.
	first, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || first.Key != nextKey {
		t.Fatalf("first speculative claim = (%+v, %v, %v), want %s", first, ok, err, nextKey)
	}
	second, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || second.Key != proKey {
		t.Fatalf("second speculative claim = (%+v, %v, %v), want %s", second, ok, err, proKey)
	}
	third, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || third.Key != backfillKey {
		t.Fatalf("third speculative claim = (%+v, %v, %v), want %s", third, ok, err, backfillKey)
	}

	// Running NAS priority 5 job yields immediately during active unpaused playback.
	nasNextKey := "subtitles/" + uuid.NewString() + "/nas-next/text"
	nasJob := subtitleJob{Key: nasNextKey, Kind: "track", Item: "i-nas", Source: "s-nas", Index: 2, Priority: SubtitlePriorityNextEpisode, Location: "nas"}
	if err := enqueueJob(ctx, r.pool, nasJob, failureMemory); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'running', worker = $2, lease_expires_at = now() + interval '1 minute' WHERE key = $1`, nasNextKey, w.ID)
	r.exec(t, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, reported_at, paused)
		VALUES ($1::uuid, decode('0011223344556677', 'hex'), $2::uuid, $3::uuid, $4::uuid, $5::uuid, '{}'::jsonb, 0, now(), false)`,
		uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString())
	if !w.shouldYieldProactiveCluster(ctx, nasJob) {
		t.Fatal("shouldYieldProactiveCluster returned false for running NAS next-episode job during playback")
	}

	// Viewer request promotes priority 5 to priority 0 without duplicating.
	res, err := enqueueJobResult(ctx, r.pool, subtitleJob{Key: nasNextKey, Kind: "track", Item: "i-nas", Source: "s-nas", Index: 2, Priority: SubtitlePriorityViewer, Location: "nas"}, failureMemory)
	if err != nil || res != enqueuePromoted {
		t.Fatalf("promoting running next-episode job: res=%v err=%v, want enqueuePromoted", res, err)
	}
	var count int
	var prio int16
	if err := r.pool.QueryRow(ctx, `SELECT count(*), min(priority) FROM subtitle_jobs WHERE key = $1`, nasNextKey).Scan(&count, &prio); err != nil {
		t.Fatal(err)
	}
	if count != 1 || prio != SubtitlePriorityViewer {
		t.Fatalf("promoted job count=%d priority=%d, want 1 and 0", count, prio)
	}
}

func TestEnsurePreparedAudioForLanguageBudgetAndEviction(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	versionID := uuid.NewString()
	found := collection.Copy{
		ID:        uuid.NewString(),
		VersionID: versionID,
		Location:  "local",
		Key:       "ep.mkv",
		Token:     "etag-uhd",
		Size:      1024,
		Container: "mkv",
		Reading: media.Reading{
			Picture: &media.Picture{Codec: "hevc", Width: 3840, Height: 2160, Transfer: "smpte2084", FrameRate: 24},
			Tracks: []media.Track{
				{Index: 0, Kind: "video", Codec: "hevc", Width: 3840, Height: 2160},
				{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
				{Index: 2, Kind: "audio", Codec: "eac3", Channels: 6, Language: "jpn"},
			},
		},
	}
	const lengthTicks = int64(60 * 10_000_000)

	// Default audio track is already bulk-prepared; must not insert separately.
	inserted, err := EnsurePreparedAudioForLanguage(ctx, r.pool, 100<<20, versionID, found, lengthTicks, true, 1)
	if err != nil || inserted {
		t.Fatalf("default audio inserted=%v err=%v, want false/nil", inserted, err)
	}

	// Non-default preferred audio track inserts once when budget fits.
	inserted, err = EnsurePreparedAudioForLanguage(ctx, r.pool, 100<<20, versionID, found, lengthTicks, true, 2)
	if err != nil || !inserted {
		t.Fatalf("preferred audio inserted=%v err=%v, want true/nil", inserted, err)
	}
	inserted, err = EnsurePreparedAudioForLanguage(ctx, r.pool, 100<<20, versionID, found, lengthTicks, true, 2)
	if err != nil || inserted {
		t.Fatalf("duplicate preferred audio inserted=%v err=%v, want false/nil", inserted, err)
	}

	// Budget exhausted -> refuses to insert.
	r.exec(t, `DELETE FROM prepared_renditions`)
	r.exec(t, `INSERT INTO sweeps (name, store_bytes) VALUES ('segments', 100)
		ON CONFLICT (name) DO UPDATE SET store_bytes = EXCLUDED.store_bytes`)
	inserted, err = EnsurePreparedAudioForLanguage(ctx, r.pool, 100, versionID, found, lengthTicks, true, 2)
	if err != nil || inserted {
		t.Fatalf("over-budget preferred audio inserted=%v err=%v, want false/nil", inserted, err)
	}

	// Evicted tombstone must never be cleared speculatively.
	made, ok := PreparedAudioSpecForTrack(versionID, found, lengthTicks, true, 2)
	if !ok {
		t.Fatal("PreparedAudioSpecForTrack returned !ok")
	}
	r.exec(t, `UPDATE sweeps SET store_bytes = 0 WHERE name = 'segments'`)
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, evicted_at)
		VALUES ($1, $2, 0, 15, now())`, made.Hash(), made.Source)
	inserted, err = EnsurePreparedAudioForLanguage(ctx, r.pool, 100<<20, versionID, found, lengthTicks, true, 2)
	if err != nil || inserted {
		t.Fatalf("evicted preferred audio inserted=%v err=%v, want false/nil", inserted, err)
	}
	var evicted bool
	if err := r.pool.QueryRow(ctx, `SELECT evicted_at IS NOT NULL FROM prepared_renditions WHERE spec_hash = $1`, made.Hash()).Scan(&evicted); err != nil {
		t.Fatal(err)
	}
	if !evicted {
		t.Fatal("EnsurePreparedAudioForLanguage cleared evicted_at tombstone speculatively")
	}
}
