//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/store"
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
	// without inserting any more jobs.
	joined := deploy.playedConvertedAs(secondUser, map[string]any{"titleId": joinTitle, "startMs": 0, "device": mp4Browser()})
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'queued'`); n != 2 {
		t.Fatalf("%d queued jobs after join before media request, want the first viewer's picture and sound alone", n)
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
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE owner = $1`, first.ID); n != 2 {
		t.Errorf("%d jobs owned by first playback after joiner promoted it, want 2, picture and sound", n)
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

// withMadeS3Handler puts location.made in SeaweedFS behind an HTTP reverse
// proxy whose handler intercepts every request (GET, HEAD, PUT, etc.).
func withMadeS3Handler(t *testing.T, onReq func(http.ResponseWriter, *http.Request, *httputil.ReverseProxy)) rigOption {
	t.Helper()
	return func(deploy *rig) {
		var target objectStore
		for _, entry := range testenv.S3(t) {
			name, uri, _ := strings.Cut(entry, "=")
			if target.bucket == "" || name == "seaweedfs" {
				target = parseObjectStore(t, uri)
			}
		}
		if target.bucket == "" {
			t.Fatal("the integration tier started no S3 object store")
		}
		upstream, err := url.Parse(target.endpoint)
		if err != nil {
			t.Fatal(err)
		}
		proxy := httputil.NewSingleHostReverseProxy(upstream)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if onReq != nil {
				onReq(w, r, proxy)
				return
			}
			proxy.ServeHTTP(w, r)
		}))
		t.Cleanup(srv.Close)

		prefix := "made-" + servertest.RandomHex(t, 6)
		remote, err := store.NewS3(store.S3Location{
			Name: "made", Endpoint: target.endpoint, Bucket: target.bucket, Region: target.region,
			Prefix: prefix, AccessKeyID: target.key, SecretAccessKey: target.secret,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { emptyStore(t, remote) })

		deploy.lines = withoutPrefix(deploy.lines, "location.made.")
		deploy.lines = append(deploy.lines,
			"location.made.kind = s3",
			"location.made.endpoint = "+srv.URL,
			"location.made.bucket = "+target.bucket,
			"location.made.region = "+target.region,
			"location.made.prefix = "+prefix)
		deploy.env = append(deploy.env,
			"JELLYSCALE_LOCATION_MADE_ACCESS_KEY_ID="+target.key,
			"JELLYSCALE_LOCATION_MADE_SECRET_ACCESS_KEY="+target.secret)
	}
}

