//go:build integration

package subtitles

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

type sharedCountingStore struct {
	store.Store
	opens     atomic.Int64
	bytesRead atomic.Int64
	failAfter atomic.Int64 // >0 triggers ErrFailed once bytesRead exceeds this threshold
}

func (s *sharedCountingStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	rc, obj, err := s.Store.Open(ctx, key, from, version)
	if err != nil {
		return nil, obj, err
	}
	s.opens.Add(1)
	return &sharedCountingBody{ReadCloser: rc, parent: s}, obj, nil
}

type sharedCountingBody struct {
	io.ReadCloser
	parent *sharedCountingStore
}

func (b *sharedCountingBody) Read(p []byte) (int, error) {
	if limit := b.parent.failAfter.Load(); limit > 0 && b.parent.bytesRead.Load() >= limit {
		return 0, store.ErrFailed
	}
	n, err := b.ReadCloser.Read(p)
	b.parent.bytesRead.Add(int64(n))
	return n, err
}

type failPutStore struct {
	store.Store
	suffix string
}

func (s *failPutStore) Put(ctx context.Context, key string, body io.Reader) error {
	if strings.HasSuffix(key, s.suffix) {
		return errors.New("asset write refused")
	}
	return s.Store.Put(ctx, key, body)
}

func wrapToolCounts(t *testing.T) (probes, ffmpegs func() int, reset func()) {
	t.Helper()
	realProbe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatal(err)
	}
	realFFmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	probeLog := filepath.Join(dir, "ffprobe.log")
	ffmpegLog := filepath.Join(dir, "ffmpeg.log")
	if err := os.WriteFile(filepath.Join(dir, "ffprobe"), []byte(fmt.Sprintf("#!/bin/sh\necho x >>%q\nexec %q \"$@\"\n", probeLog, realProbe)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(fmt.Sprintf("#!/bin/sh\necho x >>%q\nexec %q \"$@\"\n", ffmpegLog, realFFmpeg)), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	count := func(p string) int {
		b, _ := os.ReadFile(p)
		return strings.Count(string(b), "x")
	}
	return func() int { return count(probeLog) }, func() int { return count(ffmpegLog) }, func() {
		_ = os.Remove(probeLog)
		_ = os.Remove(ffmpegLog)
	}
}

func buildMixedSubtitleMKV(t *testing.T, brokenText int, offsetSec string, extraOutput ...string) (dir string, src media.Source, pictureIdx, pgsIdx int) {
	t.Helper()
	testenv.FFmpeg(t)
	dir = t.TempDir()
	srt1 := filepath.Join(dir, "t1.srt")
	srt2 := filepath.Join(dir, "t2.srt")
	sup := filepath.Join(dir, "p1.sup")
	text1 := "1\n00:00:01,000 --> 00:00:03,000\nAlpha line\n\n2\n00:00:05,000 --> 00:00:07,000\nBeta line\n"
	text2 := "1\n00:00:02,000 --> 00:00:04,000\nGamma line\n"
	if brokenText == 1 {
		text1 = "1\n00:00:01,000 --> 00:00:03,000\n\xff\xfe\xfd bad\xe9\n"
	}
	if brokenText == 2 {
		text2 = "1\n00:00:02,000 --> 00:00:04,000\n\xff\xfe\xfd bad\xe9\n"
	}
	if err := os.WriteFile(srt1, []byte(text1), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srt2, []byte(text2), 0o644); err != nil {
		t.Fatal(err)
	}
	cues := []testenv.Cue{
		{Start: 6, End: 10, X: 660, Y: 100, W: 300, H: 60},
		{Start: 14, End: 18, X: 660, Y: 500, W: 340, H: 60},
		{Start: 22, End: 30, X: 660, Y: 860, W: 380, H: 60},
	}
	if err := os.WriteFile(sup, testenv.PGS(1920, 1080, cues...), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "film.mkv")
	args := []string{"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=10:duration=40",
		"-f", "lavfi", "-i", "anoisesrc=d=40:c=white:r=48000:a=0.4",
		"-f", "srt", "-i", srt1,
		"-f", "srt", "-i", srt2,
		"-i", sup,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-map", "3:s", "-map", "4:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-bf", "2", "-g", "20",
		"-c:a", "flac", "-c:s", "copy",
		"-metadata:s:s:0", "language=eng",
		"-metadata:s:s:1", "language=spa",
		"-metadata:s:s:2", "language=eng",
	}
	if offsetSec != "" {
		args = append(args, "-output_ts_offset", offsetSec)
	}
	args = append(args, extraOutput...)
	args = append(args, out)
	if res, err := testenv.Command(t, "ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg fixture: %v: %s", err, res)
	}
	ctx := context.Background()
	obj, err := store.NewPosix(dir).Stat(ctx, "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	probe, err := library.ProbeInput(ctx, out)
	if err != nil {
		t.Fatal(err)
	}
	src = media.Source{
		ID: "shared", Key: obj.Key, ETag: obj.ETag, Size: obj.Size, Container: probe.Container,
		Streams: (media.Reading{Tracks: probe.Tracks}).Streams(),
	}
	if probe.StartMs != nil {
		src.StartMs = *probe.StartMs
	}
	src.StartTicks = probe.StartTicks
	pictureIdx = probe.Picture.Index
	pgsIdx = -1
	for _, tr := range probe.Tracks {
		if tr.Codec == media.CodecPGS {
			pgsIdx = tr.Index
		}
	}
	return dir, src, pictureIdx, pgsIdx
}

func TestFillSharedTextImagesAndPeakSinglePassMatchesSeparate(t *testing.T) {
	dir, src, picIdx, pgsIdx := buildMixedSubtitleMKV(t, 0, "2.5", "-live", "1")
	if src.StartMs != 2500 {
		t.Fatalf("expected non-zero start time 2500ms, got %d", src.StartMs)
	}
	ctx := context.Background()
	discard := slog.New(slog.DiscardHandler)
	obj := store.Object{Key: src.Key, Size: src.Size, ETag: src.ETag}

	// Reference: separate passes.
	sepFilms := &sharedCountingStore{Store: store.NewPosix(dir)}
	sepAssets := store.NewPosix(t.TempDir())
	if err := FillTextStalling(ctx, src, sepFilms, sepAssets, 0, 0, discard); err != nil {
		t.Fatalf("separate FillTextStalling: %v", err)
	}
	if _, err := FillImages(ctx, src, sepFilms, sepAssets, 0, discard); err != nil {
		t.Fatalf("separate FillImages: %v", err)
	}
	wantPeak, err := library.ScanPeak(ctx, sepFilms, obj, picIdx)
	if err != nil {
		t.Fatalf("separate ScanPeak: %v", err)
	}
	if sepFilms.opens.Load() < 3 || sepFilms.bytesRead.Load() < 2*src.Size {
		t.Fatalf("expected separate passes to perform >=3 opens and read >=2x file size, got opens=%d bytes=%d size=%d",
			sepFilms.opens.Load(), sepFilms.bytesRead.Load(), src.Size)
	}

	// Consolidated single pass.
	probes, ffmpegs, reset := wrapToolCounts(t)
	reset()
	sharedFilms := &sharedCountingStore{Store: store.NewPosix(dir)}
	sharedAssets := store.NewPosix(t.TempDir())
	res := FillShared(ctx, src, sharedFilms, sharedAssets, SharedOptions{
		WantText:   true,
		WantImages: true,
		Peak: &PeakTarget{
			Run: func(rctx context.Context, r io.Reader, perSecond int64, progress func() int64) (media.Peak, error) {
				return library.ScanPeakReader(rctx, r, picIdx, src.Size, perSecond, progress)
			},
		},
		Log: discard,
	})
	if res.TextErr != nil || res.ImageErr != nil || !res.PeakRan || res.PeakErr != nil {
		t.Fatalf("FillShared unexpected error: %+v", res)
	}
	if got := sharedFilms.opens.Load(); got != 1 {
		t.Fatalf("FillShared store opens = %d, want 1", got)
	}
	if got := sharedFilms.bytesRead.Load(); got != src.Size {
		t.Fatalf("FillShared bytesRead = %d, want exactly %d (1.00x)", got, src.Size)
	}
	if probes() != 1 || ffmpegs() != 1 {
		t.Fatalf("FillShared tool spawns: ffprobe=%d ffmpeg=%d, want 1 and 1", probes(), ffmpegs())
	}
	if res.Peak != wantPeak {
		t.Fatalf("peak mismatch: got %+v, want %+v", res.Peak, wantPeak)
	}

	// Compare every text subtitle format byte for byte (verifying -copyts + -output_ts_offset).
	for _, idx := range TextTracks(src) {
		want, ok, err := Read(ctx, sepAssets, Key(src, idx))
		if err != nil || !ok {
			t.Fatalf("reading separate track %d: ok=%v err=%v", idx, ok, err)
		}
		got, ok, err := Read(ctx, sharedAssets, Key(src, idx))
		if err != nil || !ok {
			t.Fatalf("reading shared track %d: ok=%v err=%v", idx, ok, err)
		}
		if got != want {
			t.Errorf("track %d mismatch:\ngot:  %+v\nwant: %+v", idx, got, want)
		}
	}

	// Verify stored image .mkv packets preserve -copyts film-clock timestamps.
	imgKey := ImageKey(src, pgsIdx)
	wantObj, err := sepAssets.Stat(ctx, imgKey)
	if err != nil {
		t.Fatal(err)
	}
	gotObj, err := sharedAssets.Stat(ctx, imgKey)
	if err != nil {
		t.Fatal(err)
	}
	_, wantPkts, err := library.ReadStoredImagePackets(ctx, sepAssets, imgKey, wantObj.Size)
	if err != nil {
		t.Fatal(err)
	}
	_, gotPkts, err := library.ReadStoredImagePackets(ctx, sharedAssets, imgKey, gotObj.Size)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotPkts) != len(wantPkts) {
		t.Fatalf("image packet count mismatch: got %d, want %d", len(gotPkts), len(wantPkts))
	}
	for i := range wantPkts {
		if gotPkts[i].PtsMs != wantPkts[i].PtsMs || len(gotPkts[i].Data) != len(wantPkts[i].Data) {
			t.Fatalf("image packet %d mismatch: got pts=%d len=%d, want pts=%d len=%d",
				i, gotPkts[i].PtsMs, len(gotPkts[i].Data), wantPkts[i].PtsMs, len(wantPkts[i].Data))
		}
	}
}

