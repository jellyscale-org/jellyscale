//go:build integration

package subtitles

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/library"
	"jellyscale/internal/library/librarytest/storetest"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

func TestMain(m *testing.M) {
	code := m.Run()
	if cachedMultiWindowDir != "" {
		_ = os.RemoveAll(cachedMultiWindowDir)
	}
	if filmCacheDir != "" {
		_ = os.RemoveAll(filmCacheDir)
	}
	os.Exit(code)
}

// countingFilmStore wraps a real store.Store to measure exact bytes read and
// Open/ReadRange call counts without modifying production code.
type countingFilmStore struct {
	store.Store
	opens      atomic.Int64
	rangeCalls atomic.Int64
	bytesRead  atomic.Int64
}

func (c *countingFilmStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	c.opens.Add(1)
	rc, obj, err := c.Store.Open(ctx, key, from, version)
	if err != nil {
		return nil, obj, err
	}
	return &countingBody{ReadCloser: rc, total: &c.bytesRead}, obj, nil
}

func (c *countingFilmStore) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	c.rangeCalls.Add(1)
	data, err := c.Store.ReadRange(ctx, key, from, length, version)
	if err == nil {
		c.bytesRead.Add(int64(len(data)))
	}
	return data, err
}

type countingBody struct {
	io.ReadCloser
	total *atomic.Int64
}

func (b *countingBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.total.Add(int64(n))
	return n, err
}

func runFFmpegFixture(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("ffmpeg", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v: %v\n%s", args, err, out)
	}
}

