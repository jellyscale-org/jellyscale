//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// scalarString is one string a statement returns, from the installation's database.
func scalarString(t *testing.T, database, statement string, args ...any) string {
	t.Helper()
	conn := servertest.Connect(t, database)
	defer conn.Close(context.Background())
	var value string
	if err := conn.QueryRow(context.Background(), statement, args...).Scan(&value); err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
	return value
}

// A re-encode too heavy for one worker is admitted on two, each with 0.65 of its cost free, and a seek a player makes
// is a new sample, never a film that fell behind. The warning window is 20 s and no check shortens it: a report whose
// sample holds the film under the window ends the playback, and one inside the window does not. The cause the report
// writes decides what the next Play says: the machines were too slow, or the made location was.

// request is a phone that plays H.264 and AAC, so a 4K HDR film is re-encoded for it.
func reencodeRequest(deploy *rig, name string) map[string]any {
	return map[string]any{"titleId": deploy.filmID(name), "device": mp4Browser()}
}

// streamHash is the hash of the picture's re-encode in the playback's stored plan.
func (deploy *rig) streamHash(playing converted) string {
	deploy.t.Helper()
	return scalarString(deploy.t, deploy.db.Name, `SELECT plan->'streams'->'p'->>'hash' FROM playbacks WHERE id = $1::uuid`, playing.ID)
}

// ownJob is the playback's film's own job, and the worker it runs on.
func (deploy *rig) ownJob(playing converted) (id int, worker string) {
	deploy.t.Helper()
	hash := deploy.streamHash(playing)
	id = deploy.count(`SELECT id FROM transcode_jobs WHERE spec_hash = $1 AND NOT helper ORDER BY id DESC LIMIT 1`, hash)
	worker = scalarString(deploy.t, deploy.db.Name, `SELECT COALESCE(worker, '') FROM transcode_jobs WHERE id = $1`, id)
	return id, worker
}

// sample writes what a report would have found: the film made, and when.
func (deploy *rig) sample(playing converted, madeMs int, ago time.Duration) {
	deploy.t.Helper()
	deploy.sql(`UPDATE playbacks SET made_ms = $2, made_at = now() - make_interval(secs => $3) WHERE id = $1::uuid`,
		playing.ID, madeMs, ago.Seconds())
}

// forcedRows replaces the play's job rows with the made range a report is to find: one own row up to segment next, and
// when helper, one on the other worker. The play's own job is cancelled first, so the worker cannot move the range the
// check wrote. It returns the own row's id and the two workers it is on, as the end's record will name them.
func (deploy *rig) forcedRows(playing converted, next int, helper bool, slowCause string) (id int, own, other string) {
	deploy.t.Helper()
	hash := deploy.streamHash(playing)
	deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now()
		WHERE spec_hash = $1 AND state IN ('queued', 'running')`, hash)
	own = scalarString(deploy.t, deploy.db.Name, `SELECT id FROM transcode_nodes WHERE roles = 'worker' AND (cores > 0 OR slots > 0) ORDER BY id LIMIT 1`)
	other = deploy.otherWorker(own)
	deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, helper, output_version,
			state, worker, lease_expires_at, cost, generation, slow_cause)
		SELECT spec_hash, spec, 'forced', 0, $2, false, output_version, 'running', $3,
			now() + interval '1 hour', cost, generation, $4
		FROM transcode_jobs WHERE spec_hash = $1 ORDER BY id DESC LIMIT 1`, hash, next, own, slowCause)
	id = deploy.count(`SELECT id FROM transcode_jobs WHERE spec_hash = $1 AND NOT helper ORDER BY id DESC LIMIT 1`, hash)
	if helper {
		deploy.sql(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, helper, output_version,
				state, worker, lease_expires_at, cost, generation)
			SELECT spec_hash, spec, 'helper', 12, 16, true, output_version, 'running', $2,
				now() + interval '1 hour', cost, generation FROM transcode_jobs WHERE id = $1`, id, other)
	}
	return id, own, other
}

// otherWorker is the id of a worker that is not own, as the cluster has it, or "" when it has only one.
func (deploy *rig) otherWorker(own string) string {
	deploy.t.Helper()
	return scalarString(deploy.t, deploy.db.Name, `SELECT COALESCE((SELECT id FROM transcode_nodes WHERE roles = 'worker' AND (cores > 0 OR slots > 0) AND id <> $1 ORDER BY id LIMIT 1), '')`, own)
}

// stoppedJobs takes the ended play's job rows out of the cluster's count, as a job that ends does, so the next Play
// sees the room it would have.
func (deploy *rig) stoppedJobs(playing converted) {
	deploy.t.Helper()
	deploy.sql(`UPDATE transcode_jobs SET state = 'cancelled', ended_at = now()
		WHERE spec_hash = $1 AND state IN ('queued', 'running')`, deploy.streamHash(playing))
}

// live says whether the playback has not ended.
func (deploy *rig) live(playing converted) bool {
	return deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL`, playing.ID) == 1
}

