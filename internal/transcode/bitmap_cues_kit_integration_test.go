//go:build integration

package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
)

// The checks of the cues a worker reads from a picture subtitle track share this kit: a film the
// library scan has read, a worker whose puts to the asset store are recorded, and a stream replica
// that asks for the manifest and the packs as a viewer's requests do.

// threeWindows is a film of 620 seconds, which has three windows of cues: one in each of the first
// two and one in the third.
var threeWindows = cueFilm{codec: "copy", seconds: 620, cues: []testenv.Cue{top(5, 9), top(301, 305), bottom(610, 614)}}

// bitmapMedia is a folder holding film, as film.mkv (film.ts for MPEG-TS), made once for the test binary.
func bitmapMedia(t *testing.T, film cueFilm) string {
	t.Helper()
	extension := ".mkv"
	if film.container == "ts" {
		extension = ".ts"
	}
	dir := t.TempDir()
	testenv.CachedFile(t, fixtureCache(t), []string{"bitmap-film-v1", fmt.Sprintf("%+v", film)}, extension, filepath.Join(dir, "film"+extension), func(out string) error {
		film.write(t, filepath.Dir(out), "made")
		return os.Rename(filepath.Join(filepath.Dir(out), "made"+extension), out)
	})
	return dir
}

// assetPuts is what the workers of a check put in the asset store, in order, and the manifests that
// listed a pack that was not stored when the manifest was: a pack must answer as soon as a manifest names it.
type assetPuts struct {
	mu       sync.Mutex
	keys     []string
	unlisted []string
	hook     func(ctx context.Context, key string) error // Runs before each put, which stores nothing if it returns an error. It may wait.
	source   media.Source
	index    int
}

// recordedAssets is the asset store the workers of a check see.
type recordedAssets struct {
	store.Store
	puts *assetPuts
}

func (r recordedAssets) Put(ctx context.Context, key string, body io.Reader) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	p := r.puts
	p.mu.Lock()
	hook := p.hook
	p.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, key); err != nil {
			return err
		}
	}
	if key == subtitles.BitmapManifestKey(p.source, p.index) {
		var manifest subtitles.BitmapManifest
		if err := json.Unmarshal(data, &manifest); err != nil {
			return err
		}
		for _, window := range manifest.ReadyWindows {
			if _, err := r.Store.Stat(ctx, subtitles.BitmapWindowKey(p.source, p.index, window)); err != nil {
				p.mu.Lock()
				p.unlisted = append(p.unlisted, fmt.Sprintf("window %d: %v", window, err))
				p.mu.Unlock()
			}
		}
	}
	if err := r.Store.Put(ctx, key, bytes.NewReader(data)); err != nil {
		return err
	}
	p.mu.Lock()
	p.keys = append(p.keys, key)
	p.mu.Unlock()
	return nil
}

func (p *assetPuts) before(hook func(ctx context.Context, key string) error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.hook = hook
}

// windows is the windows whose packs were put, in the order they were.
func (p *assetPuts) windows(t *testing.T) []int {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	var windows []int
	prefix := subtitles.BitmapWindowPrefix(p.source, p.index)
	for _, key := range p.keys {
		if rest, ok := strings.CutPrefix(key, prefix); ok {
			window, err := strconv.Atoi(strings.TrimSuffix(rest, ".pack"))
			if err != nil {
				t.Fatalf("the pack %q has no window number: %v", key, err)
			}
			windows = append(windows, window)
		}
	}
	return windows
}

func (p *assetPuts) unlistedPacks() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.unlisted...)
}

// bitmapFilm is a scanned film whose picture track (stream 2) a stream replica asks the cues of.
type bitmapFilm struct {
	*scannedFilm
	src    media.Source // The film as the scan read it: the ids and the version an ask names.
	stream *Jobs
	puts   *assetPuts
}

func newBitmapFilm(t *testing.T, film cueFilm) *bitmapFilm {
	t.Helper()
	s := newScanned(t, bitmapMedia(t, film), t.TempDir())
	src := s.source(t)
	stream := s.jobs(t)
	stream.Segments, stream.SegmentsURI = store.NewPosix(s.assets), s.sources.Made
	return &bitmapFilm{scannedFilm: s, src: src, stream: stream, puts: &assetPuts{source: src, index: s.track}}
}

// startWorker starts a worker whose puts to the asset store are recorded.
func (b *bitmapFilm) startWorker(t *testing.T) (stop func()) {
	t.Helper()
	return b.rig.worker(t, func(w *Worker) {
		open := w.Media
		w.Media = func(uri string) (store.Store, error) {
			opened, err := open(uri)
			if err != nil || uri != b.src.AssetStoreURI {
				return opened, err
			}
			return recordedAssets{opened, b.puts}, nil
		}
	})
}

