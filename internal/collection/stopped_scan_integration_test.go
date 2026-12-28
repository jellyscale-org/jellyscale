//go:build integration

package collection_test

import (
	"fmt"
	"regexp"
	"testing"
)

// stoppedLine is the worker's line for a scan that an error stopped.
var stoppedLine = regexp.MustCompile(`(?m)^Scan \S+ stopped: .+\.`)

// stopSQL makes an insert of a file row fail once the table holds 1200 rows. The
// scan's batches of 500 files each commit before the one that fails, which
// rolls back and stops the scan: the stop is forced at a known row, not timed.
const stopSQL = `
CREATE FUNCTION stop_scan_partway() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF (SELECT count(*) FROM media_sources) >= 1200 THEN
    RAISE EXCEPTION 'test: the scan is stopped partway';
  END IF;
  RETURN NEW;
END $$;
CREATE TRIGGER stop_scan_partway BEFORE INSERT ON media_sources FOR EACH ROW EXECUTE FUNCTION stop_scan_partway();`

const stopDropSQL = `
DROP TRIGGER IF EXISTS stop_scan_partway ON media_sources;
DROP FUNCTION IF EXISTS stop_scan_partway();`

// stoppedScan runs a scan over ten films and five thousand more, and waits until an
// error stops it partway. The last finished scan is the first one, of the ten.
// Local disk watching is turned off so the 5,000-file setup is not committed by
// targeted folder inspection before the forced-stop full scan runs.
func stoppedScan() []op {
	steps := append(filmSet("films", "St", 10),
		func(scene *scenario) { scene.deploy.setConfig("location.films.watch = off") },
		startWorker())
	for index := 1; index <= 5000; index++ {
		key := fmt.Sprintf("St Added %04d (2001).mkv", index)
		steps = append(steps, put("films", key, content(key, 1024)))
	}
	return append(steps,
		execSQL(stopSQL, stopDropSQL),
		requestOnly(),
		awaitWorkerSays(stoppedLine),
		dropSQL(stopDropSQL),
	)
}

// TestAScanStoppedByAnErrorHoldsNothingItAdded checks that a stopped scan's added
// files are not in the set the next scan decides from: losing more than half of
// the ten films the last finished scan left holds them.
func TestAScanStoppedByAnErrorHoldsNothingItAdded(t *testing.T) {
	steps := append(stoppedScan(),
		removeFilms("films", "St", 1, 6)...)
	steps = append(steps,
		scanWithoutReaders(),
		expectFiles("held", 6),
		expectFiles("hidden", 0),
	)
	onDiskFilms(t, steps...)
}

// TestAFileAStoppedScanAddedThenMissingIsHeld checks that a file a stopped scan
// added, and that is then gone, is held rather than hidden.
func TestAFileAStoppedScanAddedThenMissingIsHeld(t *testing.T) {
	steps := append(stoppedScan(), removeCommittedAddition("St Added "))
	steps = append(steps,
		scanWithoutReaders(),
		expectFiles("held", 1),
		expectFiles("hidden", 0),
	)
	onDiskFilms(t, steps...)
}