// A 4K HDR film nothing one worker holds is admitted on two workers, which say so in the decision line, and a seek is
// not read as a film that fell behind: the picture goes on and the whole film is delivered.
func TestASharedPlayIsAdmittedOnAPairAndASeekDoesNotEndIt(t *testing.T) {
	deploy := started(t, map[string][]byte{"Steep Tide (2004).mp4": hdr4k(t, "pq", 56)},
		withSeams("JELLYSCALE_TEST_WORKER_CORES=2.72"))
	deploy.anotherWorker("JELLYSCALE_TEST_WORKER_CORES=2.72")
	request := reencodeRequest(deploy, "Steep Tide")
	playing := deploy.playedConverted(request)
	how, capacities := deploy.admissionLine()
	if how != "shared" || !slices.Equal(capacities, []float64{2.72, 2.72}) {
		t.Errorf("the decision line says how=%q with capacities %v, want shared with both workers' 2.72", how, capacities)
	}
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", got.status, got.body)
	}
	hash := deploy.streamHash(playing)
	made := func() int {
		return deploy.count(`SELECT COALESCE(MAX(next_segment), 0) FROM transcode_jobs WHERE spec_hash = $1`, hash)
	}
	// The viewer reports at production's 10 s interval, and the sample written before it holds the film far ahead, so
	// no report but the seek's is judged.
	deploy.sample(playing, 60000, 0)
	if got := deploy.report(deploy.credential, playing.ID, 0); got.status != http.StatusNoContent {
		t.Fatalf("a report while the film is made ahead: %d %s", got.status, got.body)
	}
	time.Sleep(10 * time.Second)
	deploy.sample(playing, 60000, 0)
	if got := deploy.report(deploy.credential, playing.ID, 0); got.status != http.StatusNoContent {
		t.Fatalf("the second report: %d %s", got.status, got.body)
	}
	servertest.WaitUntil(t, "the shared play to make 24 s of film", func() bool { return made() >= 6 })

	// The seek: 28 s, more than the 20 s window past the position last reported. Its sample holds 8 s made, a window
	// earlier, so a build that judges it finds the position past the made end and a fifth of real time made.
	deploy.sample(playing, 8000, 20*time.Second)
	if got := deploy.report(deploy.credential, playing.ID, 28000); got.status != http.StatusNoContent {
		t.Fatalf("a seek is read as a fall-behind: %d %s", got.status, got.body)
	}
	if !deploy.live(playing) {
		t.Fatal("the seek ended the playback")
	}
	// The viewer takes the film on past the seek, so the run from the seek's segment has 20 s of film ahead of it.
	for n := 8; n <= 12; n++ {
		if got := deploy.segment(playing, names[n]); got.status != http.StatusOK {
			t.Fatalf("segment %d after the seek: %d %s", n-1, got.status, got.body)
		}
	}
	for i := 0; i < 2; i++ {
		deploy.sample(playing, 52000, 0)
		if got := deploy.report(deploy.credential, playing.ID, 28000); got.status != http.StatusNoContent {
			t.Fatalf("post-seek report %d: %d %s", i, got.status, got.body)
		}
		if got := deploy.segment(playing, names[8]); got.status != http.StatusOK {
			t.Fatalf("post-seek segment %d: %d %s", i, got.status, got.body)
		}
		if i == 0 {
			time.Sleep(10 * time.Second)
		}
	}
	if !deploy.live(playing) {
		t.Fatal("the playback ended without falling behind")
	}
	for _, name := range deploy.segmentNames(playing) {
		if got := deploy.segment(playing, name); got.status != http.StatusOK {
			t.Fatalf("%s: %d %s", name, got.status, got.body)
		}
	}
	if strings.Contains(deploy.logs(), "a conversion fell behind") {
		t.Error("a seek or a report inside the window wrote a fall-behind line")
	}
}