func TestFillSharedFailureIsolation(t *testing.T) {
	ctx := context.Background()
	discard := slog.New(slog.DiscardHandler)

	t.Run("corrupt text track leaves healthy text, images, and peak intact", func(t *testing.T) {
		dir, src, picIdx, pgsIdx := buildMixedSubtitleMKV(t, 1, "", "-live", "1")
		films := store.NewPosix(dir)
		assets := store.NewPosix(t.TempDir())
		wantPeak, err := library.ScanPeak(ctx, films, store.Object{Key: src.Key, Size: src.Size, ETag: src.ETag}, picIdx)
		if err != nil {
			t.Fatal(err)
		}
		textTracks := TextTracks(src)
		if len(textTracks) != 2 {
			t.Fatalf("expected 2 text tracks, got %v", textTracks)
		}
		res := FillShared(ctx, src, films, assets, SharedOptions{
			WantText:   true,
			WantImages: true,
			Peak: &PeakTarget{
				Run: func(rctx context.Context, r io.Reader, perSecond int64, progress func() int64) (media.Peak, error) {
					return library.ScanPeakReader(rctx, r, picIdx, src.Size, perSecond, progress)
				},
			},
			Log: discard,
		})
		if res.TextErr != nil {
			t.Fatalf("expected healthy text track to succeed after dropping corrupt one, got %v", res.TextErr)
		}
		if res.ImageErr != nil || len(res.ImageLeft) != 0 {
			t.Fatalf("expected image track to succeed, got left=%v err=%v", res.ImageLeft, res.ImageErr)
		}
		if !res.PeakRan || res.PeakErr != nil || res.Peak != wantPeak {
			t.Fatalf("expected exact peak %+v to survive bad text track, got ran=%v peak=%+v err=%v", wantPeak, res.PeakRan, res.Peak, res.PeakErr)
		}
		if _, found, _ := Read(ctx, assets, Key(src, textTracks[0])); found {
			t.Errorf("corrupt text track %d must not be stored", textTracks[0])
		}
		if tr, found, err := Read(ctx, assets, Key(src, textTracks[1])); err != nil || !found || !strings.Contains(tr.VTT, "Gamma line") {
			t.Errorf("healthy text track %d missing or wrong: found=%v err=%v vtt=%q", textTracks[1], found, err, tr.VTT)
		}
		if _, err := assets.Stat(ctx, ImageKey(src, pgsIdx)); err != nil {
			t.Errorf("image asset missing after corrupt text track: %v", err)
		}
	})

	t.Run("peak scan error never affects subtitle extraction", func(t *testing.T) {
		dir, src, _, pgsIdx := buildMixedSubtitleMKV(t, 0, "", "-live", "1")
		films := store.NewPosix(dir)
		assets := store.NewPosix(t.TempDir())
		res := FillShared(ctx, src, films, assets, SharedOptions{
			WantText:   true,
			WantImages: true,
			Peak: &PeakTarget{
				Run: func(_ context.Context, _ io.Reader, _ int64, _ func() int64) (media.Peak, error) {
					return media.Peak{}, library.ErrNoPeak
				},
			},
			Log: discard,
		})
		if res.TextErr != nil || res.ImageErr != nil {
			t.Fatalf("subtitles must succeed when peak scan fails: %+v", res)
		}
		if !res.PeakRan || !errors.Is(res.PeakErr, library.ErrNoPeak) {
			t.Fatalf("expected PeakRan=true and ErrNoPeak, got ran=%v err=%v", res.PeakRan, res.PeakErr)
		}
		for _, idx := range TextTracks(src) {
			if _, found, err := Read(ctx, assets, Key(src, idx)); err != nil || !found {
				t.Errorf("text track %d missing: found=%v err=%v", idx, found, err)
			}
		}
		if _, err := assets.Stat(ctx, ImageKey(src, pgsIdx)); err != nil {
			t.Errorf("image asset missing: %v", err)
		}
	})

	t.Run("store fault mid-read surfaces to both subtitles and peak without blaming the file", func(t *testing.T) {
		dir, src, picIdx, _ := buildMixedSubtitleMKV(t, 0, "", "-live", "1")
		films := &sharedCountingStore{Store: store.NewPosix(dir)}
		films.failAfter.Store(src.Size / 3)
		assets := store.NewPosix(t.TempDir())
		res := FillShared(ctx, src, films, assets, SharedOptions{
			WantText:   true,
			WantImages: true,
			Peak: &PeakTarget{
				Run: func(rctx context.Context, r io.Reader, perSecond int64, progress func() int64) (media.Peak, error) {
					return library.ScanPeakReader(rctx, r, picIdx, src.Size, perSecond, progress)
				},
			},
			Log: discard,
		})
		if res.TextErr == nil || errors.Is(res.TextErr, ErrBadFile) {
			t.Fatalf("expected store error for text, got %v", res.TextErr)
		}
		if !errors.Is(res.TextErr, store.ErrFailed) {
			t.Fatalf("expected ErrFailed in TextErr, got %v", res.TextErr)
		}
		if !errors.Is(res.ImageErr, store.ErrFailed) {
			t.Fatalf("expected ErrFailed in ImageErr, got %v", res.ImageErr)
		}
		if !res.PeakRan || !errors.Is(res.PeakErr, store.ErrFailed) {
			t.Fatalf("expected PeakRan=true and ErrFailed in PeakErr, got ran=%v err=%v", res.PeakRan, res.PeakErr)
		}
	})

	t.Run("asset Put error on text does not drop image assets", func(t *testing.T) {
		dir, src, _, pgsIdx := buildMixedSubtitleMKV(t, 0, "", "-live", "1")
		films := store.NewPosix(dir)
		rawAssets := store.NewPosix(t.TempDir())
		assets := &failPutStore{Store: rawAssets, suffix: ".vtt"}
		res := FillShared(ctx, src, films, assets, SharedOptions{
			WantText:   true,
			WantImages: true,
			Log:        discard,
		})
		if res.TextErr == nil {
			t.Fatal("expected text write failure")
		}
		if res.ImageErr != nil {
			t.Fatalf("image writes must succeed despite text write error, got %v", res.ImageErr)
		}
		if _, err := rawAssets.Stat(ctx, ImageKey(src, pgsIdx)); err != nil {
			t.Fatalf("expected image asset to be stored, got %v", err)
		}
	})
}

