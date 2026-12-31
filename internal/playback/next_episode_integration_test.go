//go:build integration

package playback

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/dbtest"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/people"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

type countingStore struct {
	*store.Posix
	opens atomic.Int64
}

func (c *countingStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	c.opens.Add(1)
	return c.Posix.Open(ctx, key, from, version)
}

func openNextEpisodePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	database := servertest.NewDatabase(t)
	address, err := url.Parse(testenv.DatabaseURL(t))
	if err != nil {
		t.Fatal(err)
	}
	address.Path = "/" + database.Name
	migrated, err := dbtest.OpenDSN(context.Background(), address.String())
	if err != nil {
		t.Fatal(err)
	}
	migrated.Close()
	pool, err := pgxpool.New(context.Background(), address.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func seedNextEpViewer(t *testing.T, pool *pgxpool.Pool, approved, limited bool, audioMode, audioLang, subMode, subLang string) Who {
	t.Helper()
	ctx := context.Background()
	accountID := uuid.NewString()
	profileID := uuid.NewString()
	deviceID := uuid.NewString()
	var aLang, sLang any
	if audioLang != "" {
		aLang = audioLang
	}
	if subLang != "" {
		sLang = subLang
	}
	if _, err := pool.Exec(ctx, `INSERT INTO accounts (id, issuer, subject, name, approved)
		VALUES ($1::uuid, 'https://idp.example.com', $2, 'Test Viewer', $3)`,
		accountID, uuid.NewString(), approved); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO profiles (id, account_id, name, limited, audio_mode, preferred_audio_language, subtitle_mode, preferred_subtitle_language)
		VALUES ($1::uuid, $2::uuid, 'Viewer', $3, $4, $5, $6, $7)`,
		profileID, accountID, limited, audioMode, aLang, subMode, sLang); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO devices (id, account_id, profile_id, app, issuer, client_id, credential_hash)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'player', 'https://idp.example.com', 'client', $4)`,
		deviceID, accountID, profileID, hashOf(deviceID)); err != nil {
		t.Fatal(err)
	}
	return Who{AccountID: accountID, ProfileID: profileID, DeviceID: deviceID}
}

func seedEpisodeFixture(t *testing.T, pool *pgxpool.Pool, seasonID, name string, epNum int, location, key, etag string, size int64, reading media.Reading) (epID, sourceID, readingID string) {
	t.Helper()
	ctx := context.Background()
	epID = uuid.NewString()
	sourceID = uuid.NewString()
	readingID = uuid.NewString()
	rawTracks, err := json.Marshal(reading)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, name_key, episode)
		VALUES ($1::uuid, 'episode', $2::uuid, $3, lower($3), $4)`,
		epID, seasonID, name, epNum); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO readings (id, kind, media_source_id, token, state, reader, container, length_ms, start_ms, tracks, image_cues, cue_state)
		VALUES ($1::uuid, 'video', $2::uuid, $3, 'read', 1, 'mkv', 10000, 0, $4::jsonb, '{}'::jsonb, 'read')`,
		readingID, sourceID, etag, string(rawTracks)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, size, object_etag, checked_token, seen_token, reading_id, state)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5, $6, $6, $6, $7::uuid, 'present')`,
		sourceID, epID, location, key, size, etag, readingID); err != nil {
		t.Fatal(err)
	}
	return epID, sourceID, readingID
}

func seedShowSeasons(t *testing.T, pool *pgxpool.Pool, name string) (showID, s1ID, s2ID string) {
	t.Helper()
	ctx := context.Background()
	showID = uuid.NewString()
	s1ID = uuid.NewString()
	s2ID = uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, name, name_key) VALUES ($1::uuid, 'show', $2, lower($2))`, showID, name); err != nil {
		t.Fatal(err)
	}
	for _, s := range []struct {
		id  string
		num int
	}{{s1ID, 1}, {s2ID, 2}} {
		if _, err := pool.Exec(ctx, `INSERT INTO items (id, kind, parent_id, name, name_key, season)
			VALUES ($1::uuid, 'season', $2::uuid, $3, lower($3), $4)`, s.id, showID, name, s.num); err != nil {
			t.Fatal(err)
		}
	}
	return showID, s1ID, s2ID
}

