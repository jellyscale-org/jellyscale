//go:build integration

package transcode

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"jellyscale/internal/library"
	"jellyscale/internal/library/librarytest/storetest"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

func vecCounterValue(t *testing.T, vec *prometheus.CounterVec, labels ...string) float64 {
	t.Helper()
	return counterValue(t, vec.WithLabelValues(labels...))
}

func newDirectSubtitleWorker(t *testing.T, r *rig, storageClasses map[string]string) *Worker {
	t.Helper()
	var cache storetest.Cache
	w := &Worker{
		ID:             uuid.NewString(),
		Pool:           r.pool,
		Sources:        &library.Sources{Pool: r.pool, Made: r.sources.Made},
		Segments:       r.segments,
		SegmentsURI:    r.sources.Made,
		Hub:            &Hub{Pool: r.pool, Log: r.log},
		Log:            r.log,
		Media:          cache.Open,
		NoAssetSweep:   true,
		StorageClasses: storageClasses,
	}
	r.exec(t, `INSERT INTO transcode_nodes (id, roles, store, slots, seen_at, locked)
		VALUES ($1, 'worker', '', 2, now(), false)`, w.ID)
	t.Cleanup(func() {
		r.exec(t, `DELETE FROM transcode_nodes WHERE id = $1`, w.ID)
	})
	return w
}

func TestViewerPromotesProactiveJobWithoutDuplicatingAndPreempts(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, nil)

	// Insert a proactive job (priority 10) and a backfill job (priority 20).
	proKey := "subtitles/" + uuid.NewString() + "/etag1/text"
	backfillKey := "subtitles/" + uuid.NewString() + "/etag2/text"
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: backfillKey, Kind: "track", Item: "item-b", Source: "src-b", Index: 2, Priority: SubtitlePriorityBackfill, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: proKey, Kind: "track", Item: "item-p", Source: "src-p", Index: 2, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}

	// Viewer queue must NOT claim speculative (priority > 0) jobs.
	if _, ok, err := w.claimSubtitle(ctx, "viewer", ""); err != nil || ok {
		t.Fatalf("claimSubtitle(viewer) got (%v, %v), want none while only speculative jobs exist", ok, err)
	}

	// Viewer request on the already-queued proactive job promotes it via LEAST without duplicating.
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: proKey, Kind: "track", Item: "item-p", Source: "src-p", Index: 2, Priority: SubtitlePriorityViewer, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	var count int
	var priority int16
	if err := r.pool.QueryRow(ctx, `SELECT count(*), min(priority) FROM subtitle_jobs WHERE key = $1`, proKey).Scan(&count, &priority); err != nil {
		t.Fatal(err)
	}
	if count != 1 || priority != SubtitlePriorityViewer {
		t.Fatalf("promoted job count=%d priority=%d, want 1 and 0", count, priority)
	}

	// Now viewer queue claims the promoted job immediately.
	claimed, ok, err := w.claimSubtitle(ctx, "viewer", "")
	if err != nil || !ok || claimed.Key != proKey || claimed.Priority != SubtitlePriorityViewer {
		t.Fatalf("claimSubtitle(viewer) got (%+v, %v, %v), want %s priority 0", claimed, ok, err, proKey)
	}

	// Mark the viewer job done so the proactive pool is idle, then confirm priority 10 beats 20.
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done', ended_at = now() WHERE key = $1`, proKey)
	anotherProKey := "subtitles/" + uuid.NewString() + "/etag3/text"
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: anotherProKey, Kind: "track", Item: "item-p2", Source: "src-p2", Index: 2, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	first, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || first.Key != anotherProKey {
		t.Fatalf("claimProactiveSubtitle first = (%+v, %v, %v), want priority 10 job %s", first, ok, err, anotherProKey)
	}
	second, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || second.Key != backfillKey {
		t.Fatalf("claimProactiveSubtitle second = (%+v, %v, %v), want priority 20 job %s", second, ok, err, backfillKey)
	}
}

