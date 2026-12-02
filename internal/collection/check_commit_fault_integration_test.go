//go:build integration

package collection

// The database refusing to commit what a reader read. Every statement of the
// attempt is answered, so the reader can still give its leases back; only the
// commit is refused, as Postgres refuses one that breaks a deferred rule.
//
// Nothing here waits for a lease to lapse: a lease still held when the fault has
// cleared is expired by hand, and the reader then ends it as it ends any lapsed
// one. A build that gives the lease back at once has none to expire, and passes
// the same way. What this leaves out: a fault that also takes away the give-back
// can't be told from a worker that died, which the design records as a failed
// reading.

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// refusedCommits makes the database refuse, at commit, the end of any check or
// reading: a copy newly checked, or a reading newly read or failed. A statement
// that gives a lease back is answered. The returned function lets commits
// through again, and runs at the end of the test if it has not.
func refusedCommits(t *testing.T, pool *pgxpool.Pool) (clear func()) {
	t.Helper()
	run(t, pool, `CREATE FUNCTION refuse_commit() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'the database refuses the commit'; END $$`)
	run(t, pool, `CREATE CONSTRAINT TRIGGER refuse_check_commit AFTER UPDATE ON media_sources
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
		WHEN (NEW.checked_token IS NOT NULL AND OLD.checked_token IS DISTINCT FROM NEW.checked_token)
		EXECUTE FUNCTION refuse_commit()`)
	run(t, pool, `CREATE CONSTRAINT TRIGGER refuse_reading_commit AFTER UPDATE ON readings
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW
		WHEN (NEW.state IN ('read', 'failed') AND (OLD.state IS DISTINCT FROM NEW.state OR OLD.reader IS DISTINCT FROM NEW.reader))
		EXECUTE FUNCTION refuse_commit()`)
	armed := true
	clear = func() {
		if !armed {
			return
		}
		armed = false
		run(t, pool, "DROP TRIGGER refuse_check_commit ON media_sources")
		run(t, pool, "DROP TRIGGER refuse_reading_commit ON readings")
		run(t, pool, "DROP FUNCTION refuse_commit()")
	}
	t.Cleanup(clear)
	return clear
}

