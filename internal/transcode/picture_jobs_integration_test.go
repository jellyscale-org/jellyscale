//go:build integration

package transcode

import (
	"bytes"
	"context"
	"image"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/library/librarytest/storetest"
	"jellyscale/internal/store"
)

// A worker keeps in the made location a copy of every picture beside the films
// and the smaller sizes of every picture, and a picture chosen in a kept one's
// place takes it only then.
func TestAWorkerKeepsThePicturesTitlesHave(t *testing.T) {
	e := newPictureEnv(t)
	large := e.beside("A/poster.jpg", 800, 1200)
	small := e.beside("B/poster.jpg", 250, 375)
	provided := e.provided(700, 1050)

	// A title whose poster and wide picture have a new choice waiting.
	old := e.beside("C/old.jpg", 320, 480)
	poster := e.file("C/new.jpg", 340, 510)
	wide := e.file("C/fanart.jpg", 660, 370)
	e.exec(`UPDATE items SET wide_location = $2, wide_key = $3, wide_version = $4, wide_width = 320, wide_height = 180,
			wide_lettering = false,
			next_pictures = jsonb_build_object(
				'poster', jsonb_build_object('location', $2::text, 'key', $5::text, 'version', $6::text),
				'wide', jsonb_build_object('location', $2::text, 'key', $7::text, 'version', $8::text,
					'width', 660, 'height', 370, 'lettering', true))
		WHERE id = $1::uuid`, old.item, e.films, old.Key, old.Version, poster.Key, poster.Version, wide.Key, wide.Version)

	// Neither subtitle preparation setting is about pictures.
	stop := e.worker(func(w *Worker) {
		w.NoEmbeddedPrep, w.NoBesidePrep = []string{e.films}, []string{e.films}
		w.StorageClasses = map[string]string{e.films: "nas"}
	})
	e.waitDone(large.PictureFile, small.PictureFile, provided.PictureFile, poster, wide)

	e.expectKept(large.PictureFile, true, "original", "300.jpeg", "300.webp", "600.jpeg", "600.webp")
	e.expectKept(large.PictureFile, false, "1920.jpeg", "1920.webp")
	// No size is stored where the picture is no larger than it.
	e.expectKept(small.PictureFile, true, "original")
	e.expectKept(small.PictureFile, false, "300.jpeg", "300.webp")
	// The provider's picture is in the made location already.
	e.expectKept(provided.PictureFile, true, "600.jpeg", "600.webp")
	e.expectKept(provided.PictureFile, false, "original")

	var posterKey, wideKey string
	var width int
	var lettering, waiting bool
	if err := e.r.pool.QueryRow(context.Background(), `SELECT picture_key, wide_key, wide_width, wide_lettering, next_pictures IS NOT NULL
		FROM items WHERE id = $1::uuid`, old.item).Scan(&posterKey, &wideKey, &width, &lettering, &waiting); err != nil {
		t.Fatal(err)
	}
	if posterKey != poster.Key || wideKey != wide.Key || width != 660 || !lettering || waiting {
		t.Errorf("the title has %s and %s, %d wide, lettering %v, still waiting %v: want the new pictures", posterKey, wideKey, width, lettering, waiting)
	}

	// The daily removal of ended jobs leaves the record that a picture is kept.
	// A copy the made location lost has its record dropped, to be made again.
	stop()
	e.exec("UPDATE subtitle_jobs SET ended_at = now() - interval '2 days' WHERE kind = 'pictures'")
	if err := e.made.Delete(context.Background(), small.CopyKey()); err != nil {
		t.Fatal(err)
	}
	var cache storetest.Cache
	sweeper := &Worker{Pool: e.r.pool, Sources: e.r.sources, Segments: e.r.segments, Log: e.r.log, Media: cache.Open, Retention: 24 * time.Hour}
	if err := sweeper.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.waitDone(large.PictureFile, provided.PictureFile)
	if n := e.r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE key = $1", small.CopyFolder()); n != 0 {
		t.Error("a picture whose copy is lost is still recorded as kept")
	}

	// A picture no title has any more loses its job.
	e.exec("UPDATE items SET picture_location = NULL, picture_key = NULL, picture_version = NULL WHERE id = $1::uuid", large.item)
	e.worker(nil)
	waitFor(t, "the removed picture's job to go", 30*time.Second, func() bool {
		return e.r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE key = $1", large.CopyFolder()) == 0
	})
}

