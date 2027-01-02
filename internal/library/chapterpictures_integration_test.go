//go:build integration

package library_test

// What a chapter's picture shows, its size, and which films get none.

import (
	"context"
	"image"
	"log/slog"
	"math"
	"path/filepath"
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/library/librarytest/storetest"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

func decoded(t *testing.T, assets store.Store, key string) image.Image {
	t.Helper()
	body, _, err := assets.Open(context.Background(), key, 0, "")
	if err != nil {
		t.Fatalf("%q: %v", key, err)
	}
	defer body.Close()
	img, _, err := image.Decode(body)
	if err != nil {
		t.Fatalf("%q: %v", key, err)
	}
	return img
}

// spread is how much a picture's brightness varies across it: about 0 for one
// flat colour.
func spread(img image.Image) float64 {
	var sum, squares, n float64
	for y := img.Bounds().Min.Y; y < img.Bounds().Max.Y; y++ {
		for x := img.Bounds().Min.X; x < img.Bounds().Max.X; x++ {
			r, g, b, _ := img.At(x, y).RGBA()
			luma := float64(r+g+b) / 3 / 257
			sum, squares, n = sum+luma, squares+luma*luma, n+1
		}
	}
	return math.Sqrt(max(0, squares/n-(sum/n)*(sum/n)))
}

// madeFor makes the pictures of the one film with chapters, whose stored
// chapters are first replaced by these, when given.
func madeFor(t *testing.T, f fixture, chapters string) []string {
	t.Helper()
	readFilms(t, f)
	if chapters != "" {
		setReading(t, f, "chapters = $1", chapters)
	}
	mustSync(t, f, filmID(t, f))
	return chapterKeys(t, f)
}

// A chapter that starts on black gets a frame from further in that shows
// something.
func TestAChapterStartingOnBlackGetsAFrameThatShowsSomething(t *testing.T) {
	f, assets := chapterFixture(t, true)
	lumaClip(t, filepath.Join(f.media, "Fading Film (2020).mkv"), variedLuma, nil, 0)
	keys := madeFor(t, f, "")
	if got := spread(decoded(t, assets, keys[0])); got < 30 {
		t.Errorf("the picture's brightness spreads %.1f: a flat frame was kept, though 30 s in shows stripes", got)
	}
}

// Chapters a file lists out of time order each get a picture from their own
// stretch of the film: the one from 0 s ends where the one at 20 s begins, so
// its picture stays dark, though the film shows stripes further on.
func TestChaptersListedOutOfOrderKeepTheirOwnFrames(t *testing.T) {
	f, assets := chapterFixture(t, true)
	lumaClip(t, filepath.Join(f.media, "Fading Film (2020).mkv"), variedLuma, nil, 0, 20)
	keys := madeFor(t, f, `[{"startMs":20000,"name":"later"},{"startMs":0,"name":"first"}]`)
	if later, first := spread(decoded(t, assets, keys[0])), spread(decoded(t, assets, keys[1])); later < 30 || first > 14 {
		t.Errorf("spreads %.1f for the chapter at 20 s and %.1f for the one at 0 s: want stripes and a flat frame", later, first)
	}
}

// A Dolby Vision film with no standard base picture would come out wrongly
// coloured, so it gets none, and the next queueing leaves it be.
func TestDolbyVisionWithNoStandardBaseGetsNoPicture(t *testing.T) {
	f, assets := chapterFixture(t, true)
	steppedClip(t, filepath.Join(f.media, "Stepped Film (2020).mkv"), 0, 20)
	readFilms(t, f)
	setReading(t, f, `tracks = jsonb_set(tracks, '{picture,dolbyVision}', '{"profile":5,"level":6,"compatibility":0}')`)
	id := filmID(t, f)
	mustSync(t, f, id)
	if found := objects(t, assets, id); len(found) != 0 {
		t.Fatalf("pictures made: %v", found)
	}
	if got := rowState(t, f); got != "done" || attempts(t, f) != 0 || len(chapterKeys(t, f)) != 0 {
		t.Errorf("row %s, %d attempts, keys %q: want done with no picture and no attempt", got, attempts(t, f), chapterKeys(t, f))
	}
	finishJobs(t, f)
	if err := library.EnqueueChapterImages(context.Background(), f.pool, f.lib.Chapters()); err != nil {
		t.Fatal(err)
	}
	if n := queued(t, f); n != 0 {
		t.Errorf("%d jobs queued again", n)
	}
}

// A picture is at most 640 wide, no film is enlarged, and one with pixels that
// are not square keeps its shape.
func TestChapterPicturesAreAtMost640WideAndKeepTheirShape(t *testing.T) {
	for _, each := range []struct {
		name, size, sar string
		width, height   int
	}{
		{"a large film", "960x540", "1/1", 640, 360},
		{"a small film", "320x180", "1/1", 320, 180},
		{"wide pixels", "720x576", "64/45", 640, 360},
		{"narrow pixels", "720x480", "8/9", 640, 480},
		{"a small film with wide pixels", "320x180", "2/1", 320, 90},
		{"a film that says no pixel shape", "320x180", "0/1", 320, 180},
	} {
		t.Run(each.name, func(t *testing.T) {
			f, assets := chapterFixture(t, true)
			out, err := testenv.Command(t, "ffmpeg", "-nostdin", "-v", "error", "-y", "-f", "lavfi",
				"-i", "testsrc2=size="+each.size+":rate=10:duration=4", "-vf", "setsar="+each.sar,
				"-c:v", "libx264", "-preset", "ultrafast", filepath.Join(f.media, "Shaped Film (2020).mkv")).CombinedOutput()
			if err != nil {
				t.Fatalf("ffmpeg: %v: %s", err, out)
			}
			readFilms(t, f)
			setReading(t, f, `chapters = '[{"startMs":0,"name":"a"}]'`)
			mustSync(t, f, scalar[string](t, f.pool, "SELECT id::text FROM checked_sources"))
			if got := decoded(t, assets, chapterKeys(t, f)[0]).Bounds().Size(); got != image.Pt(each.width, each.height) {
				t.Errorf("%v, want %dx%d", got, each.width, each.height)
			}
		})
	}
}

// Only the locations that want pictures get them, and a location that no longer
// does has its pictures removed.
func TestOnlyTheLocationsThatWantPicturesGetThem(t *testing.T) {
	f, assets := chapterFixture(t, true)
	steppedClip(t, filepath.Join(f.media, "Stepped Film (2020).mkv"), 0, 20)
	readFilms(t, f)
	id := filmID(t, f)
	mustSync(t, f, id)
	finishJobs(t, f)

	elsewhere := library.ChapterSettings{Locations: []string{"file:///another"}}
	if err := library.EnqueueChapterImages(context.Background(), f.pool, elsewhere); err != nil {
		t.Fatal(err)
	}
	if n := queued(t, f); n != 1 {
		t.Fatalf("%d jobs queued to remove the pictures, want 1", n)
	}
	if err := library.SyncChapterImages(context.Background(), &library.Sources{Pool: f.pool, Made: f.lib.AssetsURI}, id, elsewhere, storetest.Open, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if found := objects(t, assets, id); len(found) != 0 {
		t.Errorf("pictures left: %v", found)
	}
	finishJobs(t, f)
	if err := library.EnqueueChapterImages(context.Background(), f.pool, elsewhere); err != nil {
		t.Fatal(err)
	}
	if n := queued(t, f); n != 0 {
		t.Errorf("%d jobs queued for a location that wants none", n)
	}
}

// Once the made store holds all it may, no picture is queued or made, and none
// of the attempts a file has is used; removing still goes on.
func TestAFullMadeStoreGetsNoMorePictures(t *testing.T) {
	f, assets := chapterFixture(t, true)
	steppedClip(t, filepath.Join(f.media, "Stepped Film (2020).mkv"), 0, 20)
	readFilms(t, f) // Queued while there was room.
	id := filmID(t, f)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `INSERT INTO sweeps (name, store_bytes) VALUES ('segments', 100)
		ON CONFLICT (name) DO UPDATE SET store_bytes = 100`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		f.pool.Exec(context.Background(), "UPDATE sweeps SET store_bytes = NULL WHERE name = 'segments'")
	})
	full := f.lib.Chapters()
	full.MadeBudget = 100
	sync := func(settings library.ChapterSettings) {
		t.Helper()
		if err := library.SyncChapterImages(ctx, &library.Sources{Pool: f.pool, Made: f.lib.AssetsURI}, id, settings, storetest.Open, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
	}
	sync(full)
	if found := objects(t, assets, id); len(found) != 0 || scalar[int](t, f.pool, "SELECT count(*) FROM chapter_images") != 0 {
		t.Fatalf("with the store full: %v made, or a row that counts an attempt", found)
	}
	finishJobs(t, f)
	if err := library.EnqueueChapterImages(ctx, f.pool, full); err != nil {
		t.Fatal(err)
	}
	if n := queued(t, f); n != 0 {
		t.Fatalf("%d jobs queued with the store full", n)
	}

	room := full
	room.MadeBudget = 101
	sync(room)
	if n := len(objects(t, assets, id)); n != 2 {
		t.Fatalf("%d pictures with room for them, want 2", n)
	}
	off := library.ChapterSettings{MadeBudget: 100}
	if err := library.EnqueueChapterImages(ctx, f.pool, off); err != nil {
		t.Fatal(err)
	}
	if n := queued(t, f); n != 1 {
		t.Fatalf("%d jobs queued to remove pictures from a full store, want 1", n)
	}
	sync(off)
	if found := objects(t, assets, id); len(found) != 0 {
		t.Errorf("pictures left: %v", found)
	}
}

// A job has its film's location and comes between the subtitles of a new file
// and those of the existing library, and one that failed waits before it is
// queued again: a job that fails the moment it starts must not use up a file's
// attempts at once.
func TestAChapterJobHasItsPlaceAndAFailedOneWaits(t *testing.T) {
	f, _ := chapterFixture(t, true)
	steppedClip(t, filepath.Join(f.media, "Stepped Film (2020).mkv"), 0, 20)
	readFilms(t, f)
	ctx := context.Background()
	if priority, location := scalar[int](t, f.pool, "SELECT priority::int FROM subtitle_jobs"), scalar[string](t, f.pool, "SELECT location FROM subtitle_jobs"); priority != 15 || location != "file://"+f.media {
		t.Errorf("priority %d at %q, want 15 at the film's location", priority, location)
	}
	for _, each := range []struct {
		ended string
		want  int
	}{{"now() - interval '59 minutes'", 0}, {"now() - interval '61 minutes'", 1}} {
		if _, err := f.pool.Exec(ctx, "UPDATE subtitle_jobs SET state = 'failed', ended_at = "+each.ended); err != nil {
			t.Fatal(err)
		}
		if err := library.EnqueueChapterImages(ctx, f.pool, f.lib.Chapters()); err != nil {
			t.Fatal(err)
		}
		if n := queued(t, f); n != each.want {
			t.Errorf("ended %s: %d jobs queued, want %d", each.ended, n, each.want)
		}
	}
}