// manifest asks for the manifest as a request does, which answers at once whatever is read.
func (b *bitmapFilm) manifest() (manifest subtitles.BitmapManifest, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute) // Only a hang bound: an ask never waits.
	defer cancel()
	body, err := b.stream.OpenBitmapManifest(ctx, b.spec.Item, b.src.ID, b.src.ETag, b.track)
	if err != nil {
		return manifest, err
	}
	defer body.Close()
	return manifest, json.NewDecoder(body).Decode(&manifest)
}

// pack asks for the pack of window as a request does.
func (b *bitmapFilm) pack(window int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	body, size, err := b.stream.OpenBitmapWindow(ctx, b.spec.Item, b.src.ID, b.src.ETag, b.track, window)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	pack, err := io.ReadAll(body)
	if err == nil && int64(len(pack)) != size {
		err = fmt.Errorf("the pack of window %d is %d bytes and was announced as %d", window, len(pack), size)
	}
	return pack, err
}

func (b *bitmapFilm) waitJob(t *testing.T, state string) {
	t.Helper()
	waitFor(t, "the track's job to be "+state, time.Minute, func() bool {
		return b.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'track' AND state = $1", state) == 1
	})
}

// waitRead waits until the job that reads the track has ended well.
func (b *bitmapFilm) waitRead(t *testing.T) {
	t.Helper()
	b.waitJob(t, "done")
}

// wanted is the windows viewers asked for that the job has not stored, the last asked at the end.
func (b *bitmapFilm) wanted(t *testing.T) []int32 {
	t.Helper()
	var windows []int32
	if err := b.pool.QueryRow(context.Background(), "SELECT wanted FROM subtitle_jobs WHERE key = $1", subtitles.BitmapManifestKey(b.src, b.track)).Scan(&windows); err != nil {
		t.Fatal(err)
	}
	return windows
}

// cueSlackMs is how far a cue's time may be from the one the film was made with: the timestamp of a packet is a
// millisecond in Matroska and a tick of 90 kHz rounded in MPEG-TS, and a frame is 42 ms. A cue on the wrong clock is
// seconds out.
const cueSlackMs = 40

// shown is a cue as a viewer sees it: when, in which window's pack, and the picture's place and size on the canvas.
type shown struct {
	start, end          int64
	window              int
	x, y, width, height int
}

// checkCues says the manifest lists the cues shown and no other, each with the picture the cue says and that picture in
// the pack of its window, a PNG of the size the manifest gives.
func (b *bitmapFilm) checkCues(t *testing.T, manifest subtitles.BitmapManifest, want []shown) {
	t.Helper()
	if len(manifest.Cues) != len(want) {
		t.Fatalf("the manifest lists %d cues, want %d: %+v", len(manifest.Cues), len(want), manifest.Cues)
	}
	for i, cue := range manifest.Cues {
		w := want[i]
		if abs(cue.StartMs-w.start) > cueSlackMs || abs(cue.EndMs-w.end) > cueSlackMs || cue.Window != w.window || cue.Forced || len(cue.Objects) != 1 {
			t.Errorf("cue %d is %+v, want %d to %d ms in window %d, one picture, not forced", i, cue, w.start, w.end, w.window)
			continue
		}
		object := cue.Objects[0]
		if object.X != w.x || object.Y != w.y || object.Width != w.width || object.Height != w.height {
			t.Errorf("cue %d's picture is %+v, want %dx%d at %d,%d", i, object, w.width, w.height, w.x, w.y)
			continue
		}
		pack, err := b.pack(cue.Window)
		if err != nil || object.Off < 0 || object.Len <= 0 || object.Off+object.Len > len(pack) {
			t.Errorf("cue %d's picture is at %d for %d bytes of a pack of %d bytes (%v)", i, object.Off, object.Len, len(pack), err)
			continue
		}
		config, err := png.DecodeConfig(bytes.NewReader(pack[object.Off : object.Off+object.Len]))
		if err != nil || config.Width != object.Width || config.Height != object.Height {
			t.Errorf("cue %d's picture in the pack is %dx%d (%v), want a PNG of %dx%d", i, config.Width, config.Height, err, object.Width, object.Height)
		}
	}
}

// checkShape says what the manifest says of the track as a whole.
func checkShape(t *testing.T, manifest subtitles.BitmapManifest, windows int, ready []int, complete bool) {
	t.Helper()
	if manifest.Canvas != (subtitles.BitmapCanvas{Width: 1920, Height: 1080}) || manifest.WindowMs != subtitles.BitmapWindowMs || manifest.Forced {
		t.Errorf("the manifest has canvas %+v, windows of %d ms, forced %v, want 1920x1080, %d ms, not forced", manifest.Canvas, manifest.WindowMs, manifest.Forced, subtitles.BitmapWindowMs)
	}
	if manifest.WindowCount != windows || manifest.Complete != complete || fmt.Sprint(manifest.ReadyWindows) != fmt.Sprint(ready) {
		t.Errorf("the manifest has %d windows, ready %v, complete %v; want %d, %v, %v", manifest.WindowCount, manifest.ReadyWindows, manifest.Complete, windows, ready, complete)
	}
}

func abs(n int64) int64 {
	if n < 0 {
		return -n
	}
	return n
}
