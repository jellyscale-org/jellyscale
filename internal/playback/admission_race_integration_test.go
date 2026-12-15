//go:build integration

package playback_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// playAnswerTo sends Play to the api at base and returns the raw HTTP answer so
// a test can assert either 201 or a refusal and its headers.
func playAnswerTo(t *testing.T, base, credential string, request map[string]any) answer {
	t.Helper()
	body, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	asked, err := http.NewRequest(http.MethodPost, base+"/api/v1/playbacks", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	asked.Header.Set("Content-Type", "application/json")
	asked.Header.Set("Authorization", "Bearer "+credential)
	return do(t, asked)
}

func wantRetryAfter(t *testing.T, what string, got answer) {
	t.Helper()
	raw := got.header.Get("Retry-After")
	seconds, err := strconv.Atoi(raw)
	if err != nil || seconds <= 0 {
		t.Errorf("%s: Retry-After %q, want a positive integer", what, raw)
	}
}

// Two concurrent Plays that cannot both fit on one worker must not both be
// answered 201 before either client fetches its first media segment. The first
// Play is held at its playbacks insert while the second Play runs against a
// second api replica: the first reserves the worker's capacity and answers 201,
// the second is refused machines-busy with Retry-After and writes no playback,
// and a subsequent Play before the first viewer fetches media is also refused
// machines-busy. Once the first viewer fetches its first segment, its reserved
// job runs and serves it.
func TestConcurrentPlaysReserveCapacityBeforeFirstMediaRequest(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"First Tide (2004).mp4":  sdr360(t, "navy", 40),
		"Second Tide (2004).mp4": sdr360(t, "olive", 40),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))

	firstTitle := deploy.filmID("First Tide")
	secondTitle := deploy.filmID("Second Tide")
	secondUser := deploy.signInSecondPerson()

	firstProxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	firstReplica := deploy.apiReplica(firstProxy)
	secondReplica := deploy.apiReplica(nil)

	held := make(chan struct{})
	var once sync.Once
	release := firstProxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("INSERT INTO playbacks")) },
		func() { once.Do(func() { close(held) }) })
	t.Cleanup(release)

	firstAnsCh := make(chan answer, 1)
	go func() {
		firstAnsCh <- playAnswerTo(t, firstReplica, deploy.credential, map[string]any{
			"titleId": firstTitle,
			"device":  mp4Browser(),
		})
	}()
	<-held

	secondAnsCh := make(chan answer, 1)
	go func() {
		secondAnsCh <- playAnswerTo(t, secondReplica, secondUser, map[string]any{
			"titleId": secondTitle,
			"device":  mp4Browser(),
		})
	}()

	var secondAns answer
	gotSecond := false
	servertest.WaitUntil(t, "the second Play to wait on the first admission or answer", func() bool {
		select {
		case secondAns = <-secondAnsCh:
			gotSecond = true
			return true
		default:
		}
		return deploy.count(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = $1 AND wait_event_type = 'Lock' AND wait_event = 'advisory'`, deploy.db.Name) > 0
	})
	release()

	firstAns := <-firstAnsCh
	if !gotSecond {
		secondAns = <-secondAnsCh
	}

	if firstAns.status != http.StatusCreated {
		t.Fatalf("first Play: %d %s, want 201", firstAns.status, firstAns.body)
	}
	wantRefused(t, "interleaved second Play", secondAns, http.StatusServiceUnavailable, "machines-busy", "retry")
	wantRetryAfter(t, "interleaved second Play", secondAns)

	// Before the first playback makes any media request, a third Play for the
	// second film is still refused machines-busy with Retry-After.
	thirdAns := playAnswerTo(t, secondReplica, secondUser, map[string]any{
		"titleId": secondTitle,
		"device":  mp4Browser(),
	})
	wantRefused(t, "Play before first media request", thirdAns, http.StatusServiceUnavailable, "machines-busy", "retry")
	wantRetryAfter(t, "Play before first media request", thirdAns)

	if n := deploy.count(`SELECT count(*) FROM playbacks`); n != 1 {
		t.Errorf("%d playbacks recorded, want only the admitted first Play", n)
	}

	var playing converted
	if err := json.Unmarshal(firstAns.body, &playing); err != nil {
		t.Fatal(err)
	}
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("first playback segment: %d %s", got.status, got.body)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'cancelled'`); n != 0 {
		t.Errorf("%d cancelled jobs after first playback started, want 0", n)
	}
}

// Two concurrent shared-pair Plays that each need both workers cannot both be
// admitted before either fetches media: the first reserves the pair's shares,
// the second is refused machines-busy with Retry-After, and the first's media
// request runs its reserved job.
func TestConcurrentSharedPlaysReservePairCapacityBeforeFirstMediaRequest(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Shared One (2004).mp4": hdr360(t, "navy", 40),
		"Shared Two (2004).mp4": hdr360(t, "olive", 40),
	}, withOptions(rigOptions{workerCores: 1.65, maxProcs: 4}))
	deploy.anotherWorker(workerOptions{cores: 1.65, maxProcs: 4})

	firstTitle := deploy.filmID("Shared One")
	secondTitle := deploy.filmID("Shared Two")
	secondUser := deploy.signInSecondPerson()

	firstProxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	firstReplica := deploy.apiReplica(firstProxy)
	secondReplica := deploy.apiReplica(nil)

	held := make(chan struct{})
	var once sync.Once
	release := firstProxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("INSERT INTO playbacks")) },
		func() { once.Do(func() { close(held) }) })
	t.Cleanup(release)

	firstAnsCh := make(chan answer, 1)
	go func() {
		firstAnsCh <- playAnswerTo(t, firstReplica, deploy.credential, map[string]any{
			"titleId": firstTitle,
			"device":  mp4Browser(),
		})
	}()
	<-held

	secondAnsCh := make(chan answer, 1)
	go func() {
		secondAnsCh <- playAnswerTo(t, secondReplica, secondUser, map[string]any{
			"titleId": secondTitle,
			"device":  mp4Browser(),
		})
	}()

	var secondAns answer
	gotSecond := false
	servertest.WaitUntil(t, "the second shared Play to wait on the first admission or answer", func() bool {
		select {
		case secondAns = <-secondAnsCh:
			gotSecond = true
			return true
		default:
		}
		return deploy.count(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = $1 AND wait_event_type = 'Lock' AND wait_event = 'advisory'`, deploy.db.Name) > 0
	})
	release()

	firstAns := <-firstAnsCh
	if !gotSecond {
		secondAns = <-secondAnsCh
	}

	if firstAns.status != http.StatusCreated {
		t.Fatalf("first shared Play: %d %s, want 201", firstAns.status, firstAns.body)
	}
	wantRefused(t, "interleaved second shared Play", secondAns, http.StatusServiceUnavailable, "machines-busy", "retry")
	wantRetryAfter(t, "interleaved second shared Play", secondAns)
	if n := deploy.count(`SELECT count(*) FROM playbacks`); n != 1 {
		t.Errorf("%d playbacks recorded, want only the first shared Play", n)
	}

	var playing converted
	if err := json.Unmarshal(firstAns.body, &playing); err != nil {
		t.Fatal(err)
	}
	names := deploy.segmentNames(playing)
	if got := deploy.segment(playing, names[1]); got.status != http.StatusOK {
		t.Fatalf("first shared playback segment: %d %s", got.status, got.body)
	}
}

// A second viewer joining the same film and start before the first viewer
// fetches any segment is admitted without duplicating or stealing the reserved
// job, while a Play far from that start is refused machines-busy. Ending an
// unfetched Play with no joiner frees its reserved room immediately.
func TestJoinAndEndBeforeFirstMediaRequestRespectReservedJob(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Join Tide (2004).mp4":  sdr360(t, "navy", 40),
		"Other Tide (2004).mp4": sdr360(t, "olive", 40),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))

	joinTitle := deploy.filmID("Join Tide")
	otherTitle := deploy.filmID("Other Tide")
	secondUser := deploy.signInSecondPerson()

	first := deploy.playedConverted(map[string]any{"titleId": joinTitle, "startMs": 0, "device": mp4Browser()})
	// Join at the same start succeeds before the first viewer fetches media,
	// without inserting a second job.
	joined := deploy.playedConvertedAs(secondUser, map[string]any{"titleId": joinTitle, "startMs": 0, "device": mp4Browser()})
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'queued'`); n != 1 {
		t.Fatalf("%d queued jobs after join before media request, want 1", n)
	}

	// A different start on the same film cannot join and is refused machines-busy.
	far := deploy.play(secondUser, map[string]any{"titleId": joinTitle, "startMs": 32000, "device": mp4Browser()})
	wantRefused(t, "far start on same film", far, http.StatusServiceUnavailable, "machines-busy", "retry")
	wantRetryAfter(t, "far start on same film", far)

	// The joiner fetching first promotes the original job without stealing ownership.
	names := deploy.segmentNames(joined)
	if got := deploy.segment(joined, names[1]); got.status != http.StatusOK {
		t.Fatalf("joiner first segment: %d %s", got.status, got.body)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE owner = $1`, first.ID); n != 1 {
		t.Errorf("%d jobs owned by first playback after joiner promoted it, want 1", n)
	}
	if got := deploy.segment(first, names[1]); got.status != http.StatusOK {
		t.Fatalf("first playback segment: %d %s", got.status, got.body)
	}

	// End both playbacks and wait for the running job to stop.
	if got := deploy.end(deploy.credential, first.ID); got.status != http.StatusNoContent {
		t.Fatalf("end first: %d %s", got.status, got.body)
	}
	if got := deploy.end(secondUser, joined.ID); got.status != http.StatusNoContent {
		t.Fatalf("end joined: %d %s", got.status, got.body)
	}
	servertest.WaitUntil(t, "the joined job to stop", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state IN ('queued','running')`) == 0
	})

	// Ending an unfetched Play cancels its reserved job and frees capacity for another film.
	unfetched := deploy.playedConverted(map[string]any{"titleId": otherTitle, "device": mp4Browser()})
	wantRefused(t, "second film while unfetched Play holds reservation",
		deploy.play(secondUser, map[string]any{"titleId": joinTitle, "startMs": 32000, "device": mp4Browser()}),
		http.StatusServiceUnavailable, "machines-busy", "retry")
	if got := deploy.end(deploy.credential, unfetched.ID); got.status != http.StatusNoContent {
		t.Fatalf("end unfetched: %d %s", got.status, got.body)
	}
	admitted := deploy.playedConvertedAs(secondUser, map[string]any{"titleId": joinTitle, "startMs": 32000, "device": mp4Browser()})
	admittedNames := deploy.segmentNames(admitted)
	if got := deploy.segment(admitted, admittedNames[len(admittedNames)-1]); got.status != http.StatusOK {
		t.Fatalf("segment after unfetched Play ended: %d %s", got.status, got.body)
	}
}