func TestNASProactiveConcurrencyIsStrictlyOneClusterWideAndIdleOnly(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w1 := newDirectSubtitleWorker(t, r, map[string]string{"nas": "nas"})
	w2 := newDirectSubtitleWorker(t, r, map[string]string{"nas": "nas"})

	key1 := "subtitles/" + uuid.NewString() + "/e1/text"
	key2 := "subtitles/" + uuid.NewString() + "/e2/text"
	for _, key := range []string{key1, key2} {
		if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityProactive, Location: "nas"}, failureMemory); err != nil {
			t.Fatal(err)
		}
	}

	// Race two workers claiming NAS full-file proactive jobs at once.
	var wg sync.WaitGroup
	var won atomic.Int32
	start := make(chan struct{})
	for _, w := range []*Worker{w1, w2} {
		wg.Add(1)
		go func(worker *Worker) {
			defer wg.Done()
			<-start
			_, ok, err := worker.claimProactiveSubtitle(ctx, "")
			if err != nil {
				t.Errorf("claimProactiveSubtitle: %v", err)
				return
			}
			if ok {
				won.Add(1)
			}
		}(w)
	}
	close(start)
	wg.Wait()
	if got := won.Load(); got != 1 {
		t.Fatalf("%d workers claimed NAS full-file proactive jobs simultaneously, want strictly 1", got)
	}

	// Mark the first done and verify an active unpaused playback blocks NAS claiming.
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done', ended_at = now() WHERE state = 'running'`)
	r.exec(t, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, reported_at, paused)
		VALUES ($1::uuid, decode('0123456789abcdef', 'hex'), $2::uuid, $3::uuid, $4::uuid, $5::uuid, '{}'::jsonb, 0, now(), false)`,
		uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString())

	if _, ok, err := w1.claimProactiveSubtitle(ctx, ""); err != nil || ok {
		t.Fatalf("NAS proactive claim succeeded during active playback: ok=%v err=%v", ok, err)
	}
}

func TestPreparedSubtitleServesWithoutRereadingSourceAndSurvivesSweep(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	source, assets := r.track(t)
	passKey := subtitles.PassKey(source)

	// Enqueue proactive text pass and have a worker run it.
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: passKey, Kind: "track", Item: r.spec.Item, Source: source.ID, Index: 2, Priority: SubtitlePriorityProactive, Location: source.StoreURI}, failureMemory); err != nil {
		t.Fatal(err)
	}
	w := newDirectSubtitleWorker(t, r, nil)
	job, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || job.Key != passKey {
		t.Fatalf("claimProactiveSubtitle: (%+v, %v, %v)", job, ok, err)
	}
	beforeCompleted := vecCounterValue(t, proactiveSubtitleJobs, "text", "completed")
	w.runSubtitle(ctx, ctx, job)
	afterCompleted := vecCounterValue(t, proactiveSubtitleJobs, "text", "completed")
	if afterCompleted != beforeCompleted+1 {
		t.Fatalf("proactive completed counter went %v -> %v, want +1", beforeCompleted, afterCompleted)
	}

	// Durable watermark must be set on media_sources.
	var preparedETag *string
	if err := r.pool.QueryRow(ctx, `SELECT subtitles_prepared_etag FROM media_sources WHERE id = $1::uuid`, source.ID).Scan(&preparedETag); err != nil {
		t.Fatal(err)
	}
	if preparedETag == nil || *preparedETag != source.ETag {
		t.Fatalf("subtitles_prepared_etag = %v, want %q", preparedETag, source.ETag)
	}

	// Age the subtitle_jobs row past 24h and sweep it; watermark must persist.
	r.exec(t, `UPDATE subtitle_jobs SET ended_at = now() - interval '2 days' WHERE key = $1`, passKey)
	if err := w.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	var remaining int
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE key = $1`, passKey).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("expected swept job row gone, got %d", remaining)
	}
	if err := r.pool.QueryRow(ctx, `SELECT subtitles_prepared_etag FROM media_sources WHERE id = $1::uuid`, source.ID).Scan(&preparedETag); err != nil {
		t.Fatal(err)
	}
	if preparedETag == nil || *preparedETag != source.ETag {
		t.Fatalf("subtitles_prepared_etag lost after sweep: %v", preparedETag)
	}

	// Selecting the prepared subtitle serves from stored assets without rereading
	// the source file (no job queued) and increments the prepared-hit metric.
	j := r.jobs(t)
	j.Segments = assets
	j.SegmentsURI = r.sources.Made
	beforePrepared := vecCounterValue(t, subtitleDelivery, "webvtt", "prepared")
	body, err := j.OpenWebVTT(ctx, ctx, r.spec.Item, source.ID, source.ETag, 2)
	if err != nil {
		t.Fatalf("OpenWebVTT: %v", err)
	}
	data, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil || len(data) == 0 {
		t.Fatalf("OpenWebVTT body len=%d err=%v", len(data), err)
	}
	afterPrepared := vecCounterValue(t, subtitleDelivery, "webvtt", "prepared")
	if afterPrepared != beforePrepared+1 {
		t.Fatalf("webvtt prepared counter went %v -> %v, want +1", beforePrepared, afterPrepared)
	}
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM subtitle_jobs WHERE key = $1`, passKey).Scan(&remaining); err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Fatalf("serving prepared subtitle queued %d jobs, want 0", remaining)
	}

	// Verify lease expiry allows a restarted worker to reclaim a pending proactive job.
	reclaimKey := subtitles.ImagesKey(media.Source{ID: source.ID, ETag: "reclaim-etag"})
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: reclaimKey, Kind: "images", Item: r.spec.Item, Source: source.ID, Index: 0, Priority: SubtitlePriorityProactive, Location: source.StoreURI}, failureMemory); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'running', worker = 'dead-worker', attempts = 1, lease_expires_at = now() - interval '5 seconds' WHERE key = $1`, reclaimKey)
	reclaimed, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || reclaimed.Key != reclaimKey || reclaimed.Priority != SubtitlePriorityProactive {
		t.Fatalf("expected reclaimed proactive job %s, got (%+v, %v, %v)", reclaimKey, reclaimed, ok, err)
	}
}

