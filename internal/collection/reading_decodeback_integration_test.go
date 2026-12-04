//go:build integration

package collection_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/testenv/servertest"
)

// storedBadly has the database keep chapters that nothing can decode, whenever
// an attempt stores a reading as read. Recording a failure is left alone.
const storedBadly = `
CREATE FUNCTION spoil_chapters() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.chapters := '{}';
  RETURN NEW;
END $$;
CREATE TRIGGER spoil_chapters BEFORE UPDATE OF state ON readings
  FOR EACH ROW WHEN (NEW.state = 'read') EXECUTE FUNCTION spoil_chapters();`

// Facts that would not decode are never kept as a reading: the film is recorded
// as unreadable and is read again, whether it had been read before or not.
func TestFactsThatDoNotDecodeAreNotKeptAndTheFilmIsReadAgain(t *testing.T) {
	for _, readBefore := range []bool{false, true} {
		t.Run(fmt.Sprintf("read before %v", readBefore), func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			key := "Spoiled (2001).mkv"
			deploy.put("films", key, smallFilm(t, ".mkv", "red"))
			deploy.migrate()
			if !readBefore {
				deploy.exec(storedBadly)
			}
			process := deploy.workerWith()
			deploy.awaitFinished(process, 1)
			if readBefore {
				deploy.awaitRead("films", key)
				deploy.exec(storedBadly)
				// An older reader read it, so it is read again.
				deploy.exec("UPDATE readings SET reader = 0")
				deploy.awaitNumber("second read of the film", 1,
					"SELECT count(*) FROM readings WHERE worker IS NULL AND (state <> 'read' OR reader <> 0)")
			}
			found := deploy.awaitReading("films", key)
			if found.State != "failed" || found.Reason != "read-failed" || found.TracksJSON != "" || found.ChaptersJSON != "" || found.LengthMs != nil {
				t.Fatalf("state %q, reason %q, tracks %q, chapters %q, length %v; want failed, read-failed and no facts",
					found.State, found.Reason, found.TracksJSON, found.ChaptersJSON, found.LengthMs)
			}
			if got := deploy.number("SELECT count(*) FROM readings WHERE retry_at IS NOT NULL AND worker IS NULL"); got != 1 {
				t.Fatalf("%d readings wait to be tried again, want the one that failed", got)
			}

			deploy.exec("DROP TRIGGER spoil_chapters ON readings")
			deploy.exec("UPDATE readings SET retry_at = clock_timestamp() - interval '1 second'")
			deploy.awaitNumber("reading of the film again", 1, "SELECT count(*) FROM readings WHERE state = 'read' AND worker IS NULL")
			host, port := servertest.PostgresAddress(t)
			pool, err := pgxpool.New(context.Background(), fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
				deploy.db.User, deploy.db.Password, host, port, deploy.db.Name))
			if err != nil {
				t.Fatal(err)
			}
			defer pool.Close()
			var title string
			if err := pool.QueryRow(context.Background(), "SELECT id::text FROM items").Scan(&title); err != nil {
				t.Fatal(err)
			}
			versions, err := collection.Versions(context.Background(), pool, title)
			if err != nil || len(versions) != 1 || versions[0].State != "read" || len(versions[0].Tracks) != 1 {
				t.Errorf("the versions are %+v (%v), want the film read", versions, err)
			}
		})
	}
}