func execSQL(t *testing.T, deploy *rig, query string, args ...any) {
	t.Helper()
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// A live viewer whose first media request is delayed past the 6 s queueTimeout
// by a transient store failure must keep its reservation: WatchFirst and live
// Reports refresh its reservation lease, a second Play is still refused
// machines-busy with Retry-After, and once the store recovers the viewer
// promotes the same reserved row and plays without conversion-stopped.
func TestLiveViewerDelayedByStoreFailureKeepsReservationPastQueueTimeout(t *testing.T) {
	var failStore atomic.Bool
	deploy := started(t, map[string][]byte{
		"First Tide (2004).mp4":  sdr360(t, "navy", 40),
		"Second Tide (2004).mp4": sdr360(t, "olive", 40),
	},
		withOptions(rigOptions{workerCores: 2, maxProcs: 4}),
		withMadeS3Handler(t, func(w http.ResponseWriter, r *http.Request, proxy *httputil.ReverseProxy) {
			if failStore.Load() {
				http.Error(w, "made store temporarily unavailable", http.StatusInternalServerError)
				return
			}
			proxy.ServeHTTP(w, r)
		}),
	)

	firstTitle := deploy.filmID("First Tide")
	secondTitle := deploy.filmID("Second Tide")
	secondUser := deploy.signInSecondPerson()

	first := deploy.playedConverted(map[string]any{"titleId": firstTitle, "device": mp4Browser()})
	names := deploy.segmentNames(first)

	// Store fails while the viewer is delayed past the 6 s queueTimeout (inside the 30 s reserveTimeout).
	failStore.Store(true)
	execSQL(t, deploy, `UPDATE transcode_jobs SET created_at = now() - interval '7 seconds' WHERE owner = $1`, first.ID)

	// First segment request hits the failing store: WatchFirst refreshes the reservation and
	// HTTP answers 503 unavailable without ending playback or dropping the reserved job.
	if got := fetch(t, deploy.base, first.in(names[1]), nil); got.status != http.StatusServiceUnavailable {
		t.Fatalf("segment during transient store failure: %d %s, want 503 unavailable", got.status, got.body)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND state = 'queued' AND reserved`, first.ID); n != 2 {
		t.Fatalf("%d live reserved jobs after transient store failure, want the picture and the sound", n)
	}

	// Another Play cannot steal the cores while the first viewer's reservation is alive.
	refused := deploy.play(secondUser, map[string]any{"titleId": secondTitle, "device": mp4Browser()})
	wantRefused(t, "second Play while first viewer is delayed by store failure", refused, http.StatusServiceUnavailable, "machines-busy", "retry")
	wantRetryAfter(t, "second Play while first viewer is delayed by store failure", refused)

	// A live Report also refreshes the unfetched reservation before reserveTimeout elapses.
	execSQL(t, deploy, `UPDATE transcode_jobs SET created_at = now() - interval '25 seconds' WHERE owner = $1`, first.ID)
	if got := deploy.report(deploy.credential, first.ID, 0); got.status != http.StatusNoContent {
		t.Fatalf("live report while delayed: %d %s, want 204", got.status, got.body)
	}
	refusedAfterReport := deploy.play(secondUser, map[string]any{"titleId": secondTitle, "device": mp4Browser()})
	wantRefused(t, "second Play after live report refreshed reservation", refusedAfterReport, http.StatusServiceUnavailable, "machines-busy", "retry")
	wantRetryAfter(t, "second Play after live report refreshed reservation", refusedAfterReport)

	// Once the store recovers, the first viewer promotes the exact reserved row and plays cleanly.
	failStore.Store(false)
	if got := deploy.segment(first, names[1]); got.status != http.StatusOK {
		t.Fatalf("segment after store recovered: %d %s, want 200", got.status, got.body)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE owner = $1`, first.ID); n != 2 {
		t.Errorf("%d jobs for first playback, want 2 (the same reserved rows promoted)", n)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE state = 'cancelled'`); n != 0 {
		t.Errorf("%d cancelled jobs, want 0", n)
	}
	if got := deploy.report(deploy.credential, first.ID, 0); got.status != http.StatusNoContent {
		t.Fatalf("report after store recovery: %d %s, want 204", got.status, got.body)
	}
}

// If an unfetched Play truly goes dark past reserveTimeout and another Play
// takes the worker's cores, the first Play's late media request re-admits, finds
// no room, and is told to ask again, as for any machine that cannot be had yet:
// however often it asks, without inserting an unclaimable queued job or
// disturbing the second viewer.
// Seam: the second viewer's conversion is paced at real time, so it holds the
// cores throughout, and a held ask is answered after a second.
func TestExpiredReservationReAdmitsAndNeverQueuesUnclaimableJob(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"First Tide (2004).mp4":  sdr360(t, "navy", 40),
		"Second Tide (2004).mp4": sdr360(t, "olive", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4, ffmpegRate: "1", segmentHold: time.Second}))

	firstTitle := deploy.filmID("First Tide")
	secondTitle := deploy.filmID("Second Tide")
	secondUser := deploy.signInSecondPerson()

	first := deploy.playedConverted(map[string]any{"titleId": firstTitle, "device": mp4Browser()})
	firstNames := deploy.segmentNames(first)

	// Expire the first reservation past reserveTimeout.
	execSQL(t, deploy, `UPDATE transcode_jobs SET created_at = now() - interval '1 minute' WHERE owner = $1`, first.ID)

	// Second viewer is admitted and starts converting on the worker.
	second := deploy.playedConvertedAs(secondUser, map[string]any{"titleId": secondTitle, "device": mp4Browser()})
	secondNames := deploy.segmentNames(second)
	if got := deploy.segment(second, secondNames[1]); got.status != http.StatusOK {
		t.Fatalf("second viewer segment: %d %s", got.status, got.body)
	}

	// First viewer's late segment request re-admits and finds no room: it is told
	// to ask again, each time, without a second (unclaimable) job row.
	for range 2 {
		if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND state = 'running' AND kind <> 'audio'`, second.ID); n != 1 {
			t.Fatalf("%d conversions of the second viewer running, want 1 holding the cores", n)
		}
		late := fetch(t, deploy.base, first.in(firstNames[1]), nil)
		wantRefused(t, "late segment after expired reservation", late, http.StatusServiceUnavailable, "unavailable", "retry")
		wantRetryAfter(t, "late segment after expired reservation", late)
		if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE owner = $1`, first.ID); n != 2 {
			t.Errorf("%d jobs for expired first playback, want only the 2 cancelled reservations, picture and sound", n)
		}
	}
	if n := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL`, first.ID); n != 1 {
		t.Errorf("the first playback ended while its viewer was told to ask again")
	}
	if got := deploy.report(secondUser, second.ID, 0); got.status != http.StatusNoContent {
		t.Fatalf("second viewer report after first viewer refused: %d %s, want 204", got.status, got.body)
	}
}