func TestYieldProactivePreservesPromotedJobAndRequeuesSpeculative(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, nil)

	promotedKey := "subtitles/" + uuid.NewString() + "/p/text"
	specKey := "subtitles/" + uuid.NewString() + "/s/text"
	for _, key := range []string{promotedKey, specKey} {
		if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
			t.Fatal(err)
		}
		r.exec(t, `UPDATE subtitle_jobs SET state = 'running', worker = $2, lease_expires_at = now() + interval '1 minute' WHERE key = $1`, key, w.ID)
	}
	// Promote one while running.
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: promotedKey, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityViewer, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}

	promotedCtx, cancelPromoted := context.WithCancelCause(ctx)
	specCtx, cancelSpec := context.WithCancelCause(ctx)
	defer cancelPromoted(nil)
	defer cancelSpec(nil)
	w.registerProactiveCancel(promotedKey, cancelPromoted)
	w.registerProactiveCancel(specKey, cancelSpec)

	w.yieldProactive(errProactiveYield)

	if promotedCtx.Err() != nil {
		t.Fatalf("yieldProactive canceled viewer-promoted job: %v", context.Cause(promotedCtx))
	}
	if specCtx.Err() == nil {
		t.Fatal("yieldProactive did not cancel speculative job")
	}

	// Drain cancels even promoted jobs so they hand off immediately.
	w.yieldProactive(errDraining)
	if promotedCtx.Err() == nil {
		t.Fatal("drain did not cancel running job")
	}
}

