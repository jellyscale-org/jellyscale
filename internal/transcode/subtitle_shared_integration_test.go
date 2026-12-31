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

	"github.com/google/uuid"

	"jellyscale/internal/library"
	"jellyscale/internal/library/librarytest/storetest"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
)

type countingPosixStore struct {
	*store.Posix
	opens atomic.Int64
	bytes atomic.Int64
}

func (c *countingPosixStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	rc, obj, err := c.Posix.Open(ctx, key, from, version)
	if err != nil {
		return nil, obj, err
	}
	c.opens.Add(1)
	return &countingReadCloser{ReadCloser: rc, bytes: &c.bytes}, obj, nil
}

type countingReadCloser struct {
	io.ReadCloser
	bytes *atomic.Int64
}

func (c *countingReadCloser) Read(p []byte) (int, error) {
	n, err := c.ReadCloser.Read(p)
	c.bytes.Add(int64(n))
	return n, err
}

func insertCoalescedFixture(t *testing.T, r *rig) (src media.Source, itemID, readingID, assetDir string, filmDir string) {
	t.Helper()
	testenv.FFmpeg(t)
	ctx := context.Background()
	filmDir = t.TempDir()
	assetDir = t.TempDir()
	srt := filepath.Join(filmDir, "sub.srt")
	sup := filepath.Join(filmDir, "sub.sup")
	if err := os.WriteFile(srt, []byte("1\n00:00:01,000 --> 00:00:03,000\nShared line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sup, testenv.PGS(1920, 1080, testenv.Cue{Start: 2, End: 5, X: 660, Y: 800, W: 300, H: 60}), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(filmDir, "film.mkv")
	args := []string{"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=10:duration=8",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=8",
		"-f", "srt", "-i", srt,
		"-i", sup,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-map", "3:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "20",
		"-c:a", "aac", "-c:s", "copy",
		"-metadata:s:s:0", "language=eng",
		"-metadata:s:s:1", "language=eng",
		out,
	}
	if b, err := testenv.Command(t, "ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, b)
	}
	obj, err := store.NewPosix(filmDir).Stat(ctx, "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	probe, err := library.ProbeInput(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	itemID = uuid.NewString()
	readingID = uuid.NewString()
	sourceID := uuid.NewString()
	rawTracks, err := json.Marshal(probe.Reading())
	if err != nil {
		t.Fatal(err)
	}
	r.exec(t, `INSERT INTO items (id) VALUES ($1::uuid)`, itemID)
	r.exec(t, `INSERT INTO readings (id, kind, state, media_source_id, token, container, tracks, peak_bps, video_peak_bps, init_bytes, peak_exact)
		VALUES ($1::uuid, 'video', 'read', $2::uuid, $3, 'mkv', $4::jsonb, 9999999, 8888888, 1024, false)`,
		readingID, sourceID, obj.ETag, rawTracks)
	r.exec(t, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, checked_token, size, state, reading_id, content_identity, added_at)
		VALUES ($1::uuid, $2::uuid, 'films', $3, $4, $4, $5, 'present', $6::uuid, '', now())`,
		sourceID, itemID, obj.Key, obj.ETag, obj.Size, readingID)

	src = media.Source{
		ID: sourceID, Key: obj.Key, ETag: obj.ETag, Size: obj.Size, Container: probe.Container,
		StoreURI: "films", AssetStoreURI: "file://" + assetDir,
		Streams: (media.Reading{Tracks: probe.Tracks}).Streams(),
	}
	if probe.StartMs != nil {
		src.StartMs = *probe.StartMs
	}
	src.StartTicks = probe.StartTicks
	return src, itemID, readingID, assetDir, filmDir
}

func TestClaimProactiveSubtitleCoalescesTextImagesAndPeak(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	src, itemID, readingID, assetDir, filmDir := insertCoalescedFixture(t, r)
	films := &countingPosixStore{Posix: store.NewPosix(filmDir)}
	assets := store.NewPosix(assetDir)

	w := newDirectSubtitleWorker(t, r, map[string]string{"films": "local"})
	w.Media = func(uri string) (store.Store, error) {
		if uri == "films" {
			return films, nil
		}
		return storetest.Open(uri)
	}
	w.Sources.Made = "file://" + assetDir
	// Replace Posix check via direct field: ensure Media returns *store.Posix when
	// testing automatic eager disk peak claim, or queue a Play-asked scan.
	r.exec(t, `INSERT INTO peak_scans (id) VALUES ($1::uuid)`, readingID)

	passKey := subtitles.PassKey(src)
	imgKey := subtitles.ImagesKey(src)
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: passKey, Kind: "track", Item: itemID, Source: src.ID, Index: 2, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: imgKey, Kind: "images", Item: itemID, Source: src.ID, Index: 0, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}

	claimed, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok {
		t.Fatalf("claimProactiveSubtitle: ok=%v err=%v", ok, err)
	}
	if claimed.peer == nil {
		t.Fatal("expected complementary speculative job to be coalesced as peer")
	}

	w.runSubtitle(ctx, ctx, claimed)

	if got := films.opens.Load(); got != 1 {
		t.Fatalf("expected 1 single store.Open across text + images + peak, got %d", got)
	}
	if got := films.bytes.Load(); got != src.Size {
		t.Fatalf("expected exactly %d bytes read (1.00x), got %d", src.Size, got)
	}

	for _, k := range []string{passKey, imgKey} {
		var state string
		if err := r.pool.QueryRow(ctx, `SELECT state FROM subtitle_jobs WHERE key = $1`, k).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state != "done" {
			t.Fatalf("job %s state = %q, want done", k, state)
		}
	}
	var subWM, imgWM *string
	if err := r.pool.QueryRow(ctx, `SELECT subtitles_prepared_etag, images_prepared_etag FROM media_sources WHERE id = $1::uuid`, src.ID).Scan(&subWM, &imgWM); err != nil {
		t.Fatal(err)
	}
	if subWM == nil || *subWM != src.ETag || imgWM == nil || *imgWM != src.ETag {
		t.Fatalf("expected both watermarks set to %q, got sub=%v img=%v", src.ETag, subWM, imgWM)
	}
	var peakExact bool
	if err := r.pool.QueryRow(ctx, `SELECT peak_exact FROM readings WHERE id = $1::uuid`, readingID).Scan(&peakExact); err != nil {
		t.Fatal(err)
	}
	if !peakExact {
		t.Fatal("expected piggybacked peak scan to promote reading to peak_exact=true")
	}
	for _, idx := range subtitles.TextTracks(src) {
		if _, found, err := subtitles.Read(ctx, assets, subtitles.Key(src, idx)); err != nil || !found {
			t.Fatalf("text track %d missing: found=%v err=%v", idx, found, err)
		}
	}
	for _, idx := range subtitles.ImageTracks(src) {
		if _, err := assets.Stat(ctx, subtitles.ImageKey(src, idx)); err != nil {
			t.Fatalf("image track %d missing: %v", idx, err)
		}
	}
}

func TestCoalescedProactiveDoesNotYieldWhenEitherPromoted(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, map[string]string{"films": "local"})
	srcID := uuid.NewString()
	passKey := "subtitles/" + srcID + "/abc/text"
	imgKey := "subtitles/" + srcID + "/abc/images"

	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: passKey, Kind: "track", Item: "i", Source: srcID, Index: 2, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: imgKey, Kind: "images", Item: "i", Source: srcID, Index: 0, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || claimed.peer == nil {
		t.Fatalf("expected coalesced claim, got ok=%v peer=%v err=%v", ok, claimed.peer, err)
	}

	// Simulate active viewer subtitle work; both speculative -> must yield.
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: "subtitles/" + uuid.NewString() + "/v/text", Kind: "track", Item: "i2", Source: "s2", Index: 2, Priority: SubtitlePriorityViewer, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	if !w.shouldYieldProactiveCluster(ctx, claimed) {
		t.Fatal("expected speculative coalesced pair to yield to viewer subtitle work")
	}

	// Promote only the peer job to priority 0; pair must NOT yield.
	r.exec(t, `UPDATE subtitle_jobs SET priority = 0 WHERE key = $1`, claimed.peer.Key)
	if w.shouldYieldProactiveCluster(ctx, claimed) {
		t.Fatal("coalesced pair must not yield once either job is promoted to viewer priority 0")
	}
}

func TestViewerSubtitleClaimDoesNotAttachSpeculativePeer(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, map[string]string{"films": "local"})
	srcID := uuid.NewString()
	passKey := "subtitles/" + srcID + "/abc/text"
	imgKey := "subtitles/" + srcID + "/abc/images"

	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: passKey, Kind: "track", Item: "i", Source: srcID, Index: 2, Priority: SubtitlePriorityViewer, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: imgKey, Kind: "images", Item: "i", Source: srcID, Index: 0, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}

	claimed, ok, err := w.claimSubtitle(ctx, "viewer", "")
	if err != nil || !ok {
		t.Fatalf("claimSubtitle(viewer): ok=%v err=%v", ok, err)
	}
	if claimed.Key != passKey || claimed.peer != nil {
		t.Fatalf("viewer claim must not attach speculative peer, got key=%s peer=%v", claimed.Key, claimed.peer)
	}
}

func TestClaimProactiveSubtitleConcurrentNoDeadlock(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w1 := newDirectSubtitleWorker(t, r, map[string]string{"films": "local"})
	w2 := newDirectSubtitleWorker(t, r, map[string]string{"films": "local"})

	for round := range 20 {
		srcID := uuid.NewString()
		passKey := "subtitles/" + srcID + "/v/text"
		imgKey := "subtitles/" + srcID + "/v/images"
		if round%2 == 0 {
			if err := enqueueJob(ctx, r.pool, subtitleJob{Key: passKey, Kind: "track", Item: "i", Source: srcID, Index: 2, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
				t.Fatal(err)
			}
			if err := enqueueJob(ctx, r.pool, subtitleJob{Key: imgKey, Kind: "images", Item: "i", Source: srcID, Index: 0, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := enqueueJob(ctx, r.pool, subtitleJob{Key: imgKey, Kind: "images", Item: "i", Source: srcID, Index: 0, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
				t.Fatal(err)
			}
			if err := enqueueJob(ctx, r.pool, subtitleJob{Key: passKey, Kind: "track", Item: "i", Source: srcID, Index: 2, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
				t.Fatal(err)
			}
		}

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Go(func() {
			<-start
			_, _, errs[0] = w1.claimProactiveSubtitle(ctx, "")
		})
		wg.Go(func() {
			<-start
			_, _, errs[1] = w2.claimProactiveSubtitle(ctx, "")
		})
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d worker %d claim failed: %v", round, i, err)
			}
		}
		// Clean up so next round sees only its pair.
		r.exec(t, `DELETE FROM subtitle_jobs WHERE source_id = $1`, srcID)
	}
}

func TestExtractSharedTrackChecksPeerLease(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	src, itemID, _, assetDir, filmDir := insertCoalescedFixture(t, r)
	films := store.NewPosix(filmDir)
	w := newDirectSubtitleWorker(t, r, map[string]string{"films": "local"})
	w.Media = func(uri string) (store.Store, error) {
		if uri == "films" {
			return films, nil
		}
		return storetest.Open(uri)
	}
	w.Sources.Made = "file://" + assetDir

	passKey := subtitles.PassKey(src)
	imgKey := subtitles.ImagesKey(src)
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: passKey, Kind: "track", Item: itemID, Source: src.ID, Index: 2, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: imgKey, Kind: "images", Item: itemID, Source: src.ID, Index: 0, Priority: SubtitlePriorityProactive, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || claimed.peer == nil {
		t.Fatalf("expected coalesced claim, got ok=%v peer=%v err=%v", ok, claimed.peer, err)
	}
	// Reassign the image job's lease to another worker before running.
	r.exec(t, `UPDATE subtitle_jobs SET worker = 'other-worker' WHERE key = $1`, imgKey)

	_, err1, _, err2 := w.extractSharedTrack(ctx, claimed, *claimed.peer, w.Log)
	var textErr, imgErr error
	if claimed.Kind == "images" {
		imgErr, textErr = err1, err2
	} else {
		textErr, imgErr = err1, err2
	}
	if textErr != nil {
		t.Fatalf("primary text job with valid lease must succeed, got %v", textErr)
	}
	if imgErr == nil || !strings.Contains(imgErr.Error(), "lease") {
		t.Fatalf("image job with stolen lease must fail lease check, got %v", imgErr)
	}
	if _, statErr := store.NewPosix(assetDir).Stat(ctx, subtitles.ImageKey(src, 3)); statErr == nil {
		t.Fatal("stolen image lease must not have written image asset")
	}
}