// A report whose sample first finds the film under the 20 s window and the rate under real time across it ends the
// playback with conversion-stopped, while pieces are still stored ahead of the reported position; the line says the
// machines were the cause, and the next Play of the same pair is machines-too-slow.
func TestAReportThatFindsTheFilmBehindEndsItAndTheSamePairIsTooSlow(t *testing.T) {
	deploy := started(t, map[string][]byte{"Falling Tide (2004).mp4": hdr1080(t, "navy", 40)},
		withSeams("JELLYSCALE_TEST_WORKER_CORES=1.5"))
	deploy.anotherWorker("JELLYSCALE_TEST_WORKER_CORES=1.5")
	request := reencodeRequest(deploy, "Falling Tide")
	playing := deploy.playedConverted(request)
	if got := deploy.segment(playing, deploy.segmentNames(playing)[1]); got.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", got.status, got.body)
	}
	before := strings.Count(deploy.logs(), "a conversion fell behind")
	// 16 s made, 8 s of it in the window: under the window ahead, and 0.4 times real time across it. A helper on the
	// other worker makes the record name the pair.
	deploy.forcedRows(playing, 4, true, "")
	deploy.sample(playing, 8000, 20*time.Second)
	wantRefused(t, "the report that finds the film behind", deploy.report(deploy.credential, playing.ID, 0),
		http.StatusGone, "conversion-stopped", "play-again")
	if after := strings.Count(deploy.logs(), "a conversion fell behind"); after != before+1 {
		t.Errorf("%d warning lines were written, want exactly one", after-before)
	}
	if got := deploy.fellBehindCause(); got != "machine" {
		t.Errorf("the line says the cause is %q, want the machines were the cause", got)
	}
	if got := scalarString(t, deploy.db.Name, `SELECT slow_cause FROM spec_generations WHERE spec_hash = $1`, deploy.streamHash(playing)); got != "machine" {
		t.Errorf("the record says %q, want machine", got)
	}
	deploy.stoppedJobs(playing)
	deploy.sql(`UPDATE transcode_nodes SET cores = 1.5 WHERE roles = 'worker'`)
	wantRefused(t, "the same pair played again", deploy.play(deploy.credential, request),
		http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
}

// A report whose end the made location caused is recorded as the store's, and the next Play answers
// cannot-convert-now, never machines-too-slow; a made location that has recovered after the window plays.
func TestAReportThatFindsTheMadeLocationBehindAnswersCannotConvertNow(t *testing.T) {
	deploy := started(t, map[string][]byte{"Silting Tide (2004).mp4": hdr1080(t, "maroon", 40)},
		withSeams("JELLYSCALE_TEST_WORKER_CORES=1.5"))
	deploy.anotherWorker("JELLYSCALE_TEST_WORKER_CORES=1.5")
	request := reencodeRequest(deploy, "Silting Tide")
	playing := deploy.playedConverted(request)
	if got := deploy.segment(playing, deploy.segmentNames(playing)[1]); got.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", got.status, got.body)
	}
	deploy.forcedRows(playing, 4, false, "store")
	deploy.sample(playing, 8000, 20*time.Second)
	wantRefused(t, "the report", deploy.report(deploy.credential, playing.ID, 0),
		http.StatusGone, "conversion-stopped", "play-again")
	if got := scalarString(t, deploy.db.Name, `SELECT slow_cause FROM spec_generations WHERE spec_hash = $1`, deploy.streamHash(playing)); got != "store" {
		t.Errorf("the record says %q, want store", got)
	}
	if got := deploy.fellBehindCause(); got != "store" {
		t.Errorf("the line says the cause is %q, want the made location", got)
	}
	deploy.stoppedJobs(playing)
	wantRefused(t, "Play at once", deploy.play(deploy.credential, request),
		http.StatusServiceUnavailable, "cannot-convert-now", "ask-operator")
	// The window passes and the made location is well again: the film is tried.
	deploy.sql(`UPDATE spec_generations SET slow_at = now() - interval '1 minute' WHERE spec_hash = $1`, deploy.streamHash(playing))
	deploy.stoppedJobs(playing)
	deploy.sql(`UPDATE transcode_nodes SET cores = 1.5 WHERE roles = 'worker'`)
	if got := deploy.play(deploy.credential, request); got.status != http.StatusCreated {
		t.Errorf("a made location that has recovered: %d %s", got.status, got.body)
	}
}