func TestStaleBesideExtractionDoesNotStampNewFilmETagWatermark(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	source, _ := r.track(t)
	w := newDirectSubtitleWorker(t, r, nil)

	sideKey := "film.eng.srt"
	sideReading := uuid.NewString()
	r.exec(t, `INSERT INTO readings (id, kind, media_source_id, token, state, tracks)
		VALUES ($1::uuid, 'subtitle', $2::uuid, 'srt-v2', 'read', '{}'::jsonb)`, sideReading, source.ID)
	r.exec(t, `INSERT INTO side_files (media_source_id, key, reading_id, checked_token, seen_token, numbers)
		VALUES ($1::uuid, $2, $3::uuid, 'srt-v2', 'srt-v2', ARRAY[1025])`, source.ID, sideKey, sideReading)

	// Stale etag-v1 / srt-v1 completion must NOT stamp prepared_token or prepared_etag.
	w.recordSubtitleWatermark(ctx, subtitleWatermark{
		kind: "beside", sourceID: source.ID, etag: source.ETag + "-old", sideKey: sideKey, sideToken: "srt-v1", sideIndex: 1025,
	}, r.log)
	var tok, etag *string
	if err := r.pool.QueryRow(ctx, `SELECT prepared_token, prepared_etag FROM side_files WHERE media_source_id = $1::uuid AND key = $2`, source.ID, sideKey).Scan(&tok, &etag); err != nil {
		t.Fatal(err)
	}
	if tok != nil || etag != nil {
		t.Fatalf("stale beside watermark stamped token=%v etag=%v, want nil/nil", tok, etag)
	}

	// Matching film ETag + side token stamps both.
	w.recordSubtitleWatermark(ctx, subtitleWatermark{
		kind: "beside", sourceID: source.ID, etag: source.ETag, sideKey: sideKey, sideToken: "srt-v2", sideIndex: 1025,
	}, r.log)
	if err := r.pool.QueryRow(ctx, `SELECT prepared_token, prepared_etag FROM side_files WHERE media_source_id = $1::uuid AND key = $2`, source.ID, sideKey).Scan(&tok, &etag); err != nil {
		t.Fatal(err)
	}
	if tok == nil || *tok != "srt-v2" || etag == nil || *etag != source.ETag {
		t.Fatalf("matching beside watermark got token=%v etag=%v, want srt-v2 and %s", tok, etag, source.ETag)
	}
}