// A picture that cannot be decoded is tried a fixed number of times and then
// rests. One that cannot be read is tried again for as long as it takes.
func TestOnlyAPictureThatCannotBeDecodedIsGivenUp(t *testing.T) {
	e := newPictureEnv(t)
	broken := e.put("A/poster.jpg", []byte("\x89PNG\r\n\x1a\nnot a picture"))
	e.item(broken)
	away := e.beside("B/poster.jpg", 400, 600)
	films := filepath.Join(e.dir, "B")
	if err := os.Rename(films, films+".away"); err != nil {
		t.Fatal(err)
	}

	e.worker(nil)
	ended := func(file collection.PictureFile, where string) bool {
		return e.r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE key = $1 AND "+where, file.CopyFolder()) == 1
	}
	due := func() {
		e.exec("UPDATE subtitle_jobs SET ended_at = now() - interval '1 hour' WHERE kind = 'pictures' AND state = 'failed' AND NOT permanent")
	}
	waitFor(t, "the broken picture to be given up", time.Minute, func() bool {
		due()
		return ended(broken, "state = 'failed' AND permanent AND attempts = 3")
	})
	waitFor(t, "the picture that cannot be read to have cost no attempt", 30*time.Second, func() bool {
		return ended(away.PictureFile, "state = 'failed' AND NOT permanent AND attempts = 0")
	})

	if err := os.Rename(films+".away", films); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the picture that is back to be kept", 30*time.Second, func() bool {
		due()
		return ended(away.PictureFile, "state = 'done'")
	})
	e.expectKept(away.PictureFile, true, "original", "300.webp")
	e.expectKept(broken, false, "original")
}

// Reading pictures from shared storage waits while a film is playing, like other
// background reads of it. The provider's pictures are not read from there.
func TestPicturesOnSharedStorageWaitWhileAFilmPlays(t *testing.T) {
	e := newPictureEnv(t)
	e.exec(`INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, reported_at, paused)
		VALUES ($1::uuid, decode('0123456789abcdef', 'hex'), $2::uuid, $3::uuid, $4::uuid, $5::uuid, '{}'::jsonb, 0, now(), false)`,
		uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString())
	beside := e.beside("A/poster.jpg", 400, 600)
	first := e.provided(400, 600)

	e.worker(func(w *Worker) { w.StorageClasses = map[string]string{e.films: "nas"} })
	e.waitDone(first.PictureFile)
	// Queued after the one beside the films, and so claimed after it if that one could be.
	second := e.provided(410, 615)
	e.waitDone(second.PictureFile)
	if n := e.r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE key = $1 AND state = 'queued'", beside.CopyFolder()); n != 1 {
		t.Error("a picture was read from shared storage while a film was playing")
	}

	e.exec("DELETE FROM playbacks")
	e.waitDone(beside.PictureFile)
}

// A scan can set a picture waiting just after the job that kept it looked for
// who waits for it. It takes its place all the same.
func TestAPictureKeptBeforeItWasSetWaitingTakesItsPlace(t *testing.T) {
	e := newPictureEnv(t)
	shared := e.beside("A/poster.jpg", 340, 510)
	old := e.beside("B/poster.jpg", 320, 480)
	e.worker(nil)
	e.waitDone(shared.PictureFile, old.PictureFile)

	e.exec(`UPDATE items SET next_pictures = jsonb_build_object(
			'poster', jsonb_build_object('location', $2::text, 'key', $3::text, 'version', $4::text))
		WHERE id = $1::uuid`, old.item, e.films, shared.Key, shared.Version)
	waitFor(t, "the waiting picture to take its place", 30*time.Second, func() bool {
		return e.r.count(t, "SELECT count(*) FROM items WHERE id = $1::uuid AND picture_key = $2 AND next_pictures IS NULL",
			old.item, shared.Key) == 1
	})
}

// A picture that cannot be read is no news about the title's film, which keeps
// its turn for copies and subtitles.
func TestAPictureThatCannotBeReadHoldsNothingOffItsFilm(t *testing.T) {
	r := newRig(t, nil)
	const film = "Test Film (2001)/Test Film (2001).mkv"
	s := newShelf(t, r, film)
	s.noCopy(t, film)
	files := store.NewPosix(s.root)
	const poster = "Test Film (2001)/poster.jpg"
	if err := files.Put(context.Background(), poster, bytes.NewReader(jpegOf(t, 400, 600))); err != nil {
		t.Fatal(err)
	}
	found, err := files.Stat(context.Background(), poster)
	if err != nil {
		t.Fatal(err)
	}
	r.exec(t, "UPDATE items SET picture_location = $1, picture_key = $2, picture_version = $3 WHERE id = (SELECT item_id FROM media_sources)",
		s.uri, poster, found.ETag)

	stop := r.worker(t, func(w *Worker) {
		opened := w.Media
		w.Media = func(name string) (store.Store, error) {
			films, err := opened(name)
			if name == s.uri && err == nil {
				films = unreadable{films, t, false, new(atomic.Bool)}
			}
			return films, err
		}
		w.SweepEvery = 100 * time.Millisecond
	})
	waitFor(t, "the picture's job to fail", 30*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM subtitle_jobs WHERE kind = 'pictures' AND state = 'failed'") == 1
	})
	stop()
	if n := r.count(t, "SELECT count(*) FROM media_sources WHERE retry_at IS NOT NULL OR attempts > 0 OR checked_token IS NULL"); n != 0 {
		t.Error("a picture that could not be read held jobs off the title's film, or had it checked again")
	}
}