// End-to-end verification against real ffmpeg-muxed Matroska files for PGS
// (single and PGSAdded incremental multi-object), VobSub (with CodecPrivate
// palette and BlockGroup), and DVB (encoded by ffmpeg's dvbsub encoder).
func TestBitmapExtractFromRealFFmpegMKVAllCodecs(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()

	t.Run("PGS and PGSAdded incremental multi-object", func(t *testing.T) {
		dir := t.TempDir()
		supSingle := filepath.Join(dir, "single.sup")
		supAdded := filepath.Join(dir, "added.sup")
		c1 := testenv.Cue{Start: 2, End: 5, X: 200, Y: 100, W: 160, H: 40}
		c2 := testenv.Cue{Start: 4, End: 8, X: 200, Y: 800, W: 180, H: 44}
		if err := os.WriteFile(supSingle, testenv.PGS(1920, 1080, c1), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(supAdded, testenv.PGSAdded(1920, 1080, c1, c2, 8), 0o644); err != nil {
			t.Fatal(err)
		}
		filmPath := filepath.Join(dir, "film.mkv")
		runFFmpegFixture(t, "-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", "color=c=black:size=320x180:rate=24:duration=10",
			"-i", supSingle, "-i", supAdded,
			"-map", "0:v", "-map", "1:s", "-map", "2:s",
			"-c:v", "libx264", "-preset", "ultrafast", "-c:s", "copy",
			filmPath,
		)

		films := store.NewPosix(dir)
		assets := store.NewPosix(t.TempDir())
		obj, err := films.Stat(ctx, "film.mkv")
		if err != nil {
			t.Fatal(err)
		}
		cues, err := library.ReadImageCuesVersion(ctx, films, obj.Key, obj.Size, obj.ETag)
		if err != nil {
			t.Fatalf("ReadImageCuesVersion: %v", err)
		}
		src := media.Source{
			ID: "pgs-test", Key: obj.Key, Size: obj.Size, ETag: obj.ETag,
			Streams: []media.MediaStream{
				{Index: 0, Type: "Video", Width: 320, Height: 180},
				{Index: 1, Type: "Subtitle", Codec: "PGSSUB", IsImageSubtitleStream: media.Ptr(true)},
				{Index: 2, Type: "Subtitle", Codec: "PGSSUB", IsImageSubtitleStream: media.Ptr(true)},
			},
		}

		// Track 1: single cue at [2000, 5000).
		w1, err := DecodeImageTrack(ctx, films, assets, src, cues, 1, 0, 0, ImageTrackOptions{LengthMs: 10_000})
		if err != nil {
			t.Fatalf("DecodeImageTrack(1): %v", err)
		}
		if len(w1.Cues) != 1 || w1.Canvas.Width != 1920 || w1.Canvas.Height != 1080 {
			t.Fatalf("track 1: cues=%d canvas=%+v", len(w1.Cues), w1.Canvas)
		}
		if got := w1.Cues[0]; got.StartMs < 1900 || got.StartMs > 2100 || got.EndMs < 4900 || got.EndMs > 5100 || len(got.Objects) != 1 {
			t.Errorf("track 1 cue 0 = [%d, %d) objs=%d", got.StartMs, got.EndMs, len(got.Objects))
		}

		// Track 2: PGSAdded -> first cue [2s, 4s) with 1 obj, second cue [4s, 8s) with 2 objs!
		w2, err := DecodeImageTrack(ctx, films, assets, src, cues, 2, 0, 0, ImageTrackOptions{LengthMs: 10_000})
		if err != nil {
			t.Fatalf("DecodeImageTrack(2): %v", err)
		}
		if len(w2.Cues) != 2 || len(w2.Cues[0].Objects) != 1 || len(w2.Cues[1].Objects) != 2 {
			t.Fatalf("track 2 PGSAdded cues = %+v, want 2 cues with [1, 2] objects", w2.Cues)
		}
		pack, mCues, err := BuildBitmapWindow(w2.Cues, 0)
		if err != nil {
			t.Fatalf("BuildBitmapWindow: %v", err)
		}
		manifest := BuildBitmapManifest(w2.Canvas, 10_000, w2.Forced, []int{0}, true, mCues)
		assertPacksDecodeCleanly(t, manifest, map[int][]byte{0: pack})

		// Verify Write/Read asset persistence round-trip.
		if err := WriteBitmapWindow(ctx, assets, src, 2, 0, pack); err != nil {
			t.Fatalf("WriteBitmapWindow: %v", err)
		}
		if err := WriteBitmapManifest(ctx, assets, src, 2, manifest); err != nil {
			t.Fatalf("WriteBitmapManifest: %v", err)
		}
		loaded, ok, err := ReadBitmapManifest(ctx, assets, BitmapManifestKey(src, 2))
		if err != nil || !ok || len(loaded.Cues) != 2 {
			t.Fatalf("ReadBitmapManifest = ok:%v err:%v cues:%d", ok, err, len(loaded.Cues))
		}
	})

	t.Run("VobSub with CodecPrivate and BlockGroup", func(t *testing.T) {
		dir := t.TempDir()
		cue := testenv.Cue{Start: 2, End: 5, X: 120, Y: 320, W: 160, H: 40}
		idx, sub := testenv.VobSub(720, 480, cue)
		idxPath := filepath.Join(dir, "sub.idx")
		subPath := filepath.Join(dir, "sub.sub")
		if err := os.WriteFile(idxPath, idx, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(subPath, sub, 0o644); err != nil {
			t.Fatal(err)
		}
		filmPath := filepath.Join(dir, "vobsub.mkv")
		runFFmpegFixture(t, "-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", "color=c=black:size=320x180:rate=24:duration=10",
			"-i", idxPath,
			"-map", "0:v", "-map", "1:s",
			"-c:v", "libx264", "-preset", "ultrafast", "-c:s", "copy",
			filmPath,
		)

		films := store.NewPosix(dir)
		assets := store.NewPosix(t.TempDir())
		obj, err := films.Stat(ctx, "vobsub.mkv")
		if err != nil {
			t.Fatal(err)
		}
		cues, err := library.ReadImageCuesVersion(ctx, films, obj.Key, obj.Size, obj.ETag)
		if err != nil {
			t.Fatalf("ReadImageCuesVersion: %v", err)
		}
		src := media.Source{
			ID: "vobsub-test", Key: obj.Key, Size: obj.Size, ETag: obj.ETag,
			Streams: []media.MediaStream{
				{Index: 0, Type: "Video", Width: 320, Height: 180},
				{Index: 1, Type: "Subtitle", Codec: "DVDSUB", IsImageSubtitleStream: media.Ptr(true)},
			},
		}
		w, err := DecodeImageTrack(ctx, films, assets, src, cues, 1, 0, 0, ImageTrackOptions{LengthMs: 10_000})
		if err != nil {
			t.Fatalf("DecodeImageTrack(vobsub): %v", err)
		}
		if len(w.Cues) != 1 || w.Canvas.Width != 720 || w.Canvas.Height != 480 {
			t.Fatalf("vobsub decoded cues=%d canvas=%+v", len(w.Cues), w.Canvas)
		}
		got := w.Cues[0]
		if len(got.Objects) != 1 || got.Objects[0].X != 120 || got.Objects[0].Y != 320 ||
			got.Objects[0].Image.Bounds().Dx() != 160 || got.Objects[0].Image.Bounds().Dy() != 40 {
			t.Errorf("vobsub obj = pos(%d,%d) size(%dx%d), want (120,320) 160x40",
				got.Objects[0].X, got.Objects[0].Y, got.Objects[0].Image.Bounds().Dx(), got.Objects[0].Image.Bounds().Dy())
		}
		pack, mCues, err := BuildBitmapWindow(w.Cues, 0)
		if err != nil {
			t.Fatal(err)
		}
		assertPacksDecodeCleanly(t, BuildBitmapManifest(w.Canvas, 10_000, w.Forced, []int{0}, true, mCues), map[int][]byte{0: pack})
	})

	t.Run("DVB encoded by ffmpeg", func(t *testing.T) {
		dir := t.TempDir()
		supPath := filepath.Join(dir, "src.sup")
		cue := testenv.Cue{Start: 2, End: 5, X: 100, Y: 300, W: 160, H: 40}
		if err := os.WriteFile(supPath, testenv.PGS(720, 576, cue), 0o644); err != nil {
			t.Fatal(err)
		}
		filmPath := filepath.Join(dir, "dvb.mkv")
		runFFmpegFixture(t, "-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", "color=c=black:size=320x180:rate=24:duration=10",
			"-fix_sub_duration", "-i", supPath,
			"-map", "0:v", "-map", "1:s",
			"-c:v", "libx264", "-preset", "ultrafast", "-c:s", "dvbsub",
			filmPath,
		)

		films := store.NewPosix(dir)
		assets := store.NewPosix(t.TempDir())
		obj, err := films.Stat(ctx, "dvb.mkv")
		if err != nil {
			t.Fatal(err)
		}
		cues, err := library.ReadImageCuesVersion(ctx, films, obj.Key, obj.Size, obj.ETag)
		if err != nil {
			t.Fatalf("ReadImageCuesVersion: %v", err)
		}
		src := media.Source{
			ID: "dvb-test", Key: obj.Key, Size: obj.Size, ETag: obj.ETag,
			Streams: []media.MediaStream{
				{Index: 0, Type: "Video", Width: 320, Height: 180},
				{Index: 1, Type: "Subtitle", Codec: "DVBSUB", IsImageSubtitleStream: media.Ptr(true)},
			},
		}
		w, err := DecodeImageTrack(ctx, films, assets, src, cues, 1, 0, 0, ImageTrackOptions{LengthMs: 10_000})
		if err != nil {
			t.Fatalf("DecodeImageTrack(dvb): %v", err)
		}
		if len(w.Cues) == 0 || len(w.Cues[0].Objects) == 0 {
			t.Fatalf("dvb decoded %d cues, want >= 1 visible cue", len(w.Cues))
		}
		pack, mCues, err := BuildBitmapWindow(w.Cues, 0)
		if err != nil {
			t.Fatal(err)
		}
		assertPacksDecodeCleanly(t, BuildBitmapManifest(w.Canvas, 10_000, w.Forced, []int{0}, true, mCues), map[int][]byte{0: pack})
	})
}

// A film without a Matroska Cues index (here an MPEG-TS with two image subtitle
// tracks) runs whole-file FillImages extraction ONCE across all its image tracks
// and serves both tracks and both bitmap + OCR consumers with zero second read
// of the source film.
func TestCueLessFallbackReadsWholeFileOnceAcrossMultipleTracksAndConsumers(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	dir := t.TempDir()

	sup1 := filepath.Join(dir, "t1.sup")
	sup2 := filepath.Join(dir, "t2.sup")
	if err := os.WriteFile(sup1, testenv.PGS(720, 576, testenv.Cue{Start: 1, End: 4, X: 80, Y: 80, W: 140, H: 36}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sup2, testenv.PGS(720, 576, testenv.Cue{Start: 2, End: 6, X: 80, Y: 440, W: 160, H: 40}), 0o644); err != nil {
		t.Fatal(err)
	}
	tsPath := filepath.Join(dir, "broadcast.ts")
	runFFmpegFixture(t, "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=black:size=320x180:rate=24:duration=10",
		"-f", "lavfi", "-i", "anoisesrc=d=10:c=white:r=48000:a=0.5",
		"-fix_sub_duration", "-i", sup1,
		"-fix_sub_duration", "-i", sup2,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-map", "3:s",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-c:a", "mp2", "-b:a", "384k",
		"-c:s:0", "dvbsub", "-c:s:1", "dvbsub",
		"-f", "mpegts", tsPath,
	)

	baseFilms := store.NewPosix(dir)
	films := &countingFilmStore{Store: baseFilms}
	assets := store.NewPosix(t.TempDir())
	obj, err := baseFilms.Stat(ctx, "broadcast.ts")
	if err != nil {
		t.Fatal(err)
	}
	src := media.Source{
		ID: "ts-cueless", Key: obj.Key, Size: obj.Size, ETag: obj.ETag,
		Streams: []media.MediaStream{
			{Index: 0, Type: "Video", Width: 320, Height: 180},
			{Index: 1, Type: "Audio"},
			{Index: 2, Type: "Subtitle", Codec: "DVBSUB", IsImageSubtitleStream: media.Ptr(true)},
			{Index: 3, Type: "Subtitle", Codec: "DVBSUB", IsImageSubtitleStream: media.Ptr(true)},
		},
	}

	// Single-flight coordinator mirroring the cluster's images job: runs FillImages
	// at most once per source across all image tracks and supports an optional
	// barrier to force deterministic concurrent overlap.
	type imagesCoordinator struct {
		mu            sync.Mutex
		inFlight      chan struct{}
		err           error
		calls         atomic.Int64
		leaderStarted chan struct{}
		releaseLeader chan struct{}
		followerWait  chan struct{}
	}
	runEnsure := func(coord *imagesCoordinator, fStore, aStore store.Store) func(context.Context, media.Source) error {
		return func(ctx context.Context, s media.Source) error {
			coord.mu.Lock()
			if done := coord.inFlight; done != nil {
				coord.mu.Unlock()
				if coord.followerWait != nil {
					close(coord.followerWait)
				}
				select {
				case <-done:
					return coord.err
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			done := make(chan struct{})
			coord.inFlight = done
			coord.mu.Unlock()

			defer func() {
				coord.mu.Lock()
				coord.inFlight = nil
				coord.mu.Unlock()
				close(done)
			}()
			if coord.leaderStarted != nil {
				close(coord.leaderStarted)
			}
			if coord.releaseLeader != nil {
				<-coord.releaseLeader
			}
			coord.calls.Add(1)
			_, err := FillImages(ctx, s, fStore, aStore, time.Minute, slog.New(slog.DiscardHandler))
			coord.err = err
			return err
		}
	}

	coord := &imagesCoordinator{}
	opts := ImageTrackOptions{
		LengthMs:     10_000,
		Logger:       slog.New(slog.DiscardHandler),
		EnsureImages: runEnsure(coord, films, assets),
	}

	// Pass empty non-nil ImageCues{} (as recorded by the scanner for cue-less containers).
	noCues := library.ImageCues{}

	// Consumer 1 (bitmap delivery on track 2): triggers FillImages ONCE via EnsureImages.
	w1, err := DecodeImageTrack(ctx, films, assets, src, noCues, 2, 0, 0, opts)
	if err != nil {
		t.Fatalf("DecodeImageTrack(track 2): %v", err)
	}
	if len(w1.Cues) == 0 {
		t.Fatalf("track 2 decoded 0 cues")
	}
	if coord.calls.Load() != 1 {
		t.Fatalf("FillImages ran %d times after track 2, want 1", coord.calls.Load())
	}
	bytesAfterFirst := films.bytesRead.Load()
	opensAfterFirst := films.opens.Load()

	// Consumer 2 (bitmap delivery on track 3) AND Consumer 3 (OCR on both tracks):
	// MUST reuse already-stored ImageKey assets even with EnsureImages == nil,
	// reading 0 bytes from films!
	storedOnlyOpts := ImageTrackOptions{LengthMs: 10_000, Logger: slog.New(slog.DiscardHandler)}
	w2, err := DecodeImageTrack(ctx, films, assets, src, noCues, 3, 0, 0, storedOnlyOpts)
	if err != nil {
		t.Fatalf("DecodeImageTrack(track 3): %v", err)
	}
	if len(w2.Cues) == 0 {
		t.Fatalf("track 3 decoded 0 cues")
	}
	for _, idx := range []int{2, 3} {
		wOCR, err := DecodeImageTrack(ctx, films, assets, src, noCues, idx, 0, 0, storedOnlyOpts)
		if err != nil {
			t.Fatalf("OCR DecodeImageTrack(%d): %v", idx, err)
		}
		if len(wOCR.Cues) == 0 || len(wOCR.Cues[0].Objects) == 0 {
			t.Fatalf("OCR track %d decoded no objects", idx)
		}
		pgm := palettedToPGM(wOCR.Cues[0].Objects[0].Image)
		if !bytes.HasPrefix(pgm, []byte("P5\n")) {
			t.Errorf("OCR track %d did not produce valid PGM", idx)
		}
	}
	if coord.calls.Load() != 1 {
		t.Errorf("FillImages ran %d times across all consumers, want 1", coord.calls.Load())
	}
	if films.bytesRead.Load() != bytesAfterFirst || films.opens.Load() != opensAfterFirst {
		t.Errorf("subsequent consumers read %d extra bytes (%d extra opens) from films; want 0",
			films.bytesRead.Load()-bytesAfterFirst, films.opens.Load()-opensAfterFirst)
	}

	// Deterministic concurrent cold fallback: hold leader until follower is waiting
	// on the same in-flight images job, then release and verify exactly 1 FillImages pass.
	freshAssets := store.NewPosix(t.TempDir())
	freshFilms := &countingFilmStore{Store: baseFilms}
	concurrentCoord := &imagesCoordinator{
		leaderStarted: make(chan struct{}),
		releaseLeader: make(chan struct{}),
		followerWait:  make(chan struct{}),
	}
	concurrentOpts := ImageTrackOptions{
		LengthMs:     10_000,
		EnsureImages: runEnsure(concurrentCoord, freshFilms, freshAssets),
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errs[0] = OpenImageTrack(ctx, freshFilms, freshAssets, src, noCues, 2, concurrentOpts)
	}()
	select {
	case <-concurrentCoord.leaderStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for leader to start EnsureImages")
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, errs[1] = OpenImageTrack(ctx, freshFilms, freshAssets, src, noCues, 3, concurrentOpts)
	}()
	select {
	case <-concurrentCoord.followerWait:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for follower to join in-flight EnsureImages")
	}
	close(concurrentCoord.releaseLeader)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("concurrent OpenImageTrack(%d): %v", i+2, err)
		}
	}
	if concurrentCoord.calls.Load() != 1 {
		t.Fatalf("concurrent cold fallback ran FillImages %d times, want 1", concurrentCoord.calls.Load())
	}
	t.Logf("cue-less TS (%d B): single-pass=%d B (%d opens), concurrent-2-tracks=%d B (%d opens)",
		obj.Size, bytesAfterFirst, opensAfterFirst, freshFilms.bytesRead.Load(), freshFilms.opens.Load())
	if got := freshFilms.bytesRead.Load(); got > bytesAfterFirst+(64<<10) {
		t.Errorf("concurrent cold fallback read %d bytes (single FillImages baseline %d), indicating duplicate whole-file reads", got, bytesAfterFirst)
	}
	if got := freshFilms.opens.Load(); got > opensAfterFirst {
		t.Errorf("concurrent cold fallback made %d opens (single FillImages baseline %d)", got, opensAfterFirst)
	}
}

// Cached multi-window MKV fixture (built once per test binary) for measuring
// real first-window extraction cost on Posix and counted ranged reads.
var (
	cachedMultiWindowOnce sync.Once
	cachedMultiWindowDir  string
	cachedMultiWindowErr  error
)

func multiWindowMKVFixture(t *testing.T) (dir string, size int64) {
	t.Helper()
	cachedMultiWindowOnce.Do(func() {
		dir, err := os.MkdirTemp("", "multiwin-mkv-")
		if err != nil {
			cachedMultiWindowErr = err
			return
		}
		cachedMultiWindowDir = dir
		// 12 minutes (3 five-minute windows) with 6 cues spread across windows 0, 1, and 2,
		// and white-noise FLAC audio so the MKV is ~40+ MiB (well above 64 KiB head/coalesce).
		cues := []testenv.Cue{
			{Start: 5, End: 9, X: 200, Y: 900, W: 240, H: 48},
			{Start: 120, End: 124, X: 200, Y: 900, W: 240, H: 48},
			{Start: 310, End: 314, X: 200, Y: 900, W: 240, H: 48},
			{Start: 480, End: 484, X: 200, Y: 900, W: 240, H: 48},
			{Start: 620, End: 624, X: 200, Y: 900, W: 240, H: 48},
			{Start: 700, End: 704, X: 200, Y: 900, W: 240, H: 48},
		}
		supPath := filepath.Join(dir, "track.sup")
		if err := os.WriteFile(supPath, testenv.PGS(1920, 1080, cues...), 0o644); err != nil {
			cachedMultiWindowErr = err
			return
		}
		filmPath := filepath.Join(dir, "film.mkv")
		cmd := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", "color=c=black:size=320x180:rate=24:duration=720",
			"-f", "lavfi", "-i", "anoisesrc=d=720:c=white:r=48000:a=0.5",
			"-i", supPath,
			"-map", "0:v", "-map", "1:a", "-map", "2:s",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "48",
			"-c:a", "flac", "-c:s", "copy",
			filmPath,
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			cachedMultiWindowErr = fmt.Errorf("ffmpeg: %w: %s", err, out)
			return
		}
	})
	if cachedMultiWindowErr != nil {
		t.Fatalf("building multi-window fixture: %v", cachedMultiWindowErr)
	}
	info, err := os.Stat(filepath.Join(cachedMultiWindowDir, "film.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	return cachedMultiWindowDir, info.Size()
}

func TestFirstWindowReadsOnlyWindow0OnRealFFmpegMKVPosixAndCountingStore(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	dir, size := multiWindowMKVFixture(t)

	posix := store.NewPosix(dir)
	obj, err := posix.Stat(ctx, "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	cues, err := library.ReadImageCuesVersion(ctx, posix, obj.Key, obj.Size, obj.ETag)
	if err != nil {
		t.Fatalf("ReadImageCuesVersion: %v", err)
	}
	src := media.Source{
		ID: "multiwin", Key: obj.Key, Size: obj.Size, ETag: obj.ETag,
		Streams: []media.MediaStream{
			{Index: 0, Type: "Video", Width: 320, Height: 180},
			{Index: 1, Type: "Audio"},
			{Index: 2, Type: "Subtitle", Codec: "PGSSUB", IsImageSubtitleStream: media.Ptr(true)},
		},
	}

	// 1. Direct Posix (uses Posix.ReadRanges single-Open pread path).
	wPosix, err := DecodeImageTrack(ctx, posix, nil, src, cues, 2, 0, BitmapWindowMs, ImageTrackOptions{LengthMs: 720_000})
	if err != nil {
		t.Fatalf("Posix DecodeImageTrack(w0): %v", err)
	}
	if len(wPosix.Cues) != 2 {
		t.Fatalf("Posix window 0 decoded %d cues, want 2", len(wPosix.Cues))
	}

	// 2. Counted ranged store (measures exact bytes read and ReadRange calls for window 0).
	counted := &countingFilmStore{Store: posix}
	wCounted, err := DecodeImageTrack(ctx, counted, nil, src, cues, 2, 0, BitmapWindowMs, ImageTrackOptions{LengthMs: 720_000})
	if err != nil {
		t.Fatalf("counted DecodeImageTrack(w0): %v", err)
	}
	if len(wCounted.Cues) != 2 {
		t.Fatalf("counted window 0 decoded %d cues, want 2", len(wCounted.Cues))
	}
	pct := float64(counted.bytesRead.Load()) * 100.0 / float64(size)
	t.Logf("Real FFmpeg 12-min MKV (%.2f MiB): window-0 bytes=%d (%.3f%% of file), ReadRange calls=%d, Open calls=%d",
		float64(size)/(1<<20), counted.bytesRead.Load(), pct, counted.rangeCalls.Load(), counted.opens.Load())
	if counted.opens.Load() != 0 {
		t.Errorf("window 0 made %d Open calls, want 0", counted.opens.Load())
	}
	if counted.bytesRead.Load() >= size/10 {
		t.Errorf("window 0 read %d bytes (%.2f%% of %d-byte file), want << 10%%", counted.bytesRead.Load(), pct, size)
	}
}

func openS3Targets(t *testing.T) map[string]store.Store {
	t.Helper()
	stores := map[string]store.Store{}
	for _, entry := range testenv.S3(t) {
		name, uri, _ := strings.Cut(entry, "=")
		if uri == "" {
			continue
		}
		parsed, err := url.Parse(uri)
		if err != nil {
			t.Fatal(err)
		}
		query := parsed.Query()
		t.Setenv("JELLYSCALE_S3_ACCESS_KEY", query.Get("key"))
		t.Setenv("JELLYSCALE_S3_SECRET_KEY", query.Get("secret"))
		query.Del("key")
		query.Del("secret")
		parsed.RawQuery = query.Encode()
		parsed.Path = "/bitmap-cues-" + uuid.NewString()
		opened, err := storetest.Open(parsed.String())
		if err != nil {
			t.Fatal(err)
		}
		stores[name] = opened
	}
	return stores
}

// First-window bitmap extraction against real SeaweedFS and Garage object stores
// reads only window 0's blocks via 8-way concurrent ReadRange (<< 1% of the file).
func TestFirstWindowReadsOnlyWindow0OnS3(t *testing.T) {
	testenv.FFmpeg(t)
	ctx := context.Background()
	dir, size := multiWindowMKVFixture(t)
	targets := openS3Targets(t)

	for name, s3 := range targets {
		t.Run(name, func(t *testing.T) {
			f, err := os.Open(filepath.Join(dir, "film.mkv"))
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err := s3.Put(ctx, "film.mkv", f); err != nil {
				t.Fatalf("Put film.mkv to %s: %v", name, err)
			}
			t.Cleanup(func() { _ = s3.Delete(context.Background(), "film.mkv") })

			obj, err := s3.Stat(ctx, "film.mkv")
			if err != nil {
				t.Fatal(err)
			}
			cues, err := library.ReadImageCuesVersion(ctx, s3, obj.Key, obj.Size, obj.ETag)
			if err != nil {
				t.Fatalf("ReadImageCuesVersion(%s): %v", name, err)
			}
			src := media.Source{
				ID: "multiwin-s3-" + name, Key: obj.Key, Size: obj.Size, ETag: obj.ETag,
				Streams: []media.MediaStream{
					{Index: 0, Type: "Video", Width: 320, Height: 180},
					{Index: 1, Type: "Audio"},
					{Index: 2, Type: "Subtitle", Codec: "PGSSUB", IsImageSubtitleStream: media.Ptr(true)},
				},
			}

			counted := &countingFilmStore{Store: s3}
			t0 := time.Now()
			w0, err := DecodeImageTrack(ctx, counted, nil, src, cues, 2, 0, BitmapWindowMs, ImageTrackOptions{LengthMs: 720_000})
			if err != nil {
				t.Fatalf("DecodeImageTrack(%s): %v", name, err)
			}
			pack0, mCues, err := BuildBitmapWindow(w0.Cues, 0)
			if err != nil {
				t.Fatalf("BuildBitmapWindow(%s): %v", name, err)
			}
			wall := time.Since(t0)

			if len(w0.Cues) != 2 {
				t.Fatalf("%s window 0 decoded %d cues, want 2", name, len(w0.Cues))
			}
			pct := float64(counted.bytesRead.Load()) * 100.0 / float64(size)
			t.Logf("S3 %s 12-min MKV (%.2f MiB): window-0 bytes=%d (%.3f%% of file), ReadRange calls=%d, Open calls=%d, wall=%s, pack0=%d B",
				name, float64(size)/(1<<20), counted.bytesRead.Load(), pct, counted.rangeCalls.Load(), counted.opens.Load(), wall, len(pack0))
			if counted.opens.Load() != 0 {
				t.Errorf("%s window 0 made %d Open calls, want 0", name, counted.opens.Load())
			}
			if counted.bytesRead.Load() >= size/10 {
				t.Errorf("%s window 0 read %d bytes (%.2f%% of %d-byte file), want << 10%%", name, counted.bytesRead.Load(), pct, size)
			}
			assertPacksDecodeCleanly(t, BuildBitmapManifest(w0.Canvas, 720_000, w0.Forced, []int{0}, false, mCues), map[int][]byte{0: pack0})
		})
	}
}