func TestDeriveTextReusesStoredImageMKV(t *testing.T) {
	for _, tc := range []struct {
		name   string
		offset string
	}{
		{"zero start", ""},
		{"late start 2s", "2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOCRFilm(t, derivedCues, ".mkv", func() []string {
				if tc.offset != "" {
					return []string{"-output_ts_offset", tc.offset, "-live", "1"}
				}
				return []string{"-live", "1"}
			}()...)

			// Baseline: empty asset store -> full-file ffmpeg fallback.
			_, wantText, stored, err := f.derive(t)
			if err != nil || !stored {
				t.Fatalf("baseline derive: stored=%v err=%v", stored, err)
			}

			// Populate ImageKey .mkv once.
			assets := store.NewPosix(t.TempDir())
			if _, err := FillImages(context.Background(), f.src, store.NewPosix(f.dir), assets, 0, slog.New(slog.DiscardHandler)); err != nil {
				t.Fatalf("FillImages: %v", err)
			}

			// Re-derive with cached ImageKey: must read 0 film bytes and spawn 0 ffmpeg processes.
			_, ffmpegs, reset := wrapToolCounts(t)
			reset()
			films := &countingFilmStore{Store: store.NewPosix(f.dir)}
			stats, err := DeriveText(context.Background(), f.src, films, assets, f.cues, stubReader{}, f.index, 0, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatalf("cached DeriveText: %v", err)
			}
			if !stats.StoredImage || stats.FilmBytes != 0 || stats.FilmReads != 0 {
				t.Fatalf("expected StoredImage=true with 0 film bytes/reads, got %+v", stats)
			}
			if ffmpegs() != 0 {
				t.Fatalf("expected 0 ffmpeg runs when ImageKey is cached, got %d", ffmpegs())
			}
			body, _, err := assets.Open(context.Background(), DerivedKey(f.src, f.index), 0, "")
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			gotBytes, err := io.ReadAll(body)
			if err != nil {
				t.Fatal(err)
			}
			if string(gotBytes) != wantText {
				t.Fatalf("derived text mismatch:\ngot:\n%s\nwant:\n%s", gotBytes, wantText)
			}
		})
	}

	t.Run("corrupt stored image falls back cleanly to ffmpeg", func(t *testing.T) {
		f := newOCRFilm(t, derivedCues, ".mkv", "-live", "1")
		assets := store.NewPosix(t.TempDir())
		if err := assets.Put(context.Background(), ImageKey(f.src, f.index), strings.NewReader("not-a-matroska")); err != nil {
			t.Fatal(err)
		}
		f.assets = assets
		stats, text, stored, err := f.derive(t)
		if err != nil || !stored {
			t.Fatalf("fallback after corrupt image failed: stored=%v err=%v", stored, err)
		}
		if stats.StoredImage || stats.FilmReads == 0 || stats.FilmBytes == 0 {
			t.Fatalf("expected ffmpeg fallback after corrupt image asset, got %+v", stats)
		}
		if text != derivedText {
			t.Fatalf("got %q, want %q", text, derivedText)
		}
	})
}

