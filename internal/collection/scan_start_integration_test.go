//go:build integration

package collection_test

import (
	"regexp"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

var (
	startedAtStart   = regexp.MustCompile(`(?m)^Scan \S+ started: at start\.$`)
	startedOnRequest = regexp.MustCompile(`(?m)^Scan \S+ started: on request\.$`)
	waitingLine      = regexp.MustCompile(`(?m)^Scan \S+ is waiting to run since .+\.$`)
	disagreeLine     = regexp.MustCompile(`(?m)^Scan \S+ is waiting: running workers declare different films locations\. Give every worker the same locations\.$`)
)

// expectWorkerSays checks that the worker's output matches pattern.
func expectWorkerSays(pattern *regexp.Regexp) op {
	return func(scene *scenario) {
		scene.t.Helper()
		if !pattern.MatchString(scene.worker.Out().String()) {
			scene.t.Errorf("the worker's output has no line matching %s; its output:\n%s", pattern, scene.worker.Out().String())
		}
	}
}

// TestAFileInADeclaredPlaceIsATitleWhenTheWorkerStarts checks that the scan at
// the worker's start lists a film kept in the declared place.
func TestAFileInADeclaredPlaceIsATitleWhenTheWorkerStarts(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	runSteps(t, deploy,
		put("films", "Start Film (2001).mkv", content("start", 4096)),
		startWorker(),
		expectWorkerSays(startedAtStart),
		expectTitles(film("Start Film", 2001, "", "", "")),
	)
}

// TestAScanRunsWhenTheOperatorAsksAndListsWhatIsNewer checks that a scan the
// operator requests lists a file added after the worker's start.
func TestAScanRunsWhenTheOperatorAsksAndListsWhatIsNewer(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	runSteps(t, deploy,
		startWorker(),
		put("films", "Request Film (2001).mkv", content("request", 4096)),
		scanNow(),
		expectWorkerSays(startedOnRequest),
		expectTitles(film("Request Film", 2001, "", "", "")),
	)
}

// TestAScanRequestWithNoWorkerIsKeptWaiting checks that a request made while no
// worker runs says it waits, and that the next worker runs it.
func TestAScanRequestWithNoWorkerIsKeptWaiting(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	code, out := deploy.request()
	if code != 0 || !waitingLine.MatchString(out) {
		t.Fatalf("a request with no worker running: exit %d, want 0 with a waiting line; output:\n%s", code, out)
	}
	worker := deploy.worker()
	deploy.awaitFinished(worker, 1)
	if rows := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans"); rows != 1 {
		t.Errorf("%d scan rows after the start and the waiting request; want one scan", rows)
	}
}

// TestWorkersThatDeclareDifferentLocationsStartAndWaitWithoutHiding checks the
// rollout of a location: a worker that declares another films location still
// starts, its scan waits, and nothing is hidden while the workers disagree.
func TestWorkersThatDeclareDifferentLocationsStartAndWaitWithoutHiding(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Rollout One (2001).mkv", content("one", 2048))
	deploy.put("films", "Rollout Two (2001).mkv", content("two", 2048))
	first := deploy.worker()
	deploy.awaitFinished(first, 1)

	deploy.disk("extra")
	second := deploy.worker()
	deploy.remove("films", "Rollout Two (2001).mkv")
	if code, out := deploy.request(); code != 0 {
		t.Fatalf("scan request exited %d:\n%s", code, out)
	}
	servertest.WaitUntil(t, "the waiting line of a scan the workers disagree on", func() bool {
		return disagreeLine.MatchString(first.Out().String()) || disagreeLine.MatchString(second.Out().String())
	})
	if hidden := filesIn(deploy, "hidden"); len(hidden) != 0 {
		t.Errorf("%d files are hidden while the workers disagree; want none. Rows: %v", len(hidden), deploy.files())
	}
}

// Workers whose places among the workers were taken from them, as a worker
// that lost its connection finds, take them again still declaring their films
// locations: workers that declare different ones still make the scan wait.
func TestWorkersThatRetakeTheirPlacesStillDeclareTheirLocations(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Rollout One (2001).mkv", content("one", 2048))
	first := deploy.worker()
	deploy.awaitFinished(first, 1)
	deploy.disk("extra")
	second := deploy.worker()
	servertest.WaitUntil(t, "both workers to take their places", func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM transcode_nodes WHERE roles = 'worker' AND locked") == 2
	})

	// Only what they say from here counts: the second worker's own start may already have waited.
	firstSaid, secondSaid := len(first.Out().String()), len(second.Out().String())
	servertest.RunSQL(t, deploy.db.Name, "DELETE FROM transcode_nodes WHERE roles = 'worker'")
	servertest.WaitUntil(t, "both workers to take their places again", func() bool {
		return servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM transcode_nodes WHERE roles = 'worker' AND locked") == 2
	})
	if code, out := deploy.request(); code != 0 {
		t.Fatalf("scan request exited %d:\n%s", code, out)
	}
	servertest.WaitUntil(t, "the waiting line of a scan the workers disagree on", func() bool {
		return disagreeLine.MatchString(first.Out().String()[firstSaid:]) || disagreeLine.MatchString(second.Out().String()[secondSaid:])
	})
}

