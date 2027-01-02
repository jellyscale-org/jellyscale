//go:build integration

package collection

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

// readBefore reads a listed film, then leaves its reading as one made before start times were stored.
// scanned is what the scan stored.
func readBefore(t *testing.T, pool *pgxpool.Pool, body []byte, otherCopies ...string) (reader *Reader, copyID, reading, scanned string) {
	t.Helper()
	reader, copies := listedFilm(t, pool, body, append([]string{"film.mkv"}, otherCopies...)...)
	takeEverythingDue(t, reader)
	var raw []byte
	if err := pool.QueryRow(context.Background(), `SELECT r.id::text, r.tracks::text, r.tracks FROM readings r
		JOIN media_sources m ON m.reading_id = r.id WHERE m.id = $1::uuid AND r.state = 'read'`, copies[0]).Scan(&reading, &scanned, &raw); err != nil {
		t.Fatalf("the film was not read: %v", err)
	}
	var old media.Reading
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	if old.StartTicks == nil || old.Picture.StartTicks == nil || old.Picture.RFrameRate == "" || old.Tracks[0].StartTicks == nil {
		t.Fatalf("the scan stored no start times to take away: %s", scanned)
	}
	old.StartTicks, old.Picture.StartTicks, old.Picture.RFrameRate, old.Tracks[0].StartTicks = nil, nil, "", nil
	stripped, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	run(t, pool, `UPDATE readings SET tracks = $2::jsonb WHERE id = $1::uuid`, reading, string(stripped))
	return reader, copies[0], reading, scanned
}

// fillDue has the fill do all it can now, and says how many films it took.
func fillDue(t *testing.T, reader *Reader, fill *startTimesFill) (films int) {
	t.Helper()
	for range 10 {
		worked, err := reader.fillStartTimeOnce(context.Background(), fill)
		if err != nil {
			t.Fatal(err)
		}
		if !worked {
			return films
		}
		films++
	}
	t.Fatal("the fill never ran out of work")
	return films
}