func TestFillSharedStalledPeakConsumerDoesNotDeadlockOrFailSubtitles(t *testing.T) {
	dir, src, _, pgsIdx := buildMixedSubtitleMKV(t, 0, "", "-live", "1")
	films := store.NewPosix(dir)
	assets := store.NewPosix(t.TempDir())

	res := FillShared(context.Background(), src, films, assets, SharedOptions{
		WantText:   true,
		WantImages: true,
		Stall:      500 * time.Millisecond,
		Timeout:    10 * time.Second,
		Peak: &PeakTarget{
			Run: func(ctx context.Context, _ io.Reader, _ int64, _ func() int64) (media.Peak, error) {
				// Simulate a peak consumer that stops reading without closing r
				// until its context is canceled.
				<-ctx.Done()
				return media.Peak{}, ctx.Err()
			},
		},
		Log: slog.New(slog.DiscardHandler),
	})
	if res.TextErr != nil || res.ImageErr != nil {
		t.Fatalf("stalled peak consumer must not fail subtitles: %+v", res)
	}
	if res.PeakRan {
		t.Fatalf("stalled/dropped peak consumer must report PeakRan=false, got %+v", res)
	}
	for _, idx := range TextTracks(src) {
		if _, found, err := Read(context.Background(), assets, Key(src, idx)); err != nil || !found {
			t.Errorf("text track %d missing: found=%v err=%v", idx, found, err)
		}
	}
	if _, err := assets.Stat(context.Background(), ImageKey(src, pgsIdx)); err != nil {
		t.Errorf("image asset missing: %v", err)
	}
}