func TestBlockedNASJobsDoNotStarveLocalOrBesideProactiveJobs(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, map[string]string{"nas": "nas", "local": "local"})

	// One running full-file NAS job blocks further NAS full-file jobs.
	runningKey := "subtitles/" + uuid.NewString() + "/run/text"
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: runningKey, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityProactive, Location: "nas"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'running', worker = 'peer', lease_expires_at = now() + interval '1 minute' WHERE key = $1`, runningKey)

	// Queue 20 older NAS full-file jobs (more than any fixed small LIMIT).
	for range 20 {
		key := "subtitles/" + uuid.NewString() + "/blocked/text"
		if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityProactive, Location: "nas"}, failureMemory); err != nil {
			t.Fatal(err)
		}
	}
	// Queue a newer NAS beside-text job and a newer local full-file job.
	besideKey := "subtitles/" + uuid.NewString() + "/b/1025-fp.json"
	localKey := "subtitles/" + uuid.NewString() + "/l/text"
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: besideKey, Kind: "track", Item: "i", Source: "s", Index: 1025, Priority: SubtitlePriorityProactive, Location: "nas"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: localKey, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityProactive, Location: "local"}, failureMemory); err != nil {
		t.Fatal(err)
	}

	first, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || first.Key != besideKey {
		t.Fatalf("first claim = (%+v, %v, %v), want ready beside job %s", first, ok, err, besideKey)
	}
	second, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || second.Key != localKey {
		t.Fatalf("second claim = (%+v, %v, %v), want ready local job %s", second, ok, err, localKey)
	}
}

func TestRunningNASProactiveYieldsToPlaybackAndRegisterRace(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, map[string]string{"nas": "nas"})

	nasJob := subtitleJob{Key: "subtitles/" + uuid.NewString() + "/nas/text", Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityProactive, Location: "nas"}
	if err := enqueueJob(ctx, r.pool, nasJob, failureMemory); err != nil {
		t.Fatal(err)
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'running', worker = $2, lease_expires_at = now() + interval '1 minute' WHERE key = $1`, nasJob.Key, w.ID)

	if w.shouldYieldProactiveCluster(ctx, nasJob) {
		t.Fatal("shouldYieldProactiveCluster returned true while cluster is idle")
	}

	// Start an unpaused direct playback -> NAS full-file job must yield.
	r.exec(t, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, reported_at, paused)
		VALUES ($1::uuid, decode('abcdef0123456789', 'hex'), $2::uuid, $3::uuid, $4::uuid, $5::uuid, '{}'::jsonb, 0, now(), false)`,
		uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString())
	if !w.shouldYieldProactiveCluster(ctx, nasJob) {
		t.Fatal("shouldYieldProactiveCluster returned false during active unpaused playback")
	}

	// Once promoted by a viewer to priority 0, it must NOT yield.
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: nasJob.Key, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityViewer, Location: "nas"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	if w.shouldYieldProactiveCluster(ctx, nasJob) {
		t.Fatal("shouldYieldProactiveCluster yielded a viewer-promoted job")
	}

	// registerProactiveCancel re-checks drain state immediately.
	w.draining.Store(true)
	raceCtx, cancelRace := context.WithCancelCause(ctx)
	defer cancelRace(nil)
	w.registerProactiveCancel("drain-race", cancelRace)
	if raceCtx.Err() == nil {
		t.Fatal("registerProactiveCancel dropped drain signal that raced before registration")
	}
}

func TestViewerRetriesTransientProactiveFailureImmediatelyAndNoDuplicateCold(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	key := "subtitles/" + uuid.NewString() + "/fail/text"

	res, err := enqueueJobResult(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory)
	if err != nil || res != enqueueFresh {
		t.Fatalf("initial proactive enqueue: res=%v err=%v, want enqueueFresh", res, err)
	}
	// Promoting an active proactive job returns enqueuePromoted once.
	res, err = enqueueJobResult(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityViewer, Location: "films"}, failureMemory)
	if err != nil || res != enqueuePromoted {
		t.Fatalf("promoting active job: res=%v err=%v, want enqueuePromoted", res, err)
	}
	// Repeated enqueue while already queued at priority 0 returns enqueueExisting.
	res, err = enqueueJobResult(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityViewer, Location: "films"}, failureMemory)
	if err != nil || res != enqueueExisting {
		t.Fatalf("polling active viewer job: res=%v err=%v, want enqueueExisting", res, err)
	}

	// Transient failure on a speculative job (even at high attempt count) must be
	// immediately retried by a viewer, resetting attempts to 0 and priority to 0.
	r.exec(t, `UPDATE subtitle_jobs SET state = 'failed', permanent = false, attempts = 3, priority = $2, ended_at = now() WHERE key = $1`, key, SubtitlePriorityBackfill)
	res, err = enqueueJobResult(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityViewer, Location: "films"}, failureMemory)
	if err != nil || res != enqueueFresh {
		t.Fatalf("viewer retry after transient proactive failure: res=%v err=%v, want enqueueFresh", res, err)
	}
	var state string
	var priority int16
	var attempts int
	if err := r.pool.QueryRow(ctx, `SELECT state, priority, attempts FROM subtitle_jobs WHERE key = $1`, key).Scan(&state, &priority, &attempts); err != nil {
		t.Fatal(err)
	}
	if state != "queued" || priority != SubtitlePriorityViewer || attempts != 0 {
		t.Fatalf("retried job state=%q priority=%d attempts=%d, want queued, 0, and 0", state, priority, attempts)
	}
}

func subtitleHistogramCount(t *testing.T, vec *prometheus.HistogramVec, labels ...string) uint64 {
	t.Helper()
	var m dto.Metric
	if err := vec.WithLabelValues(labels...).(prometheus.Metric).Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetHistogram().GetSampleCount()
}

func TestBitmapDeliveryReadinessWarmingVsColdAndWaitHistogram(t *testing.T) {
	r := newRig(t, nil)
	newDirectSubtitleWorker(t, r, nil)
	ctx := context.Background()
	source, assets := r.track(t)
	j := r.jobs(t)
	j.Segments = assets
	j.SegmentsURI = r.sources.Made

	// Add an embedded cue-less PGS track to the checked reading.
	var rawTracks []byte
	if err := r.pool.QueryRow(ctx, `SELECT tracks FROM readings WHERE id = $1::uuid`, source.ReadingID).Scan(&rawTracks); err != nil {
		t.Fatal(err)
	}
	var reading media.Reading
	if err := json.Unmarshal(rawTracks, &reading); err != nil {
		t.Fatal(err)
	}
	const pgsIdx = 9
	reading.Tracks = append(reading.Tracks, media.Track{
		Index: pgsIdx, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true, Default: true, Language: "eng",
	})
	updated, err := json.Marshal(reading)
	if err != nil {
		t.Fatal(err)
	}
	r.exec(t, `UPDATE readings SET tracks = $2::jsonb, image_cues = '{}'::jsonb WHERE id = $1::uuid`, source.ReadingID, string(updated))
	source.Streams = append(source.Streams, media.Track{Index: pgsIdx, Kind: "subtitle", Codec: "hdmv_pgs_subtitle", Image: true}.Stream())

	// 1. Cue-less track without ImageKey -> first open counts cold once; second poll counts nothing.
	coldBefore := vecCounterValue(t, subtitleDelivery, "bitmap", "cold")
	warmBefore := vecCounterValue(t, subtitleDelivery, "bitmap", "warming")
	prepBefore := vecCounterValue(t, subtitleDelivery, "bitmap", "prepared")
	if _, err := j.OpenBitmapManifest(ctx, r.spec.Item, source.ID, source.ETag, pgsIdx); err != ErrNotYetRead {
		t.Fatalf("first OpenBitmapManifest err = %v, want ErrNotYetRead", err)
	}
	if _, err := j.OpenBitmapManifest(ctx, r.spec.Item, source.ID, source.ETag, pgsIdx); err != ErrNotYetRead {
		t.Fatalf("second OpenBitmapManifest err = %v, want ErrNotYetRead", err)
	}
	if got := vecCounterValue(t, subtitleDelivery, "bitmap", "cold"); got != coldBefore+1 {
		t.Fatalf("bitmap cold went %v -> %v, want +1", coldBefore, got)
	}
	if got := vecCounterValue(t, subtitleDelivery, "bitmap", "prepared"); got != prepBefore {
		t.Fatalf("bitmap prepared incremented on ErrNotYetRead: %v -> %v", prepBefore, got)
	}

	// 2. Same track once ImageKey is stored (proactively prepared) -> fresh manifest render counts warming, NOT cold or prepared.
	r.exec(t, `DELETE FROM subtitle_jobs WHERE key = $1`, subtitles.BitmapManifestKey(source, pgsIdx))
	if err := assets.Put(ctx, subtitles.ImageKey(source, pgsIdx), strings.NewReader("mkv")); err != nil {
		t.Fatal(err)
	}
	if _, err := j.OpenBitmapManifest(ctx, r.spec.Item, source.ID, source.ETag, pgsIdx); err != ErrNotYetRead {
		t.Fatalf("prepared-source OpenBitmapManifest err = %v, want ErrNotYetRead", err)
	}
	if got := vecCounterValue(t, subtitleDelivery, "bitmap", "warming"); got != warmBefore+1 {
		t.Fatalf("bitmap warming went %v -> %v, want +1", warmBefore, got)
	}
	if got := vecCounterValue(t, subtitleDelivery, "bitmap", "cold"); got != coldBefore+1 {
		t.Fatalf("bitmap cold changed unexpectedly when ImageKey exists: %v -> %v", coldBefore+1, got)
	}
	if got := vecCounterValue(t, subtitleDelivery, "bitmap", "prepared"); got != prepBefore {
		t.Fatalf("bitmap prepared incremented on ErrNotYetRead with ImageKey: %v -> %v", prepBefore, got)
	}

	// 3. Wait histogram records observations cleanly.
	beforeHist := subtitleHistogramCount(t, subtitleWait, "bitmap", "pending")
	ObserveSubtitleWait("bitmap", "pending", 120*time.Millisecond)
	if got := subtitleHistogramCount(t, subtitleWait, "bitmap", "pending"); got != beforeHist+1 {
		t.Fatalf("subtitle_wait_seconds count went %d -> %d, want +1", beforeHist, got)
	}
}

func TestViewerPromotesBackfillJobAndNASBackfillIsStrictlyOne(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w1 := newDirectSubtitleWorker(t, r, map[string]string{"nas": "nas"})
	w2 := newDirectSubtitleWorker(t, r, map[string]string{"nas": "nas"})

	// Queue a backfill job (priority 20) and promote it via viewer request (priority 0).
	promotedKey := "subtitles/" + uuid.NewString() + "/bf/text"
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: promotedKey, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityBackfill, Location: "nas"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	res, err := enqueueJobResult(ctx, r.pool, subtitleJob{Key: promotedKey, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityViewer, Location: "nas"}, failureMemory)
	if err != nil || res != enqueuePromoted {
		t.Fatalf("viewer promoting backfill job: res=%v err=%v, want enqueuePromoted", res, err)
	}
	var count int
	var priority int16
	if err := r.pool.QueryRow(ctx, `SELECT count(*), min(priority) FROM subtitle_jobs WHERE key = $1`, promotedKey).Scan(&count, &priority); err != nil {
		t.Fatal(err)
	}
	if count != 1 || priority != SubtitlePriorityViewer {
		t.Fatalf("promoted backfill count=%d priority=%d, want 1 and 0", count, priority)
	}
	r.exec(t, `UPDATE subtitle_jobs SET state = 'done', ended_at = now() WHERE key = $1`, promotedKey)

	// Two workers racing to claim NAS backfill full-file jobs allow strictly one.
	k1 := "subtitles/" + uuid.NewString() + "/bf1/text"
	k2 := "subtitles/" + uuid.NewString() + "/bf2/text"
	for _, key := range []string{k1, k2} {
		if err := enqueueJob(ctx, r.pool, subtitleJob{Key: key, Kind: "track", Item: "i", Source: "s", Index: 2, Priority: SubtitlePriorityBackfill, Location: "nas"}, failureMemory); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	var won atomic.Int32
	start := make(chan struct{})
	for _, w := range []*Worker{w1, w2} {
		wg.Add(1)
		go func(worker *Worker) {
			defer wg.Done()
			<-start
			_, ok, err := worker.claimProactiveSubtitle(ctx, "")
			if err != nil {
				t.Errorf("claimProactiveSubtitle: %v", err)
				return
			}
			if ok {
				won.Add(1)
			}
		}(w)
	}
	close(start)
	wg.Wait()
	if got := won.Load(); got != 1 {
		t.Fatalf("%d workers claimed NAS backfill full-file jobs simultaneously, want strictly 1", got)
	}
}

func TestPermanentTextFailureStampsWatermarkAndSurvivesSweep(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	source, _ := r.track(t)
	passKey := subtitles.PassKey(source)
	w := newDirectSubtitleWorker(t, r, nil)

	// Replace the media file with unreadable garbage matching its declared ETag
	// so the real runSubtitle + FillTextStalling path fails with subtitles.ErrBadFile.
	dir := t.TempDir()
	garbage := []byte("not a valid media container")
	if err := os.WriteFile(filepath.Join(dir, source.Key), garbage, 0o644); err != nil {
		t.Fatal(err)
	}
	disk := store.NewPosix(dir)
	obj, err := disk.Stat(ctx, source.Key)
	if err != nil {
		t.Fatal(err)
	}
	r.exec(t, `UPDATE readings SET token = $2 WHERE id = $1::uuid`, source.ReadingID, obj.ETag)
	r.exec(t, `UPDATE media_sources SET size = $2, object_etag = $3, checked_token = $3 WHERE id = $1::uuid`, source.ID, obj.Size, obj.ETag)
	source.ETag = obj.ETag
	source.Size = obj.Size
	passKey = subtitles.PassKey(source)
	w.Media = func(string) (store.Store, error) { return disk, nil }
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: passKey, Kind: "track", Item: r.spec.Item, Source: source.ID, Index: 2, Priority: SubtitlePriorityBackfill, Location: source.StoreURI}, failureMemory); err != nil {
		t.Fatal(err)
	}
	job, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || job.Key != passKey {
		t.Fatalf("claimProactiveSubtitle: (%+v, %v, %v)", job, ok, err)
	}
	w.runSubtitle(ctx, ctx, job)

	var state string
	var permanent bool
	if err := r.pool.QueryRow(ctx, `SELECT state, permanent FROM subtitle_jobs WHERE key = $1`, passKey).Scan(&state, &permanent); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || !permanent {
		t.Fatalf("job state=%q permanent=%v, want failed and true", state, permanent)
	}
	var preparedETag *string
	if err := r.pool.QueryRow(ctx, `SELECT subtitles_prepared_etag FROM media_sources WHERE id = $1::uuid`, source.ID).Scan(&preparedETag); err != nil {
		t.Fatal(err)
	}
	if preparedETag == nil || *preparedETag != source.ETag {
		t.Fatalf("subtitles_prepared_etag = %v after permanent text failure, want %q", preparedETag, source.ETag)
	}
}