func filling(t *testing.T, pool *pgxpool.Pool) (held bool) {
	t.Helper()
	if err := pgx.BeginFunc(context.Background(), pool, func(tx pgx.Tx) (err error) {
		held, err = StartTimesFilling(context.Background(), tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return held
}

// offsetFilm begins after zero, so a start time that was never read cannot pass for one that was.
func offsetFilm(t *testing.T) []byte { return peakFilm(t, ".mkv", "-output_ts_offset", "1.5") }

func TestStartTimesAreFilledInAsAScanStoresThem(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, _, reading, scanned := readBefore(t, pool, offsetFilm(t))
	calls := countingFFprobeInDir(t)
	var fill startTimesFill
	t.Cleanup(fill.release)

	if films := fillDue(t, reader, &fill); films != 1 {
		t.Fatalf("the fill took %d films, want 1", films)
	}
	if !holds(t, pool, "(SELECT tracks = $2::jsonb FROM readings WHERE id = $1::uuid)", reading, scanned) {
		var filled string
		if err := pool.QueryRow(context.Background(), "SELECT tracks::text FROM readings WHERE id = $1::uuid", reading).Scan(&filled); err != nil {
			t.Fatal(err)
		}
		t.Fatalf("the filled reading is\n%s\nwant what the scan stored\n%s", filled, scanned)
	}
	if filling(t, pool) {
		t.Fatal("with every film filled, speculative reads would still wait")
	}
	asked := calls()
	var restarted startTimesFill
	t.Cleanup(restarted.release)
	if films := fillDue(t, reader, &restarted); films != 0 || calls() != asked {
		t.Fatalf("a restarted fill took %d films and ran ffprobe %d more times, want none", films, calls()-asked)
	}
}

func TestAFilmThatGivesNoStartTimeIsNotAskedForEver(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, _, reading, _ := readBefore(t, pool, offsetFilm(t))
	// No longer a film, at the version the copy now says it has.
	files := reader.Locations[0].Files
	if err := files.(store.Store).Put(context.Background(), "film.mkv", strings.NewReader("these bytes are no video at all")); err != nil {
		t.Fatal(err)
	}
	object, err := files.Stat(context.Background(), "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	run(t, pool, `UPDATE media_sources SET object_etag = $1, seen_token = $1, checked_token = $1, size = $2`, object.ETag, object.Size)
	var fill startTimesFill
	t.Cleanup(fill.release)
	for range startTimesAttempts {
		if _, err := reader.fillStartTimeOnce(context.Background(), &fill); err != nil {
			t.Fatal(err)
		}
	}
	if !holds(t, pool, "(SELECT COALESCE(tracks -> 'startTicks' = 'null'::jsonb, false) FROM readings WHERE id = $1::uuid)", reading) {
		t.Fatalf("after %d failed tries the film is still waiting", startTimesAttempts)
	}
	if films := fillDue(t, reader, &fill); films != 0 {
		t.Fatalf("a film that gave nothing was taken %d more times", films)
	}
	if filling(t, pool) {
		t.Fatal("speculative reads wait for a film that gives no start times")
	}
}

func TestAChangedFileIsLeftToBeReadAgain(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, copyID, reading, _ := readBefore(t, pool, offsetFilm(t))
	if err := reader.Locations[0].Files.(store.Store).Put(context.Background(), "film.mkv", bytes.NewReader(peakFilm(t, ".mkv"))); err != nil {
		t.Fatal(err)
	}
	var fill startTimesFill
	t.Cleanup(fill.release)
	fillDue(t, reader, &fill)
	if !holds(t, pool, "(SELECT NOT tracks ? 'startTicks' FROM readings WHERE id = $1::uuid)", reading) {
		t.Fatal("start times of the new file were stored on the reading of the old one")
	}
	if !holds(t, pool, "(SELECT checked_token IS NULL FROM media_sources WHERE id = $1::uuid)", copyID) {
		t.Fatal("the changed file was not asked to be checked again")
	}
}

func TestAStoreThatIsAwayHoldsUpNoOtherLocation(t *testing.T) {
	pool := tracedPool(t, nil)
	// Two copies in the store that goes away, so that one is still to be tried when the other has failed.
	_, _, lost, _ := readBefore(t, pool, offsetFilm(t), "again.mkv")
	run(t, pool, `UPDATE media_sources SET location = 'away'`)
	reader, _, reading, scanned := readBefore(t, pool, peakFilm(t, ".mkv", "-output_ts_offset", "2.5"))
	reader.Locations = append([]Location{{Name: "away", Files: &failingStore{err: store.ErrUnreachable}}}, reader.Locations...)
	var fill startTimesFill
	t.Cleanup(fill.release)

	if films := fillDue(t, reader, &fill); films != 1 {
		t.Fatalf("the fill took %d films, want the one whose store answers", films)
	}
	if !holds(t, pool, "(SELECT tracks = $2::jsonb FROM readings WHERE id = $1::uuid)", reading, scanned) {
		t.Fatal("the film whose store answers was not filled in")
	}
	if !holds(t, pool, `(SELECT count(*) = 2 FROM media_sources WHERE location = 'away' AND retry_at > now())`) ||
		!holds(t, pool, "(SELECT NOT tracks ? 'startTicks' FROM readings WHERE id = $1::uuid)", lost) {
		t.Fatal("the store that is away was not asked for both copies, to be tried again later")
	}
	if filling(t, pool) {
		t.Fatal("speculative reads wait for a store that is away")
	}
}

// The fill reads little and is needed soon; a library of speculative whole-film reads takes days.
func TestTheFillGoesBeforeSpeculativeWholeFilmReads(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	reader, _, reading, scanned := readBefore(t, pool, offsetFilm(t))
	reader.Locations[0].ReadLimit = 100_000_000
	// A backfill pass is reading that storage.
	run(t, pool, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location, state, worker, lease_expires_at)
		VALUES ('subtitles/x/e/text', 'track', 'i', 's', 2, $1, 'films', 'running', 'other', now() + interval '1 hour')`, subtitlePriorityBackfill)
	var fill startTimesFill
	t.Cleanup(fill.release)
	if films := fillDue(t, reader, &fill); films != 0 {
		t.Fatal("the fill read beside a pass that has the location's turn")
	}
	if !filling(t, pool) {
		t.Fatal("speculative reads are not told that the fill is waiting")
	}
	run(t, pool, `UPDATE subtitle_jobs SET state = 'done'`)
	if job, err := reader.claimScan(ctx); err != nil || job != nil {
		t.Fatalf("claimed a count nobody asked for (%+v, %v) while films wait for start times", job, err)
	}

	// One a Play asked for still goes first, and the fill makes way for it.
	scanAsked(t, pool, reading)
	if films := fillDue(t, reader, &fill); films != 0 {
		t.Fatal("the fill went ahead of a count a Play asked for")
	}
	job, err := reader.claimScan(ctx)
	if err != nil || job == nil || job.eager {
		t.Fatalf("claimScan = %+v, %v, want the count a Play asked for", job, err)
	}
	reader.scan(ctx, *job)
	run(t, pool, `DELETE FROM peak_scans`)
	run(t, pool, `UPDATE readings SET peak_exact = false WHERE id = $1::uuid`, reading)

	if films := fillDue(t, reader, &fill); films != 1 {
		t.Fatalf("the fill took %d films once its turn came, want 1", films)
	}
	if !holds(t, pool, "(SELECT tracks = $2::jsonb FROM readings WHERE id = $1::uuid)", reading, scanned) {
		t.Fatal("the film was not filled in")
	}
	if job, err := reader.claimScan(ctx); err != nil || job == nil || !job.eager {
		t.Fatalf("claimScan = %+v, %v, want the speculative count once the fill is done", job, err)
	}
}

// New films keep queueing whole-film passes and title pictures: behind them the fill would not end.
func TestTheFillGoesBeforePassesForNewFilmsAndPictures(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, _, _, _ := readBefore(t, pool, offsetFilm(t))
	reader.Locations[0].ReadLimit = 100_000_000
	queue := func(key, kind string, priority int) {
		t.Helper()
		run(t, pool, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location)
			VALUES ($1, $2, 'i', 's', 2, $3, 'films')`, key, kind, priority)
	}
	queue("subtitles/new/e/text", "track", subtitlePriorityProactive)
	queue("pictures/a", "pictures", 14)
	var fill startTimesFill
	t.Cleanup(fill.release)
	// A viewer's own subtitle and the next episode's still go first.
	for _, priority := range []int{0, 5} {
		queue("subtitles/wanted/e/text", "track", priority)
		if films := fillDue(t, reader, &fill); films != 0 {
			t.Fatalf("the fill went ahead of a subtitle job at priority %d", priority)
		}
		run(t, pool, `DELETE FROM subtitle_jobs WHERE key = 'subtitles/wanted/e/text'`)
	}
	if films := fillDue(t, reader, &fill); films != 1 {
		t.Fatalf("the fill took %d films beside queued passes for new films and pictures, want 1", films)
	}
}

// A copy made ahead of time holds a limited location's turn, so the fill waits for it, and goes on holding back
// the reads that would follow the copy.
func TestTheFillTakesTurnsWithACopy(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, copyID, _, _ := readBefore(t, pool, offsetFilm(t))
	reader.Locations[0].ReadLimit = 100_000_000
	run(t, pool, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, helper, prepare, output_version)
		VALUES ('h', jsonb_build_object('Source', replace($1::text, '-', '')), 'prepare', 0, 0, 'running', 'other', now() + interval '1 hour', true, true, 1)`, copyID)
	var fill startTimesFill
	t.Cleanup(fill.release)
	if films := fillDue(t, reader, &fill); films != 0 {
		t.Fatal("the fill read beside a copy: together they exceed the limit")
	}
	if !filling(t, pool) {
		t.Fatal("the next copy is not told that the fill is waiting")
	}
	run(t, pool, `DELETE FROM transcode_jobs`)
	if films := fillDue(t, reader, &fill); films != 1 {
		t.Fatalf("the fill took %d films once the copy ended, want 1", films)
	}
}

// Chapter pictures being made have the location's turn and the fill waits for them, but not for those queued,
// which wait for the fill: neither would ever go otherwise.
func TestTheFillTakesTurnsWithChapterPictures(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, _, _, _ := readBefore(t, pool, offsetFilm(t))
	reader.Locations[0].ReadLimit = 100_000_000
	run(t, pool, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location, state, worker, lease_expires_at)
		VALUES ('chapters/x', 'chapters', 'i', 's', 0, $1, 'films', 'running', 'other', now() + interval '1 hour')`, library.ChapterPriority)
	var fill startTimesFill
	t.Cleanup(fill.release)
	if films := fillDue(t, reader, &fill); films != 0 {
		t.Fatal("the fill read beside pictures being made: together they exceed the limit")
	}
	if !filling(t, pool) {
		t.Fatal("the next chapter job is not told that the fill is waiting")
	}
	run(t, pool, `UPDATE subtitle_jobs SET state = 'queued', worker = NULL, lease_expires_at = NULL`)
	if films := fillDue(t, reader, &fill); films != 1 {
		t.Fatalf("the fill took %d films beside a queued chapter job, want 1", films)
	}
}

// A scan's listing never waits behind whole films: as the other background reads of limited storage, the fill starts
// none while one reads, and goes on holding back the reads that would follow it.
func TestTheFillStartsNoReadWhileAScanReads(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, _, _, _ := readBefore(t, pool, offsetFilm(t))
	reader.Locations[0].ReadLimit = 100_000_000
	scanRunning(t, pool)
	var fill startTimesFill
	t.Cleanup(fill.release)
	if films := fillDue(t, reader, &fill); films != 0 {
		t.Fatal("the fill read while a scan read the library")
	}
	if !filling(t, pool) {
		t.Fatal("speculative reads are not told that the fill is waiting")
	}
	run(t, pool, `DELETE FROM scans WHERE worker = 'another'`)
	if films := fillDue(t, reader, &fill); films != 1 {
		t.Fatalf("the fill took %d films once the scan ended, want 1", films)
	}
}

func TestTheFillWaitsWhilePeopleWatch(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, _, _, _ := readBefore(t, pool, offsetFilm(t))
	run(t, pool, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, output_version, state)
		VALUES ('h', '{}', 'o', 0, 0, 1, 'queued')`)
	var fill startTimesFill
	t.Cleanup(fill.release)
	if films := fillDue(t, reader, &fill); films != 0 {
		t.Fatal("the fill read while a viewer's conversion waited")
	}
	run(t, pool, `DELETE FROM transcode_jobs`)
	// A viewer whose app has said nothing for a while is still taken to be there.
	playAnswered(t, pool)
	run(t, pool, `UPDATE playbacks SET ended_at = now() - interval '3 minutes'`)
	if films := fillDue(t, reader, &fill); films != 0 {
		t.Fatal("the fill read 3 minutes after a playback ended")
	}
	run(t, pool, `UPDATE playbacks SET ended_at = now() - interval '6 minutes'`)
	if films := fillDue(t, reader, &fill); films != 1 {
		t.Fatalf("the fill took %d films once the viewer's work ended, want 1", films)
	}
}
