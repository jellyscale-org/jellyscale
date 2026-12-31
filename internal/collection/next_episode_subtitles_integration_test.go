//go:build integration

package collection

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/watch"
)

func seedEpisodeItem(t *testing.T, pool *pgxpool.Pool, showID, seasonID, name string, epNum int, epLast *int, hidden bool) string {
	t.Helper()
	ctx := context.Background()
	id := uuid.NewString()
	var hiddenAt any
	if hidden {
		hiddenAt = "2026-01-01T00:00:00Z"
	}
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, name_key, episode, episode_last, hidden_since)
		VALUES ($1::uuid, 'episode', $2::uuid, $3, lower($3), $4, $5, $6::timestamptz)`,
		id, seasonID, name, epNum, epLast, hiddenAt); err != nil {
		t.Fatalf("seed episode %s: %v", name, err)
	}
	_ = showID
	return id
}

func seedShowWithSeasons(t *testing.T, pool *pgxpool.Pool, name string) (showID, specialsID, s1ID, s2ID string) {
	t.Helper()
	ctx := context.Background()
	showID = uuid.NewString()
	specialsID = uuid.NewString()
	s1ID = uuid.NewString()
	s2ID = uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, name, name_key) VALUES ($1::uuid, 'show', $2, lower($2))`, showID, name); err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct {
		id  string
		num int
	}{{specialsID, 0}, {s1ID, 1}, {s2ID, 2}} {
		if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, name_key, season)
			VALUES ($1::uuid, 'season', $2::uuid, $3, lower($3), $4)`,
			s.id, showID, name, s.num); err != nil {
			t.Fatal(err)
		}
	}
	return showID, specialsID, s1ID, s2ID
}

func seedEpisodeCopy(t *testing.T, pool *pgxpool.Pool, epID, location, key, etag, container string, reading media.Reading, cues library.ImageCues) (sourceID, readingID string) {
	t.Helper()
	ctx := context.Background()
	sourceID = uuid.NewString()
	readingID = uuid.NewString()
	rawTracks, err := json.Marshal(reading)
	if err != nil {
		t.Fatal(err)
	}
	var rawCues any
	if cues != nil {
		b, err := json.Marshal(cues)
		if err != nil {
			t.Fatal(err)
		}
		rawCues = string(b)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO readings (id, kind, media_source_id, token, state, reader, container, length_ms, start_ms, tracks, image_cues, cue_state)
		VALUES ($1::uuid, 'video', $2::uuid, $3, 'read', $4, $5, 60000, 0, $6::jsonb, $7::jsonb, CASE WHEN $7 IS NULL THEN NULL ELSE 'read' END)`,
		readingID, sourceID, etag, readerVersion, container, string(rawTracks), rawCues); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, size, object_etag, checked_token, seen_token, reading_id, state)
		VALUES ($1::uuid, $2::uuid, $3, $4, 1024, $5, $5, $5, $6::uuid, 'present')`,
		sourceID, epID, location, key, etag, readingID); err != nil {
		t.Fatal(err)
	}
	return sourceID, readingID
}

func TestNextListedEpisodeOrderingAndBoundaries(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()

	showID, specialsID, s1ID, s2ID := seedShowWithSeasons(t, pool, "Harbor Signal")
	spec1 := seedEpisodeItem(t, pool, showID, specialsID, "Pilot Special", 1, nil, false)
	ep1 := seedEpisodeItem(t, pool, showID, s1ID, "Opening", 1, nil, false)
	two := 3
	ep23 := seedEpisodeItem(t, pool, showID, s1ID, "Double Feature", 2, &two, false)
	_ = seedEpisodeItem(t, pool, showID, s1ID, "Hidden Cut", 4, nil, true)
	ep10 := seedEpisodeItem(t, pool, showID, s1ID, "Finale", 10, nil, false)
	s2ep1 := seedEpisodeItem(t, pool, showID, s2ID, "Return", 1, nil, false)

	filmID := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, name, name_key) VALUES ($1::uuid, 'film', 'Lone Beacon', 'lone beacon')`, filmID); err != nil {
		t.Fatal(err)
	}

	checks := []struct {
		name string
		from string
		want string
	}{
		{name: "s01e01 to multi-episode s01e02-03", from: ep1, want: ep23},
		{name: "multi-episode skips hidden e04 to e10", from: ep23, want: ep10},
		{name: "cross-season s01e10 to s02e01", from: ep10, want: s2ep1},
		{name: "final episode has no next", from: s2ep1, want: ""},
		{name: "special never triggers next episode", from: spec1, want: ""},
		{name: "film never triggers next episode", from: filmID, want: ""},
		{name: "show never triggers next episode", from: showID, want: ""},
	}
	for _, tc := range checks {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NextListedEpisode(ctx, pool, tc.from)
			if err != nil {
				t.Fatalf("NextListedEpisode(%s): %v", tc.from, err)
			}
			if got != tc.want {
				t.Fatalf("NextListedEpisode(%s) = %q, want %q", tc.from, got, tc.want)
			}
		})
	}
}