// filesIn returns the stored file rows in state.
func filesIn(deploy *rig, state string) []fileRow {
	var out []fileRow
	for _, file := range deploy.files() {
		if file.State == state {
			out = append(out, file)
		}
	}
	return out
}

// TestConcurrentScanRequestsQueueOneWaitingScan starts three scan requests at
// once, and holds each one inside its insert of the waiting row until all three
// are there. Then one scan waits, whatever order they insert in.
func TestConcurrentScanRequestsQueueOneWaitingScan(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	const requests = 3
	release := holdScanRequests(t, deploy.db)
	env := deploy.env()
	var processes []*servertest.Process
	for range requests {
		processes = append(processes, servertest.Start(t, env, "scan", "request", "--config", deploy.config()))
	}
	servertest.WaitUntil(t, "all three requests held at their insert", func() bool {
		return servertest.WaitingOnAdvisory(t, deploy.db.Name) == requests
	})
	release()
	for _, process := range processes {
		if code := process.ExitCode(t); code != 0 {
			t.Errorf("a concurrent request exited %d:\n%s", code, process.Out().String())
		}
	}
	if waiting := servertest.CountRows(t, deploy.db.Name, "SELECT count(*) FROM scans WHERE state = 'waiting'"); waiting != 1 {
		t.Errorf("%d waiting scans after three concurrent requests; want one", waiting)
	}
}

// holdLock is the advisory lock the check holds to stop scan requests at their insert.
const holdLock = 730202

// holdScanRequests makes every insert of a waiting scan wait until the returned
// release runs. The trigger is dropped when the check ends.
func holdScanRequests(t *testing.T, db servertest.Database) (release func()) {
	t.Helper()
	servertest.RunSQL(t, db.Name, `
CREATE FUNCTION hold_scan_requests() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  PERFORM pg_advisory_lock(730202);
  PERFORM pg_advisory_unlock(730202);
  RETURN NEW;
END $$;
CREATE TRIGGER hold_scan_requests BEFORE INSERT ON scans FOR EACH ROW EXECUTE FUNCTION hold_scan_requests();`)
	t.Cleanup(func() {
		servertest.RunSQL(t, db.Name, "DROP TRIGGER IF EXISTS hold_scan_requests ON scans; DROP FUNCTION IF EXISTS hold_scan_requests();")
	})
	holder := servertest.Connect(t, db.Name)
	t.Cleanup(func() { holder.Close(t.Context()) })
	if _, err := holder.Exec(t.Context(), "SELECT pg_advisory_lock($1)", holdLock); err != nil {
		t.Fatal(err)
	}
	return func() {
		if _, err := holder.Exec(t.Context(), "SELECT pg_advisory_unlock($1)", holdLock); err != nil {
			t.Fatal(err)
		}
	}
}

// TestScanCommandsRefuseADatabaseNoWorkerHasMigrated checks that a scan command
// on a database no worker has migrated is refused and sets nothing up, and that
// the same request is queued once the database is migrated.
func TestScanCommandsRefuseADatabaseNoWorkerHasMigrated(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	code, out := deploy.request()
	if code == 0 || !strings.HasPrefix(out, "Not started:") {
		t.Errorf("a request on an unmigrated database: exit %d; want a Not started refusal. Output:\n%s", code, out)
	}
	if tables := servertest.TablesIn(t, deploy.db.Name); len(tables) != 0 {
		t.Errorf("the refused request left tables behind: %v", tables)
	}
	deploy.migrate()
	code, out = deploy.request()
	if code != 0 || !waitingLine.MatchString(out) {
		t.Errorf("a request on a migrated database: exit %d; want 0 and a waiting line. Output:\n%s", code, out)
	}
}

// TestAScanRequestNamesOnlyDeclaredFilmsLocationsToBeGone checks that --gone
// refuses the made location, which is not a films location.
func TestAScanRequestNamesOnlyDeclaredFilmsLocationsToBeGone(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	code, out := deploy.request("made")
	want := "Not started: made is not a declared films location."
	if code == 0 || !strings.Contains(out, want) {
		t.Errorf("--gone made: exit %d; want exit non-zero and the line %q. Output:\n%s", code, want, out)
	}
}

// TestAWorkerThatMakesToAnotherPlaceIsRefusedWhileOneRuns checks that a worker
// whose made location differs from a live worker's is refused at its start.
func TestAWorkerThatMakesToAnotherPlaceIsRefusedWhileOneRuns(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	deploy.migrate()
	first := deploy.worker()
	deploy.awaitFinished(first, 1)
	deploy.disk("othermade")
	deploy.setMade("othermade")
	second := servertest.Start(t, deploy.env(), "worker", "--config", deploy.config())
	code := second.ExitCode(t)
	want := "Not started: a running worker declares a different made location. Moving the made location means stopping every worker."
	if code == 0 || !strings.Contains(second.Out().String(), want) {
		t.Errorf("a worker with another made location: exit %d; want the refusal %q. Output:\n%s", code, want, second.Out().String())
	}
}