// When a device starts enough playbacks to evict an older unfetched conversion
// (makeRoom), the evicted playback's reserved job is cancelled immediately so
// its capacity is freed for other viewers.
func TestDeviceEvictionCancelsEvictedPlaybacksReservedJob(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"First Tide (2004).mp4":  sdr360(t, "navy", 40),
		"Second Tide (2004).mp4": sdr360(t, "olive", 40),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))

	firstTitle := deploy.filmID("First Tide")
	secondTitle := deploy.filmID("Second Tide")
	secondUser := deploy.signInSecondPerson()

	// Device 1 reserves the 2-core worker with an unfetched conversion.
	first := deploy.playedConverted(map[string]any{"titleId": firstTitle, "device": mp4Browser()})
	wantRefused(t, "second user before eviction",
		deploy.play(secondUser, map[string]any{"titleId": secondTitle, "device": mp4Browser()}),
		http.StatusServiceUnavailable, "machines-busy", "retry")

	// A device that plays HEVC MP4 directly starts 8 plain playbacks on device 1,
	// evicting the oldest (converted) playback via makeRoom.
	directDevice := map[string]any{
		"delivery": []string{"file"},
		"file":     map[string]any{"containers": []string{"mp4"}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{}},
		"video": []map[string]any{{
			"codec": "hevc", "profiles": []string{"main", "main-10"}, "maxLevel": 153,
			"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false,
			"ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{},
		}},
		"audio": []map[string]any{{"codec": "aac", "maxChannels": 2}},
	}
	for range 8 {
		if got := deploy.play(deploy.credential, map[string]any{"titleId": firstTitle, "device": directDevice}); got.status != http.StatusCreated {
			t.Fatalf("direct Play on device 1: %d %s", got.status, got.body)
		}
	}

	if n := deploy.count(`SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND state = 'cancelled'`, first.ID); n != 2 {
		t.Fatalf("%d cancelled reserved jobs for evicted playback %s, want 2, picture and sound", n, first.ID)
	}
	admitted := deploy.playedConvertedAs(secondUser, map[string]any{"titleId": secondTitle, "device": mp4Browser()})
	names := deploy.segmentNames(admitted)
	if got := deploy.segment(admitted, names[1]); got.status != http.StatusOK {
		t.Fatalf("second user segment after device eviction: %d %s", got.status, got.body)
	}
}