func TestFillSharedUnattributableImageErrDoesNotPoisonHealthyText(t *testing.T) {
	dir, src, _, _ := buildMixedSubtitleMKV(t, 0, "", "-live", "1")
	realFFmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Fatal(err)
	}
	// Wrap ffmpeg so only the combined pass (which writes both track.vtt and
	// an image .mkv) fails with a non-sist ErrBadFile muxer error, simulating
	// an unattributable image codec/header rejection.
	bin := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
case "$*" in
*track.vtt*".mkv"*)
	echo "Could not write header for output file: invalid subtitle codec" >&2
	exit 1
	;;
esac
exec %q "$@"
`, realFFmpeg)
	if err := os.WriteFile(filepath.Join(bin, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	films := store.NewPosix(dir)
	assets := store.NewPosix(t.TempDir())
	res := FillShared(context.Background(), src, films, assets, SharedOptions{
		WantText:   true,
		WantImages: true,
		Log:        slog.New(slog.DiscardHandler),
	})
	if res.TextErr != nil {
		t.Fatalf("healthy text tracks must be isolated from unattributable combined ErrBadFile, got %v", res.TextErr)
	}
	for _, idx := range TextTracks(src) {
		if _, found, err := Read(context.Background(), assets, Key(src, idx)); err != nil || !found {
			t.Errorf("text track %d missing after isolation: found=%v err=%v", idx, found, err)
		}
	}
}

func TestFillSharedNonMKVWithPeakTargetDoesNotPanic(t *testing.T) {
	dir, src, _, _ := buildMixedSubtitleMKV(t, 0, "", "-live", "1")
	src.Container = "mp4"
	films := store.NewPosix(dir)
	assets := store.NewPosix(t.TempDir())

	res := FillShared(context.Background(), src, films, assets, SharedOptions{
		WantText:   true,
		WantImages: true,
		Peak:       &PeakTarget{}, // nil Run on non-MKV must be ignored safely
		Log:        slog.New(slog.DiscardHandler),
	})
	if res.TextErr != nil || res.ImageErr != nil || res.PeakRan {
		t.Fatalf("unexpected result on non-MKV with empty PeakTarget: %+v", res)
	}
}

func TestFillSharedCanceledPeakReportsPeakRanFalse(t *testing.T) {
	dir, src, _, _ := buildMixedSubtitleMKV(t, 0, "", "-live", "1")
	films := store.NewPosix(dir)
	assets := store.NewPosix(t.TempDir())
	ctx, cancel := context.WithCancel(context.Background())

	res := FillShared(ctx, src, films, assets, SharedOptions{
		WantText:   true,
		WantImages: true,
		Peak: &PeakTarget{
			Run: func(_ context.Context, r io.Reader, _ int64, _ func() int64) (media.Peak, error) {
				_, _ = io.Copy(io.Discard, r)
				cancel()
				// Mimic mediatool/ffprobe signal-kill error that does not wrap
				// context.Canceled.
				return media.Peak{}, errors.New("ffprobe: signal: killed: ")
			},
		},
		Log: slog.New(slog.DiscardHandler),
	})
	if res.PeakRan {
		t.Fatalf("canceled pass with killed peak must report PeakRan=false, got %+v", res)
	}
}

func TestMatroskaPerSecondFromHeaderReportsMissingInfo(t *testing.T) {
	dir, src, _, _ := buildMixedSubtitleMKV(t, 0, "", "-live", "1")
	data, err := os.ReadFile(filepath.Join(dir, src.Key))
	if err != nil {
		t.Fatal(err)
	}
	if _, found := library.MatroskaPerSecondFromHeader(data[:pipeChunkSize]); !found {
		t.Fatal("expected Info to be found in initial 64 KiB of fixture")
	}
	// Truncated header without Info must report found=false.
	if _, found := library.MatroskaPerSecondFromHeader(data[:32]); found {
		t.Fatal("expected Info not to be found in truncated 32-byte header")
	}
}

// A pass that its own time limit ends while the film is being read is over the limit. The store did nothing wrong, and
// a failure recorded as the store's would have the whole film read again.
func TestFillSharedEndedByItsLimitIsNotAStoreFailure(t *testing.T) {
	dir, src, picIdx, _ := buildMixedSubtitleMKV(t, 0, "", "-live", "1")
	// The limit falls while the first chunk is read, and in the reads after it.
	for name, rate := range map[string]int64{"in the first chunk": 100, "part way": src.Size / 60} {
		t.Run(name, func(t *testing.T) {
			pace := store.NewPace(rate)
			res := FillShared(mediatool.WithHold(context.Background(), pace.Held), src, store.Paced(store.NewPosix(dir), pace), store.NewPosix(t.TempDir()), SharedOptions{
				WantText:   true,
				WantImages: true,
				Timeout:    3 * time.Second,
				Peak: &PeakTarget{
					Run: func(rctx context.Context, r io.Reader, perSecond int64, progress func() int64) (media.Peak, error) {
						return library.ScanPeakReader(rctx, r, picIdx, src.Size, perSecond, progress)
					},
				},
				Log: slog.New(slog.DiscardHandler),
			})
			if !errors.Is(res.TextErr, errLimit) || !errors.Is(res.ImageErr, ErrTooSlow) {
				t.Fatalf("text: %v; images: %v; want both over the limit", res.TextErr, res.ImageErr)
			}
			if res.PeakRan {
				t.Errorf("the peak count was recorded from a pass cut short: %+v, %v", res.Peak, res.PeakErr)
			}
		})
	}
}