// leasesLapse has every lease the database still holds run out, as the time
// would, and has the reader end them as it does each time it looks for work.
func leasesLapse(t *testing.T, pool *pgxpool.Pool, reader *Reader) {
	t.Helper()
	for _, table := range []string{"media_sources", "readings"} {
		run(t, pool, "UPDATE "+table+" SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE worker IS NOT NULL")
	}
	if _, err := reader.next(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
}

// madeDue lets every wait the readers set run out.
func madeDue(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	run(t, pool, "UPDATE media_sources SET retry_at = clock_timestamp() - interval '1 second' WHERE retry_at IS NOT NULL")
	run(t, pool, "UPDATE readings SET retry_at = clock_timestamp() - interval '1 second' WHERE retry_at IS NOT NULL")
}

// A first read whose commit the database refuses leaves the film waiting to be
// read, not failed, and it is read once the database commits again.
func TestADatabaseThatRefusesTheCommitOfAFirstReadLeavesTheFilmToBeReadAgain(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, copies := listedFilm(t, pool, shortFilm(t), "film.mkv")
	ctx := context.Background()
	clear := refusedCommits(t, pool)

	job, err := reader.claimFirstRead(ctx)
	if err != nil || job == nil {
		t.Fatalf("claiming the first read: %v, %v", job, err)
	}
	reader.check(ctx, *job)
	clear()
	leasesLapse(t, pool, reader)

	if !holds(t, pool, `NOT EXISTS (SELECT 1 FROM readings
		WHERE state <> 'waiting' OR reason IS NOT NULL OR failed_limit IS NOT NULL OR worker IS NOT NULL OR attempts <> 0)`) {
		t.Error("the database's refusal to commit is recorded against the film's reading")
	}
	if !holds(t, pool, "(SELECT reason IS NULL AND worker IS NULL AND checked_token IS NULL FROM media_sources WHERE id = $1::uuid)", copies[0]) {
		t.Error("the database's refusal to commit is recorded on the copy, or left it checked or leased")
	}

	madeDue(t, pool)
	takeEverythingDue(t, reader)
	if !holds(t, pool, "EXISTS (SELECT 1 FROM checked_sources WHERE id = $1::uuid AND reading_state = 'read')", copies[0]) {
		t.Error("the film was not read once the database committed again")
	}
}

// A check of content already read, whose commit the database refuses, leaves the
// copy unchecked with nothing recorded on it or on the reading it was to share,
// and it is checked once the database commits again.
func TestADatabaseThatRefusesTheCommitOfACheckLeavesTheCopyToBeCheckedAgain(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, copies := listedFilm(t, pool, shortFilm(t), "film.mkv", "twin.mkv")
	ctx := context.Background()

	first, err := reader.claimFirstRead(ctx)
	if err != nil || first == nil {
		t.Fatalf("claiming the first read: %v, %v", first, err)
	}
	reader.check(ctx, *first)
	var reading string
	if err := pool.QueryRow(ctx, "SELECT reading_id::text FROM media_sources WHERE id = $1::uuid", first.sourceID).Scan(&reading); err != nil {
		t.Fatalf("the first read was not committed: %v", err)
	}
	other := copies[0]
	if first.sourceID == other {
		other = copies[1]
	}

	clear := refusedCommits(t, pool)
	job, err := reader.claimCheck(ctx, false)
	if err != nil || job == nil || job.sourceID != other {
		t.Fatalf("claiming the check of the other copy: %v, %v", job, err)
	}
	reader.check(ctx, *job)
	clear()
	leasesLapse(t, pool, reader)

	if !holds(t, pool, "(SELECT reason IS NULL AND worker IS NULL AND checked_token IS NULL FROM media_sources WHERE id = $1::uuid)", other) {
		t.Error("the database's refusal to commit is recorded on the copy, or left it checked or leased")
	}
	if !holds(t, pool, "(SELECT state = 'read' AND reason IS NULL AND worker IS NULL FROM readings WHERE id = $1::uuid)", reading) {
		t.Error("the database's refusal to commit is recorded against the film's reading")
	}

	madeDue(t, pool)
	takeEverythingDue(t, reader)
	if !holds(t, pool, "EXISTS (SELECT 1 FROM checked_sources WHERE id = $1::uuid AND reading_id = $2::uuid)", other, reading) {
		t.Error("the copy was not checked once the database committed again")
	}
}

// A film read again by a newer reader keeps what was read, whose commit the
// database refuses: nothing is recorded against it, and it is read again.
func TestADatabaseThatRefusesTheCommitOfARereadLeavesTheFilmToBeReadAgain(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, copies := listedFilm(t, pool, shortFilm(t), "film.mkv")
	ctx := context.Background()
	takeEverythingDue(t, reader)
	var reading string
	if err := pool.QueryRow(ctx, "SELECT reading_id::text FROM media_sources WHERE id = $1::uuid", copies[0]).Scan(&reading); err != nil {
		t.Fatalf("the film was not read first: %v", err)
	}
	// An older reader concluded it.
	run(t, pool, "UPDATE readings SET reader = 0, claimed_reader = 0 WHERE id = $1::uuid", reading)

	clear := refusedCommits(t, pool)
	job, err := reader.claim(ctx)
	if err != nil || job == nil {
		t.Fatalf("claiming the reread: %v, %v", job, err)
	}
	reader.read(ctx, *job)
	clear()
	leasesLapse(t, pool, reader)

	if !holds(t, pool, "(SELECT state = 'read' AND reason IS NULL AND failed_limit IS NULL AND worker IS NULL AND reader = 0 FROM readings WHERE id = $1::uuid)", reading) {
		t.Error("the database's refusal to commit is recorded against the film's reading")
	}
	if !holds(t, pool, "(SELECT reason IS NULL FROM media_sources WHERE id = $1::uuid)", copies[0]) {
		t.Error("the database's refusal to commit is recorded on the copy")
	}

	madeDue(t, pool)
	takeEverythingDue(t, reader)
	if !holds(t, pool, "(SELECT state = 'read' AND reader = $2 FROM readings WHERE id = $1::uuid)", reading, readerVersion) {
		t.Error("the film was not read again once the database committed again")
	}
}
