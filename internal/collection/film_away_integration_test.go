//go:build integration

package collection

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/watch"
)

func TestNoJobIsQueuedForALocationThatIsAwayOrACopyThatIsBeingLeftAlone(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	root := filepath.Join(t.TempDir(), "films")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	listsSomething(t, root)
	reader := &Reader{Pool: pool, Locations: []Location{{Name: "local", Kind: "disk", Path: "/local", Files: store.NewPosix(root),
		ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} }}}}
	_, id, _ := seedCheckedReadingSource(t, pool, "local", "etag", "mkv", media.Reading{
		Tracks: []media.Track{{Index: 2, Kind: "subtitle", Codec: "subrip", Text: true, Language: "eng"}}}, nil)

	queued := func() (jobs, copies int) {
		t.Helper()
		var cursor backfillCursor
		jobs, err := reader.backfillSubtitlesOnce(ctx, &cursor)
		if err != nil {
			t.Fatal(err)
		}
		found, err := CopiesIn(ctx, pool, []string{"local"})
		if err != nil {
			t.Fatal(err)
		}
		return jobs, len(found)
	}
	hold := func() (attempts, minutes int) {
		t.Helper()
		if err := HoldCopy(ctx, pool, id); err != nil {
			t.Fatal(err)
		}
		if err := pool.QueryRow(ctx, `SELECT attempts, round(extract(epoch FROM retry_at - clock_timestamp()) / 60)::int
			FROM media_sources WHERE id = $1::uuid`, id).Scan(&attempts, &minutes); err != nil {
			t.Fatal(err)
		}
		return attempts, minutes
	}

	if err := os.Rename(root, root+".away"); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := queued(); jobs != 0 {
		t.Fatalf("%d jobs were queued for a location that does not answer", jobs)
	}
	// A disk that is not mounted leaves its mount point there and empty.
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if jobs, _ := queued(); jobs != 0 {
		t.Fatalf("%d jobs were queued for a location that lists nothing", jobs)
	}
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(root+".away", root); err != nil {
		t.Fatal(err)
	}

	// A missing file is unchecked, and neither job takes it until a check or scan has seen it.
	if err := Uncheck(ctx, pool, id, "etag"); err != nil {
		t.Fatal(err)
	}
	if jobs, copies := queued(); jobs != 0 || copies != 0 {
		t.Errorf("an unchecked file has %d jobs queued and is offered %d times to the preparer", jobs, copies)
	}
	// Nor is it held: a wait would only keep its check back.
	if err := HoldCopy(ctx, pool, id); err != nil {
		t.Fatal(err)
	}
	if !holds(t, pool, "(SELECT retry_at IS NULL FROM media_sources WHERE id = $1::uuid)", id) {
		t.Error("a job's hold on an unchecked file delays its check")
	}
	run(t, pool, "UPDATE media_sources SET checked_token = object_etag")

	if attempts, minutes := hold(); attempts != 1 || minutes != 1 {
		t.Errorf("the first hold is attempt %d for %d minutes, want 1 for 1", attempts, minutes)
	}
	// Jobs that fail together make one hold.
	if attempts, _ := hold(); attempts != 1 {
		t.Errorf("a second failure during the hold made it attempt %d", attempts)
	}
	if jobs, copies := queued(); jobs != 0 || copies != 0 {
		t.Errorf("a copy being left alone has %d jobs queued and is offered %d times to the preparer", jobs, copies)
	}
	run(t, pool, "UPDATE media_sources SET retry_at = clock_timestamp()")
	if attempts, minutes := hold(); attempts != 2 || minutes != 2 {
		t.Errorf("the next hold is attempt %d for %d minutes, want 2 for 2", attempts, minutes)
	}
	// One long past is forgotten.
	run(t, pool, "UPDATE media_sources SET retry_at = clock_timestamp() - interval '2 days'")
	if jobs, copies := queued(); jobs != 1 || copies != 1 {
		t.Errorf("once the wait has passed, %d jobs are queued and the preparer is offered %d copies, want 1 and 1", jobs, copies)
	}
	if attempts, minutes := hold(); attempts != 1 || minutes != 1 {
		t.Errorf("a hold days after the last is attempt %d for %d minutes, want 1 for 1", attempts, minutes)
	}

	// A held file that then changes or goes missing is checked at once, not after the hold.
	if err := Uncheck(ctx, pool, id, "etag"); err != nil {
		t.Fatal(err)
	}
	if !holds(t, pool, "(SELECT attempts = 0 AND retry_at IS NULL FROM media_sources WHERE id = $1::uuid)", id) {
		t.Error("a held file that was unchecked keeps the hold, so its check waits it out")
	}
	// What the checks of an unchecked file are waiting for stays.
	run(t, pool, "UPDATE media_sources SET attempts = 3, retry_at = clock_timestamp() + interval '1 hour'")
	if err := Uncheck(ctx, pool, id, "etag"); err != nil {
		t.Fatal(err)
	}
	if !holds(t, pool, "(SELECT attempts = 3 AND retry_at > clock_timestamp() FROM media_sources WHERE id = $1::uuid)", id) {
		t.Error("unchecking an unchecked file dropped the wait between its checks")
	}
}