// A sample inside the window ends nothing: the film is still being made, no segment is remade and the next request is
// 200. Seam: none; the sample is forced by writing the playback's made_ms/made_at, and the window stays 20 s.
func TestASampleInsideTheWindowDoesNotEndTheFilm(t *testing.T) {
	deploy := started(t, map[string][]byte{"Dipping Tide (2004).mp4": hdr1080(t, "teal", 20)},
		withSeams("JELLYSCALE_TEST_WORKER_CORES=4"))
	request := reencodeRequest(deploy, "Dipping Tide")
	playing := deploy.playedConverted(request)
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("the first segment: %d %s", got.status, got.body)
	}
	id, _, _ := deploy.forcedRows(playing, 4, false, "")
	// 8 s made, 10 s ago: under the window ahead, but the span is short of the 20 s window, so it is no judgement.
	deploy.sample(playing, 8000, 10*time.Second)
	if got := deploy.report(deploy.credential, playing.ID, 0); got.status != http.StatusNoContent {
		t.Fatalf("the report: %d %s", got.status, got.body)
	}
	if !deploy.live(playing) {
		t.Fatal("a dip shorter than the window ended the playback")
	}
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Errorf("the next request after a dip: %d %s", got.status, got.body)
	}
	if got := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE id = $1 AND state = 'running'`, id); got != 1 {
		t.Errorf("the film's own job is not still the one running (%d rows), so a segment was remade", got)
	}
	// It recovers: the film is made ahead again, and the same sample a window later is not a fall-behind.
	deploy.sql(`UPDATE transcode_jobs SET next_segment = 6 WHERE id = $1`, id)
	deploy.sample(playing, 24000, 0)
	if got := deploy.report(deploy.credential, playing.ID, 0); got.status != http.StatusNoContent {
		t.Fatalf("the recovering report: %d %s", got.status, got.body)
	}
	if !deploy.live(playing) {
		t.Fatal("a recovering film ended")
	}
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Errorf("the request after recovery: %d %s", got.status, got.body)
	}
}

// A shared play answers the same field names and nesting as a one-worker re-encode, and every reason or because it
// gives is a word the contract already publishes.
func TestASharedPlayAnswersWhatAOneWorkerPlayAnswers(t *testing.T) {
	shared := started(t, map[string][]byte{"Twin Tide (2004).mp4": hdr1080(t, "olive", 4)},
		withSeams("JELLYSCALE_TEST_WORKER_CORES=1.5"))
	shared.anotherWorker("JELLYSCALE_TEST_WORKER_CORES=1.5")
	alone := started(t, map[string][]byte{"Twin Tide (2004).mp4": hdr1080(t, "olive", 4)},
		withSeams("JELLYSCALE_TEST_WORKER_CORES=4"))
	var sharedAnswer, aloneAnswer map[string]any
	shared.decode(shared.play(shared.credential, reencodeRequest(shared, "Twin Tide")), http.StatusCreated, &sharedAnswer)
	alone.decode(alone.play(alone.credential, reencodeRequest(alone, "Twin Tide")), http.StatusCreated, &aloneAnswer)
	if diff := keysDiffer(sharedAnswer, aloneAnswer); diff != "" {
		t.Errorf("the shared answer's fields differ from a one-worker play's: %s", diff)
	}
	published := map[string]bool{"machines-too-slow": true, "machines-busy": true, "cannot-convert-now": true, "conversion-stopped": true}
	for _, answer := range []map[string]any{sharedAnswer, aloneAnswer} {
		for _, word := range reasonWords(answer) {
			if !published[word] {
				t.Errorf("the answer gives %q, which no contract entry publishes", word)
			}
		}
	}
}

// keysDiffer is the paths of fields one answer has and the other does not; array elements are one path.
func keysDiffer(a, b map[string]any) string {
	first, second := map[string]bool{}, map[string]bool{}
	collectKeys(a, "", first)
	collectKeys(b, "", second)
	var diff []string
	for path := range first {
		if !second[path] {
			diff = append(diff, "shared has "+path)
		}
	}
	for path := range second {
		if !first[path] {
			diff = append(diff, "one worker has "+path)
		}
	}
	return strings.Join(diff, "; ")
}

func collectKeys(value any, at string, into map[string]bool) {
	switch typed := value.(type) {
	case map[string]any:
		for name, child := range typed {
			path := name
			if at != "" {
				path = at + "." + name
			}
			into[path] = true
			collectKeys(child, path, into)
		}
	case []any:
		for _, child := range typed {
			collectKeys(child, at+"[]", into)
		}
	}
}

// reasonWords is every reason and because in the answer, at any depth.
func reasonWords(value any) (found []string) {
	switch typed := value.(type) {
	case map[string]any:
		for name, child := range typed {
			if word, ok := child.(string); ok && (name == "reason" || name == "because") {
				found = append(found, word)
			}
			found = append(found, reasonWords(child)...)
		}
	case []any:
		for _, child := range typed {
			found = append(found, reasonWords(child)...)
		}
	}
	return found
}

// A film refused because no pair of workers has a share free answers machines-busy, so a viewer retries rather than
// being told no machine can make it (D-20261208-capacity-at-play); only a pair that had the room and fell behind answers
// machines-too-slow. No field, reason or action is added: both are already published.
func TestAPairWithNoRoomIsBusyAndAPairThatFellBehindIsTooSlow(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Busy Tide (2004).mp4": hdr1080(t, "teal", 40),
		"Slow Tide (2004).mp4": hdr1080(t, "plum", 40),
	}, withSeams("JELLYSCALE_TEST_WORKER_CORES=1.5"))
	deploy.anotherWorker("JELLYSCALE_TEST_WORKER_CORES=1.5")
	busy := reencodeRequest(deploy, "Busy Tide")
	playing := deploy.playedConverted(busy)
	if got := deploy.segment(playing, deploy.segmentNames(playing)[1]); got.status != http.StatusOK {
		t.Fatalf("the first film's first segment: %d %s", got.status, got.body)
	}
	// The first film's shared play holds a share on both workers, so a second heavy film has no pair with a share free.
	deploy.forcedRows(playing, 4, true, "")
	got := deploy.play(deploy.credential, reencodeRequest(deploy, "Slow Tide"))
	wantRefused(t, "a second film while the pair is taken", got, http.StatusServiceUnavailable, "machines-busy", "retry")
	if got.header.Get("Retry-After") == "" {
		t.Error("machines-busy came without a Retry-After")
	}
	// The pair had the room and fell behind: that is machines-too-slow, not busy.
	deploy.sample(playing, 8000, 20*time.Second)
	wantRefused(t, "the report that finds the film behind", deploy.report(deploy.credential, playing.ID, 0),
		http.StatusGone, "conversion-stopped", "play-again")
	deploy.stoppedJobs(playing)
	wantRefused(t, "the pair that had the room and fell behind", deploy.play(deploy.credential, busy),
		http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
}

// admissionLine is the decision line the role wrote for an admitted conversion: how it was held, and the workers'
// capacities.
func (deploy *rig) admissionLine() (how string, capacities []float64) {
	deploy.t.Helper()
	for _, line := range strings.Split(deploy.logs(), "\n") {
		var record struct {
			Message    string    `json:"msg"`
			How        string    `json:"how"`
			Capacities []float64 `json:"capacities"`
		}
		if json.Unmarshal([]byte(line), &record) != nil || record.Message != "a conversion was admitted" {
			continue
		}
		how, capacities = record.How, record.Capacities
	}
	return how, capacities
}

// fellBehindCause is the cause the last fall-behind line the roles wrote gives: machine or store.
func (deploy *rig) fellBehindCause() string {
	deploy.t.Helper()
	cause := ""
	for _, line := range strings.Split(deploy.logs(), "\n") {
		var record struct {
			Message string `json:"msg"`
			Cause   string `json:"cause"`
		}
		if json.Unmarshal([]byte(line), &record) == nil && record.Message == "a conversion fell behind real time and its playback ended" {
			cause = record.Cause
		}
	}
	return cause
}