func makeRealSubtitledMKV(t *testing.T, dir, name string) (string, media.Reading, string, int64) {
	t.Helper()
	testenv.FFmpeg(t)
	ctx := context.Background()
	srt := filepath.Join(dir, name+".srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:01,000 --> 00:00:03,000\nNext episode line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, name)
	args := []string{"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=10:duration=4",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=4",
		"-f", "srt", "-i", srt,
		"-map", "0:v", "-map", "1:a", "-map", "2:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-profile:v", "high", "-pix_fmt", "yuv420p", "-g", "10",
		"-c:a", "aac", "-c:s", "copy",
		"-metadata:s:a:0", "language=eng",
		"-metadata:s:s:0", "language=eng",
		out,
	}
	if b, err := testenv.Command(t, "ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, b)
	}
	obj, err := store.NewPosix(dir).Stat(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := library.ProbeInput(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	return out, probe.Reading(), obj.ETag, obj.Size
}

func nextEpDirectDevice() Device {
	return Device{
		Delivery: []string{"file"},
		File:     FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true},
		Video: []VideoCapability{{
			Codec: "h264", Profiles: []string{"constrained-baseline", "baseline", "main", "high"}, MaxLevel: 52,
			MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"},
		}},
		Audio:     []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		Subtitles: LinkedSubtitles{ExternalText: []string{"webvtt"}},
	}
}

func TestNextEpisodeStartTriggersPrepAndServesWithoutReread(t *testing.T) {
	pool := openNextEpisodePool(t)
	ctx := context.Background()
	filmDir := t.TempDir()
	assetDir := t.TempDir()
	_, ep1Reading, ep1ETag, ep1Size := makeRealSubtitledMKV(t, filmDir, "ep1.mkv")
	_, ep2Reading, ep2ETag, ep2Size := makeRealSubtitledMKV(t, filmDir, "ep2.mkv")

	_, s1ID, s2ID := seedShowSeasons(t, pool, "Saltwater Desk")
	ep1ID, _, _ := seedEpisodeFixture(t, pool, s1ID, "Episode Ten", 10, "local", "ep1.mkv", ep1ETag, ep1Size, ep1Reading)
	ep2ID, ep2Src, _ := seedEpisodeFixture(t, pool, s2ID, "Season Two One", 1, "local", "ep2.mkv", ep2ETag, ep2Size, ep2Reading)

	who := seedNextEpViewer(t, pool, true, false, people.AudioOriginal, "", people.SubtitlesAlways, "en")
	svc := &Service{
		Pool:    pool,
		Silence: Silence,
		SubtitlePrepLocations: []collection.Location{{
			Name:             "local",
			Kind:             "disk",
			PrepareSubtitles: collection.SubtitlePrepAuto,
		}},
	}
	t.Cleanup(func() { svc.Close(context.Background()) })

	ep1Versions, err := collection.Versions(ctx, pool, ep1ID)
	if err != nil || len(ep1Versions) != 1 {
		t.Fatalf("ep1 versions: %v (%d)", err, len(ep1Versions))
	}

	// Play S01E10 -> opportunistically queues S02E01 subtitle pass at priority 5.
	if _, err := svc.Start(ctx, who, Request{
		TitleID: ep1ID, Versions: ep1Versions, Device: nextEpDirectDevice(),
	}); err != nil {
		t.Fatalf("Start ep1: %v", err)
	}
	// Repeat Play concurrently / after seek -> must remain idempotent (single row).
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = svc.Start(ctx, who, Request{
				TitleID: ep1ID, Versions: ep1Versions, Device: nextEpDirectDevice(),
			})
		}()
	}
	wg.Wait()
	passKey := subtitles.PassKey(media.Source{ID: ep2Src, ETag: ep2ETag})
	// Wait for the asynchronous next-episode job before closing svc, because
	// Close cancels in-flight opportunistic work immediately.
	servertest.WaitUntil(t, "next-episode subtitle job queued", func() bool {
		var count int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE item_id = $1`, ep2ID).Scan(&count)
		return err == nil && count > 0
	})
	svc.Close(ctx)

	var count int
	var prio int16
	if err := pool.QueryRow(ctx, `SELECT count(*), min(priority) FROM subtitle_jobs WHERE item_id = $1`, ep2ID).Scan(&count, &prio); err != nil {
		t.Fatal(err)
	}
	if count != 1 || prio != transcode.SubtitlePriorityNextEpisode {
		t.Fatalf("next episode job count=%d priority=%d, want 1 at %d", count, prio, transcode.SubtitlePriorityNextEpisode)
	}
	var gotKey string
	if err := pool.QueryRow(ctx, `SELECT key FROM subtitle_jobs WHERE item_id = $1`, ep2ID).Scan(&gotKey); err != nil {
		t.Fatal(err)
	}
	if gotKey != passKey {
		t.Fatalf("queued key = %q, want %q", gotKey, passKey)
	}

	// Run a real worker to complete the opportunistic next-episode job.
	films := &countingStore{Posix: store.NewPosix(filmDir)}
	assets := store.NewPosix(assetDir)
	workerID := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, slots, seen_at, locked)
		VALUES ($1, 'worker', '', 2, now(), false)`, workerID); err != nil {
		t.Fatal(err)
	}
	w := &transcode.Worker{
		ID:          workerID,
		Pool:        pool,
		Sources:     &library.Sources{Pool: pool, Made: "made"},
		Segments:    assets,
		SegmentsURI: "made",
		Hub:         &transcode.Hub{Pool: pool},
		Log:         slog.New(slog.NewTextHandler(os.Stderr, nil)),
		Media: func(name string) (store.Store, error) {
			if name == "made" {
				return assets, nil
			}
			return films, nil
		},
		NoAssetSweep: true,
	}
	subCtx, stopSub := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		w.RunSubtitles(subCtx)
	}()
	servertest.WaitUntil(t, "next-episode subtitle pass finished", func() bool {
		var state, jobErr string
		err := pool.QueryRow(ctx, `SELECT state, COALESCE(error, '') FROM subtitle_jobs WHERE key = $1`, passKey).Scan(&state, &jobErr)
		if err == nil && state == "failed" {
			t.Fatalf("next-episode subtitle job failed: %s", jobErr)
		}
		return err == nil && state == "done"
	})
	stopSub()
	<-done

	// Advance to S02E01 and verify OpenWebVTT serves prepared subtitles well
	// under 1 s without opening or rereading the original film file.
	ep2OpensBefore := films.opens.Load()
	var subIdx int
	for _, tr := range ep2Reading.Tracks {
		if tr.Kind == "subtitle" && tr.Text {
			subIdx = tr.Index
			break
		}
	}
	jobs := &transcode.Jobs{Pool: pool, Segments: assets, SegmentsURI: "made"}
	serveStart := time.Now()
	body, err := jobs.OpenWebVTT(ctx, ctx, ep2ID, ep2Src, ep2ETag, subIdx)
	if err != nil {
		t.Fatalf("OpenWebVTT ep2: %v", err)
	}
	data, err := io.ReadAll(body)
	_ = body.Close()
	elapsed := time.Since(serveStart)
	if err != nil || len(data) == 0 {
		t.Fatalf("OpenWebVTT ep2 body len=%d err=%v", len(data), err)
	}
	if elapsed > time.Second {
		t.Fatalf("prepared subtitle serve took %s, want <= 1s", elapsed)
	}
	if films.opens.Load() != ep2OpensBefore {
		t.Fatalf("serving prepared subtitle reopened film store: %d -> %d", ep2OpensBefore, films.opens.Load())
	}
}