// A picture's job reads one small file, not a whole film: it does not wait, as
// those reads do, while start times are filled in.
func TestPicturesDoNotWaitForStartTimes(t *testing.T) {
	r := newRig(t, nil)
	ctx := context.Background()
	w := newDirectSubtitleWorker(t, r, nil)
	limit(w, "films", 20_000_000)
	// A worker still filling start times holds this.
	fill, held, err := db.TryLock(ctx, r.pool, collection.StartTimesLock)
	if err != nil || !held {
		t.Fatalf("lock = %v, %v", held, err)
	}
	t.Cleanup(fill.Release)
	if err := enqueueJob(ctx, r.pool, subtitleJob{Key: "pictures/a", Kind: "pictures", Item: "i", Priority: SubtitlePriorityPictures, Location: "films"}, failureMemory); err != nil {
		t.Fatal(err)
	}
	job, ok, err := w.claimProactiveSubtitle(ctx, "")
	if err != nil || !ok || job.Key != "pictures/a" {
		t.Errorf("claimed %q (%v, %v) while start times are filled in, want the picture's job", job.Key, ok, err)
	}
}

// pictureEnv is a rig with a films location of pictures and a made location of
// its own.
type pictureEnv struct {
	t            *testing.T
	r            *rig
	dir, films   string // The films location's folder and its name.
	made, source store.Store
}

func newPictureEnv(t *testing.T) *pictureEnv {
	t.Helper()
	r := newRig(t, nil)
	dir, made := t.TempDir(), t.TempDir()
	r.setMade(t, "file://"+made)
	return &pictureEnv{t: t, r: r, dir: dir, films: "file://" + dir, made: store.NewPosix(made), source: store.NewPosix(dir)}
}

func (e *pictureEnv) exec(sql string, args ...any) {
	e.t.Helper()
	e.r.exec(e.t, sql, args...)
}

func (e *pictureEnv) worker(change func(*Worker)) (stop func()) {
	e.t.Helper()
	return e.r.worker(e.t, func(w *Worker) {
		w.SweepEvery = 100 * time.Millisecond
		if change != nil {
			change(w)
		}
	})
}

// put writes a file beside the films and is the picture a scan would choose of it.
func (e *pictureEnv) put(key string, data []byte) collection.PictureFile {
	e.t.Helper()
	if err := e.source.Put(context.Background(), key, bytes.NewReader(data)); err != nil {
		e.t.Fatal(err)
	}
	found, err := e.source.Stat(context.Background(), key)
	if err != nil {
		e.t.Fatal(err)
	}
	return collection.PictureFile{Location: e.films, Key: key, Version: found.ETag}
}

func (e *pictureEnv) file(key string, width, height int) collection.PictureFile {
	e.t.Helper()
	return e.put(key, jpegOf(e.t, width, height))
}

// item adds a title whose poster the file is.
func (e *pictureEnv) item(file collection.PictureFile) titlePicture {
	e.t.Helper()
	id := uuid.NewString()
	e.exec("INSERT INTO items (id, picture_location, picture_key, picture_version) VALUES ($1, $2, $3, $4)",
		id, file.Location, file.Key, file.Version)
	return titlePicture{PictureFile: file, item: id}
}

func (e *pictureEnv) beside(key string, width, height int) titlePicture {
	e.t.Helper()
	return e.item(e.file(key, width, height))
}

// provided adds a title with a provider's poster, which is in the made location.
func (e *pictureEnv) provided(width, height int) titlePicture {
	e.t.Helper()
	id := uuid.NewString()
	key, sum := "metadata/posters/"+id+"/one", uuid.NewString()
	if err := e.made.Put(context.Background(), key, bytes.NewReader(jpegOf(e.t, width, height))); err != nil {
		e.t.Fatal(err)
	}
	e.exec("INSERT INTO items (id) VALUES ($1)", id)
	e.exec(`INSERT INTO title_provider_pictures (item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
		VALUES ($1, 'poster', '/p', $2, $3, $4, $5, $6, now())`, id, e.r.sources.Made, key, sum, width, height)
	return titlePicture{PictureFile: collection.PictureFile{Location: e.r.sources.Made, Key: key, Version: sum, Immutable: true}, item: id}
}

func (e *pictureEnv) waitDone(files ...collection.PictureFile) {
	e.t.Helper()
	for _, file := range files {
		waitFor(e.t, file.Key+" to be kept", 30*time.Second, func() bool {
			return e.r.count(e.t, "SELECT count(*) FROM subtitle_jobs WHERE key = $1 AND kind = 'pictures' AND state = 'done'", file.CopyFolder()) == 1
		})
	}
}

func (e *pictureEnv) expectKept(file collection.PictureFile, want bool, names ...string) {
	e.t.Helper()
	for _, name := range names {
		body, _, err := e.made.Open(context.Background(), file.CopyFolder()+"/"+name, 0, "")
		if (err == nil) != want {
			e.t.Errorf("%s of %s: kept %v, want %v (%v)", name, file.Key, err == nil, want, err)
		}
		if err == nil {
			data, err := io.ReadAll(body)
			body.Close()
			if err != nil || len(data) == 0 {
				e.t.Errorf("%s of %s: %d bytes, %v", name, file.Key, len(data), err)
			}
		}
	}
}

func jpegOf(t *testing.T, width, height int) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := jpeg.Encode(&out, image.NewRGBA(image.Rect(0, 0, width, height)), nil); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}