func TestEnqueueEpisodeSubtitlesPreferencesDeduplicationAndLimits(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	localLoc := Location{
		Name:    "local",
		Kind:    "disk",
		Path:    "/local",
		ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
	}
	s3Loc := Location{Name: "remote", Kind: "s3"}
	offLoc := Location{
		Name:             "disabled",
		Kind:             "disk",
		Path:             "/disabled",
		PrepareSubtitles: SubtitlePrepOff,
		ProbeFS:          func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
	}
	_, _, s1ID, _ := seedShowWithSeasons(t, pool, "Northern Pier")

	// Episode with embedded English text and Japanese cue-less PGS.
	epMixed := seedEpisodeItem(t, pool, "", s1ID, "Mixed Tracks", 1, nil, false)
	mixedReading := media.Reading{
		Picture: &media.Picture{Codec: "h264", Width: 1920, Height: 1080},
		Tracks: []media.Track{
			{Index: 0, Kind: "video", Codec: "h264"},
			{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng"},
			{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
			{Index: 3, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Language: "jpn"},
		},
	}
	mixedSrc, _ := seedEpisodeCopy(t, pool, epMixed, "local", "ep1.mkv", "etag-ep1", "mkv", mixedReading, library.ImageCues{})

	// French preference matches neither embedded track -> queues nothing and does NOT stamp watermark.
	queued, _, err := EnqueueEpisodeSubtitles(ctx, pool, SubtitlePrepRequest{
		EpisodeID: epMixed, SubtitleLang: "fre", SubtitlesWanted: true, Priority: 5, Locations: []Location{localLoc},
	})
	if err != nil || queued {
		t.Fatalf("unmatched language queued=%v err=%v, want false/nil", queued, err)
	}
	var watermark *string
	if err := pool.QueryRow(ctx, `SELECT subtitles_prepared_etag FROM media_sources WHERE id = $1::uuid`, mixedSrc).Scan(&watermark); err != nil {
		t.Fatal(err)
	}
	if watermark != nil {
		t.Fatalf("unmatched viewer stamped subtitles_prepared_etag = %v", watermark)
	}

	// English preference queues ONLY PassKey (not Japanese ImagesKey) at priority 5.
	queued, _, err = EnqueueEpisodeSubtitles(ctx, pool, SubtitlePrepRequest{
		EpisodeID: epMixed, SubtitleLang: "en", SubtitlesWanted: true, Priority: 5, Locations: []Location{localLoc},
	})
	if err != nil || !queued {
		t.Fatalf("eng preference queued=%v err=%v, want true/nil", queued, err)
	}
	passKey := subtitles.PassKey(media.Source{ID: mixedSrc, ETag: "etag-ep1"})
	imgKey := subtitles.ImagesKey(media.Source{ID: mixedSrc, ETag: "etag-ep1"})
	var count int
	var prio int16
	if err := pool.QueryRow(ctx, `SELECT count(*), min(priority) FROM subtitle_jobs WHERE source_id = $1`, mixedSrc).Scan(&count, &prio); err != nil {
		t.Fatal(err)
	}
	if count != 1 || prio != 5 {
		t.Fatalf("got %d jobs priority %d, want 1 at 5", count, prio)
	}
	var gotKey string
	if err := pool.QueryRow(ctx, `SELECT key FROM subtitle_jobs WHERE source_id = $1`, mixedSrc).Scan(&gotKey); err != nil {
		t.Fatal(err)
	}
	if gotKey != passKey {
		t.Fatalf("queued key = %q, want %q", gotKey, passKey)
	}

	// Repeating the same call is idempotent (no duplicate row, queued=false).
	queued, _, err = EnqueueEpisodeSubtitles(ctx, pool, SubtitlePrepRequest{
		EpisodeID: epMixed, SubtitleLang: "en", SubtitlesWanted: true, Priority: 5, Locations: []Location{localLoc},
	})
	if err != nil || queued {
		t.Fatalf("repeated enqueue queued=%v err=%v, want false/nil", queued, err)
	}

	// Pre-existing backfill job (priority 20) for ImagesKey is promoted to priority 5 without duplicating.
	if _, err := pool.Exec(ctx, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location)
		VALUES ($1, 'images', $2, $3, 0, 20, 'local')`, imgKey, epMixed, mixedSrc); err != nil {
		t.Fatal(err)
	}
	queued, _, err = EnqueueEpisodeSubtitles(ctx, pool, SubtitlePrepRequest{
		EpisodeID: epMixed, SubtitleLang: "ja", SubtitlesWanted: true, Priority: 5, Locations: []Location{localLoc},
	})
	if err != nil || !queued {
		t.Fatalf("promoting backfill img job queued=%v err=%v, want true/nil", queued, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*), min(priority) FROM subtitle_jobs WHERE key = $1`, imgKey).Scan(&count, &prio); err != nil {
		t.Fatal(err)
	}
	if count != 1 || prio != 5 {
		t.Fatalf("promoted img job count=%d priority=%d, want 1 at 5", count, prio)
	}

	// Budget-capped storage skips enqueueing new jobs.
	epBudget := seedEpisodeItem(t, pool, "", s1ID, "Budget Test", 2, nil, false)
	seedEpisodeCopy(t, pool, epBudget, "local", "ep2.mkv", "etag-ep2", "mkv", mixedReading, nil)
	if _, err := pool.Exec(ctx, `INSERT INTO sweeps (name, store_bytes) VALUES ('segments', 500)
		ON CONFLICT (name) DO UPDATE SET store_bytes = EXCLUDED.store_bytes`); err != nil {
		t.Fatal(err)
	}
	queued, _, err = EnqueueEpisodeSubtitles(ctx, pool, SubtitlePrepRequest{
		EpisodeID: epBudget, SubtitleLang: "en", SubtitlesWanted: true, Priority: 5, Locations: []Location{localLoc}, MadeBudget: 500,
	})
	if err != nil || queued {
		t.Fatalf("budget-capped enqueue queued=%v err=%v, want false/nil", queued, err)
	}

	// S3 auto skips embedded full-file jobs but prepares beside-text files.
	epS3 := seedEpisodeItem(t, pool, "", s1ID, "Remote Copy", 3, nil, false)
	s3Src, _ := seedEpisodeCopy(t, pool, epS3, "remote", "ep3.mkv", "etag-ep3", "mkv", mixedReading, nil)
	seedBesideTextFile(t, pool, s3Src, "ep3.eng.srt", "srt-v1", "eng", 1025)
	queued, _, err = EnqueueEpisodeSubtitles(ctx, pool, SubtitlePrepRequest{
		EpisodeID: epS3, SubtitleLang: "en", SubtitlesWanted: true, Priority: 5, Locations: []Location{s3Loc},
	})
	if err != nil || !queued {
		t.Fatalf("s3 beside enqueue queued=%v err=%v, want true/nil", queued, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*), min(idx) FROM subtitle_jobs WHERE source_id = $1`, s3Src).Scan(&count, &prio); err != nil {
		t.Fatal(err)
	}
	if count != 1 || prio != 1025 {
		t.Fatalf("s3 auto should queue only beside track 1025, got count=%d idx=%d", count, prio)
	}

	// Disabled location queues nothing.
	epOff := seedEpisodeItem(t, pool, "", s1ID, "Disabled Copy", 4, nil, false)
	seedEpisodeCopy(t, pool, epOff, "disabled", "ep4.mkv", "etag-ep4", "mkv", mixedReading, nil)
	queued, _, err = EnqueueEpisodeSubtitles(ctx, pool, SubtitlePrepRequest{
		EpisodeID: epOff, SubtitleLang: "en", SubtitlesWanted: true, Priority: 5, Locations: []Location{offLoc},
	})
	if err != nil || queued {
		t.Fatalf("disabled location queued=%v err=%v, want false/nil", queued, err)
	}

	// Multi-copy mirror episode prepares at most one copy, and AllowedVersions restricts to allowed reading only.
	epMulti := seedEpisodeItem(t, pool, "", s1ID, "Multi Version", 5, nil, false)
	_, allowedReading := seedEpisodeCopy(t, pool, epMulti, "local", "ep5-1080.mkv", "etag-5a", "mkv", mixedReading, nil)
	uhdReading := mixedReading
	uhdReading.Picture = &media.Picture{Codec: "hevc", Width: 3840, Height: 2160, Transfer: "smpte2084"}
	disallowedSrc, _ := seedEpisodeCopy(t, pool, epMulti, "local", "ep5-4k.mkv", "etag-5b", "mkv", uhdReading, nil)
	queued, _, err = EnqueueEpisodeSubtitles(ctx, pool, SubtitlePrepRequest{
		EpisodeID:       epMulti,
		AllowedVersions: map[string]bool{allowedReading: true},
		SubtitleLang:    "en",
		SubtitlesWanted: true,
		Priority:        5,
		Locations:       []Location{localLoc},
	})
	if err != nil || !queued {
		t.Fatalf("allowed version enqueue queued=%v err=%v, want true/nil", queued, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE source_id = $1`, disallowedSrc).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("disallowed version queued %d jobs, want 0", count)
	}
}