func TestNextEpisodeAccessBoundariesAndDryRun(t *testing.T) {
	pool := openNextEpisodePool(t)
	ctx := context.Background()

	showID, s1ID, _ := seedShowSeasons(t, pool, "Harbor Watch")
	reading := media.Reading{
		Picture: &media.Picture{Codec: "h264", Width: 1920, Height: 1080},
		Tracks: []media.Track{
			{Index: 0, Kind: "video", Codec: "h264"},
			{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng"},
			{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
		},
	}
	ep1ID, _, _ := seedEpisodeFixture(t, pool, s1ID, "First", 1, "local", "e1.mkv", "etag-1", 4096, reading)
	ep2ID, ep2Src, _ := seedEpisodeFixture(t, pool, s1ID, "Second", 2, "local", "e2.mkv", "etag-2", 4096, reading)
	_ = showID

	svc := &Service{
		Pool:    pool,
		Silence: Silence,
		SubtitlePrepLocations: []collection.Location{{
			Name:             "local",
			Kind:             "disk",
			PrepareSubtitles: collection.SubtitlePrepAuto,
		}},
	}

	// 1. Limited profile with ep1 approved but ep2 NOT approved -> queues nothing.
	limited := seedNextEpViewer(t, pool, true, true, people.AudioOriginal, "", people.SubtitlesAlways, "en")
	if _, err := pool.Exec(ctx, `INSERT INTO profile_title_approvals (profile_id, title_id, decision)
		VALUES ($1::uuid, $2::uuid, 'approve')`, limited.ProfileID, ep1ID); err != nil {
		t.Fatal(err)
	}
	if err := svc.prepareNextEpisode(ctx, nextEpisodeRequest{profileID: limited.ProfileID, titleID: ep1ID}); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE item_id = $1`, ep2ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("limited profile without ep2 approval queued %d jobs, want 0", count)
	}

	// 2. Unapproved account -> queues nothing.
	unapproved := seedNextEpViewer(t, pool, false, false, people.AudioOriginal, "", people.SubtitlesAlways, "en")
	if err := svc.prepareNextEpisode(ctx, nextEpisodeRequest{profileID: unapproved.ProfileID, titleID: ep1ID}); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE item_id = $1`, ep2ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("unapproved account queued %d jobs, want 0", count)
	}

	// 3. Subtitle mode OFF with no explicit pick or hint -> queues nothing.
	subsOff := seedNextEpViewer(t, pool, true, false, people.AudioOriginal, "", people.SubtitlesOff, "")
	if err := svc.prepareNextEpisode(ctx, nextEpisodeRequest{profileID: subsOff.ProfileID, titleID: ep1ID}); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE item_id = $1`, ep2ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("subtitle_mode=off queued %d jobs, want 0", count)
	}

	// 4. Dry-run simulate Play queues nothing.
	ep1Versions, err := collection.Versions(ctx, pool, ep1ID)
	if err != nil {
		t.Fatal(err)
	}
	approved := seedNextEpViewer(t, pool, true, false, people.AudioOriginal, "", people.SubtitlesAlways, "en")
	if _, err := svc.Start(ctx, approved, Request{
		TitleID: ep1ID, Versions: ep1Versions, Device: nextEpDirectDevice(), dry: true,
	}); err != nil {
		t.Fatal(err)
	}
	svc.Close(ctx)
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE item_id = $1`, ep2ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("dry-run Start queued %d jobs, want 0", count)
	}

	// 5. Disabled account (state = 'off') even with explicit hints queues nothing.
	disabledAcc := seedNextEpViewer(t, pool, true, false, people.AudioOriginal, "", people.SubtitlesAlways, "en")
	if _, err := pool.Exec(ctx, `UPDATE accounts SET state = 'off' WHERE id = $1::uuid`, disabledAcc.AccountID); err != nil {
		t.Fatal(err)
	}
	if err := svc.prepareNextEpisode(ctx, nextEpisodeRequest{
		profileID: disabledAcc.ProfileID, titleID: ep1ID, audioLang: "en", subtitleLang: "en", subtitlesDecided: true, subtitlesWanted: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE item_id = $1`, ep2ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("disabled account queued %d jobs, want 0", count)
	}

	// 6. Removed profile (hidden_at IS NOT NULL) even with explicit hints queues nothing.
	removedProf := seedNextEpViewer(t, pool, true, false, people.AudioOriginal, "", people.SubtitlesAlways, "en")
	if _, err := pool.Exec(ctx, `UPDATE profiles SET hidden_at = now() WHERE id = $1::uuid`, removedProf.ProfileID); err != nil {
		t.Fatal(err)
	}
	if err := svc.prepareNextEpisode(ctx, nextEpisodeRequest{
		profileID: removedProf.ProfileID, titleID: ep1ID, audioLang: "en", subtitleLang: "en", subtitlesDecided: true, subtitlesWanted: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE item_id = $1`, ep2ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("removed profile queued %d jobs, want 0", count)
	}

	// 7. Final episode of show queues nothing.
	if err := svc.prepareNextEpisode(ctx, nextEpisodeRequest{profileID: approved.ProfileID, titleID: ep2ID}); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE source_id = $1`, ep2Src).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("final episode queued %d jobs, want 0", count)
	}
}

func TestNextEpisodeProfileSwitchDuringStartEnforcesCommittedProfile(t *testing.T) {
	pool := openNextEpisodePool(t)
	ctx := context.Background()

	_, s1ID, _ := seedShowSeasons(t, pool, "Harbor Switch")
	reading := media.Reading{
		Picture: &media.Picture{Codec: "h264", Width: 1920, Height: 1080},
		Tracks: []media.Track{
			{Index: 0, Kind: "video", Codec: "h264"},
			{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng"},
			{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
		},
	}
	ep1ID, _, _ := seedEpisodeFixture(t, pool, s1ID, "Episode One", 1, "local", "sw1.mkv", "sw-etag-1", 4096, reading)
	ep2ID, _, _ := seedEpisodeFixture(t, pool, s1ID, "Episode Two", 2, "local", "sw2.mkv", "sw-etag-2", 4096, reading)
	ep1Versions, err := collection.Versions(ctx, pool, ep1ID)
	if err != nil {
		t.Fatal(err)
	}

	// Unrestricted profile starts Play; a limited profile on the same account
	// may play ep1 but NOT ep2.
	who := seedNextEpViewer(t, pool, true, false, people.AudioOriginal, "", people.SubtitlesAlways, "en")
	limitedProfileID := uuid.NewString()
	if _, err := pool.Exec(ctx, `INSERT INTO profiles (id, account_id, name, limited, audio_mode, subtitle_mode, preferred_subtitle_language)
		VALUES ($1::uuid, $2::uuid, 'Limited', true, $3, $4, 'en')`,
		limitedProfileID, who.AccountID, people.AudioOriginal, people.SubtitlesAlways); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO profile_title_approvals (profile_id, title_id, decision)
		VALUES ($1::uuid, $2::uuid, 'approve')`, limitedProfileID, ep1ID); err != nil {
		t.Fatal(err)
	}
	var ep1Src, ep1Ver string
	if err := pool.QueryRow(ctx, `SELECT id::text, reading_id::text FROM media_sources WHERE item_id = $1::uuid`, ep1ID).Scan(&ep1Src, &ep1Ver); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO profile_approved_sources (profile_id, approval_title_id, source_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid)`, limitedProfileID, ep1ID, ep1Src); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO profile_approved_versions (profile_id, approval_title_id, reading_id)
		VALUES ($1::uuid, $2::uuid, $3::uuid)`, limitedProfileID, ep1ID, ep1Ver); err != nil {
		t.Fatal(err)
	}

	svc := &Service{
		Pool:    pool,
		Silence: Silence,
		SubtitlePrepLocations: []collection.Location{{
			Name:             "local",
			Kind:             "disk",
			PrepareSubtitles: collection.SubtitlePrepAuto,
		}},
	}
	t.Cleanup(func() { svc.Close(context.Background()) })

	// Hold an exclusive row lock on the device, switch it to the limited profile,
	// and release once Start is blocked inside commitFor on the device row.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `SELECT 1 FROM devices WHERE id = $1::uuid FOR UPDATE`, who.DeviceID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `UPDATE devices SET profile_id = $2::uuid WHERE id = $1::uuid`, who.DeviceID, limitedProfileID); err != nil {
		t.Fatal(err)
	}

	startedCh := make(chan Started, 1)
	errCh := make(chan error, 1)
	go func() {
		st, startErr := svc.Start(ctx, who, Request{
			TitleID: ep1ID, Versions: ep1Versions, Device: nextEpDirectDevice(),
		})
		startedCh <- st
		errCh <- startErr
	}()

	servertest.WaitUntil(t, "Start waiting on device row lock", func() bool {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%FROM devices%'
		)`).Scan(&waiting)
		return err == nil && waiting
	})
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	st := <-startedCh
	if err := <-errCh; err != nil {
		t.Fatalf("Start after profile switch: %v", err)
	}

	// Enqueue a FIFO sentinel on the same single-worker queue and wait for its
	// next-episode job row in Postgres so we prove the earlier profile-switched
	// Start finished running prepareNextEpisode before Close cancels nextEpCtx.
	_, sentS1ID, _ := seedShowSeasons(t, pool, "Sentinel Harbor")
	sentEp1ID, _, _ := seedEpisodeFixture(t, pool, sentS1ID, "Sentinel One", 1, "local", "sent1.mkv", "sent-etag-1", 4096, reading)
	sentEp2ID, _, _ := seedEpisodeFixture(t, pool, sentS1ID, "Sentinel Two", 2, "local", "sent2.mkv", "sent-etag-2", 4096, reading)
	sentEp1Versions, err := collection.Versions(ctx, pool, sentEp1ID)
	if err != nil {
		t.Fatal(err)
	}
	sentWho := seedNextEpViewer(t, pool, true, false, people.AudioOriginal, "", people.SubtitlesAlways, "en")
	if _, err := svc.Start(ctx, sentWho, Request{
		TitleID: sentEp1ID, Versions: sentEp1Versions, Device: nextEpDirectDevice(),
	}); err != nil {
		t.Fatalf("Start sentinel ep1: %v", err)
	}
	servertest.WaitUntil(t, "FIFO sentinel next-episode job queued", func() bool {
		var sentCount int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE item_id = $1`, sentEp2ID).Scan(&sentCount)
		return err == nil && sentCount > 0
	})
	svc.Close(ctx)

	var committedProfile string
	if err := pool.QueryRow(ctx, `SELECT profile_id::text FROM playbacks WHERE id = $1::uuid`, st.ID).Scan(&committedProfile); err != nil {
		t.Fatal(err)
	}
	if committedProfile != limitedProfileID {
		t.Fatalf("committed profile_id = %s, want limited profile %s", committedProfile, limitedProfileID)
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE item_id = $1`, ep2ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("mid-Start switch to limited profile queued %d jobs for unapproved next episode, want 0", count)
	}
}

func TestNextEpisodeCloseCancelsBlockedQueryAndDropsBufferedWork(t *testing.T) {
	pool := openNextEpisodePool(t)
	ctx := context.Background()

	_, s1ID, _ := seedShowSeasons(t, pool, "Shutdown Bay")
	reading := media.Reading{
		Picture: &media.Picture{Codec: "h264", Width: 1920, Height: 1080},
		Tracks: []media.Track{
			{Index: 0, Kind: "video", Codec: "h264"},
			{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Language: "eng"},
			{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"},
		},
	}
	ep1ID, _, _ := seedEpisodeFixture(t, pool, s1ID, "Blocked One", 1, "local", "b1.mkv", "b-etag-1", 4096, reading)
	_, _, _ = seedEpisodeFixture(t, pool, s1ID, "Blocked Two", 2, "local", "b2.mkv", "b-etag-2", 4096, reading)
	ep3ID, _, _ := seedEpisodeFixture(t, pool, s1ID, "Buffered Three", 3, "local", "b3.mkv", "b-etag-3", 4096, reading)
	ep4ID, _, _ := seedEpisodeFixture(t, pool, s1ID, "Buffered Four", 4, "local", "b4.mkv", "b-etag-4", 4096, reading)
	who := seedNextEpViewer(t, pool, true, false, people.AudioOriginal, "", people.SubtitlesAlways, "en")

	svc := &Service{
		Pool:    pool,
		Silence: Silence,
		SubtitlePrepLocations: []collection.Location{{
			Name:             "local",
			Kind:             "disk",
			PrepareSubtitles: collection.SubtitlePrepAuto,
		}},
	}

	// Block all reads of items so the first background prep blocks in Postgres.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `LOCK TABLE items IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	svc.enqueueNextEpisode(nextEpisodeRequest{profileID: who.ProfileID, titleID: ep1ID})
	svc.enqueueNextEpisode(nextEpisodeRequest{profileID: who.ProfileID, titleID: ep3ID})

	servertest.WaitUntil(t, "background next-episode query waiting on items lock", func() bool {
		var waiting bool
		err := pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type = 'Lock' AND query LIKE '%FROM items a%'
		)`).Scan(&waiting)
		return err == nil && waiting
	})

	// Close must cancel the in-flight query and exit the goroutine while Postgres
	// still holds the lock, without draining the buffered ep3 request.
	closeCtx, cancelClose := context.WithTimeout(ctx, 2*time.Second)
	defer cancelClose()
	svc.Close(closeCtx)
	if closeCtx.Err() != nil {
		t.Fatal("Close timed out waiting for blocked next-episode goroutine to exit")
	}

	_ = tx.Rollback(ctx)
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE item_id = $1`, ep4ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("buffered next-episode item ran after Close: got %d jobs for ep4, want 0", count)
	}
}
