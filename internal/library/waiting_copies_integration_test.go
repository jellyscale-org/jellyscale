//go:build integration

package library_test

// What waits to be checked or read keeps what was made from it, and stands in
// the way of no other copy.

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"jellyscale/internal/library"
)

func TestChapterPicturesStayWhileTheirCopyWaitsToBeCheckedOrRead(t *testing.T) {
	for _, each := range []struct{ name, waiting string }{
		{"unchecked", "UPDATE media_sources SET checked_token = NULL"},
		{"waiting to be read", "UPDATE readings SET state = 'waiting', chapters = NULL, tracks = NULL"},
		{"a reading that failed", "UPDATE readings SET state = 'failed', reason = 'read-failed', chapters = NULL, tracks = NULL"},
	} {
		t.Run(each.name, func(t *testing.T) {
			f, assets := chapterFixture(t, true)
			steppedClip(t, filepath.Join(f.media, "Stepped Film (2020)", "Stepped Film (2020).mkv"), 0, 20)
			readFilms(t, f)
			id := filmID(t, f)
			mustSync(t, f, id)
			finishJobs(t, f)
			made := len(objects(t, assets, id))
			if made != 2 {
				t.Fatalf("%d pictures made; want 2", made)
			}
			if _, err := f.pool.Exec(context.Background(), each.waiting); err != nil {
				t.Fatal(err)
			}

			if err := library.EnqueueChapterImages(context.Background(), f.pool, f.lib.Chapters()); err != nil {
				t.Fatal(err)
			}
			if jobs := queued(t, f); jobs != 0 {
				t.Errorf("%d chapter jobs queued for a copy that waits; want none", jobs)
			}
			mustSync(t, f, id) // A job that was queued before the copy began to wait.
			if kept := len(objects(t, assets, id)); kept != made || rowState(t, f) != "done" {
				t.Errorf("%d of %d pictures kept", kept, made)
			}

			// The operator turning pictures off still removes them.
			setOption(t, f, false)
			mustSync(t, f, id)
			if left := len(objects(t, assets, id)); left != 0 {
				t.Errorf("%d pictures left with the option off", left)
			}
		})
	}
}

func TestACopyThatIsReadyPlaysWhileAnOlderOneWaits(t *testing.T) {
	f, _ := chapterFixture(t, false)
	clip(t, filepath.Join(f.media, "Older (2020).mkv"))
	clip(t, filepath.Join(f.media, "Newer (2020).mkv"))
	f.lib.Read(t)
	older := scalar[string](t, f.pool, "SELECT id::text FROM media_sources WHERE store_key = 'Older (2020).mkv'")
	newer := scalar[string](t, f.pool, "SELECT id::text FROM media_sources WHERE store_key = 'Newer (2020).mkv'")
	item := scalar[string](t, f.pool, "SELECT item_id::text FROM media_sources WHERE id::text = $1", older)
	sources := &library.Sources{Pool: f.pool, Made: f.lib.AssetsURI}
	for _, each := range []string{
		"UPDATE media_sources SET item_id = (SELECT item_id FROM media_sources WHERE store_key = 'Older (2020).mkv'), added_at = now() + interval '1 hour' WHERE store_key = 'Newer (2020).mkv'",
		"UPDATE media_sources SET checked_token = NULL WHERE store_key = 'Older (2020).mkv'",
	} {
		if _, err := f.pool.Exec(context.Background(), each); err != nil {
			t.Fatal(err)
		}
	}

	source, found, err := sources.Source(context.Background(), item, "")
	if err != nil || !found || source.ID != newer {
		t.Errorf("the title gave %q (%v); want the copy that is ready, %q", source.ID, err, newer)
	}
	if _, _, err := sources.Source(context.Background(), item, older); !errors.Is(err, library.ErrUnchecked) {
		t.Errorf("the waiting copy, asked for by name, gave %v; want that it is being checked", err)
	}
}

// What was read stands only for the content it was read from.
func TestAReadingOfOtherContentIsNotServedForACopy(t *testing.T) {
	f, _ := chapterFixture(t, false)
	clip(t, filepath.Join(f.media, "Changed (2020).mkv"))
	f.lib.Read(t)
	id := scalar[string](t, f.pool, "SELECT id::text FROM media_sources WHERE location = $1", "file://"+f.media)
	if _, err := f.pool.Exec(context.Background(), "UPDATE media_sources SET content_identity = 'other content' WHERE id::text = $1", id); err != nil {
		t.Fatal(err)
	}
	sources := &library.Sources{Pool: f.pool, Made: f.lib.AssetsURI}
	if _, _, err := sources.Source(context.Background(), id, id); !errors.Is(err, library.ErrUnchecked) {
		t.Errorf("a copy holding other content than was read gave %v; want that it is being checked", err)
	}
}
