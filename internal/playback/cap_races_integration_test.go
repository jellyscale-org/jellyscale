//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// playAt asks the api at base to play and is its answer, whatever the status.
func playAt(t *testing.T, base, credential string, request map[string]any) answer {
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

// playTo asks the api at base to play, so a Play can be served by a replica
// whose database is held or delayed apart from the one serving reports.
func playTo(t *testing.T, base, credential string, request map[string]any) playback {
	t.Helper()
	got := playAt(t, base, credential, request)
	if got.status != http.StatusCreated {
		t.Fatalf("Play: %d %s, want 201", got.status, got.body)
	}
	var started playback
	if err := json.Unmarshal(got.body, &started); err != nil {
		t.Fatal(err)
	}
	return started
}

// openTransactionStart is when the one transaction open on the test database
// began. A report held before its playback row has an open transaction and no
// row lock yet, so a test can set the report time the transaction will judge.
func openTransactionStart(t *testing.T, database string) time.Time {
	t.Helper()
	conn := servertest.Connect(t, database)
	defer conn.Close(context.Background())
	var since time.Time
	err := conn.QueryRow(context.Background(), `SELECT xact_start FROM pg_stat_activity
		WHERE datname = $1 AND state = 'idle in transaction' ORDER BY xact_start DESC LIMIT 1`, database).
		Scan(&since)
	if err != nil {
		t.Fatal(err)
	}
	return since
}

// A held report must not let a Play evict the playback it is refreshing: the
// lock makes the Play wait, so the silent peer, not the reported playback, is
// the one replaced. Held at the UPDATE, the report has judged the playback
// live but has not refreshed it while the ninth Play chooses a victim.
func TestAReportInFlightDoesNotMakeAPlayEvictTheWatchedPlayback(t *testing.T) {
	deploy := started(t, map[string][]byte{"Watched Tide (2004).mkv": clip(t, ".mkv", "red", 180)})
	play := map[string]any{"titleId": deploy.filmID("Watched Tide"), "device": phone()}
	var live []playback
	for range 8 {
		live = append(live, deploy.played(deploy.credential, play))
	}
	watched, silent := live[0], live[1]
	deploy.sql(`UPDATE playbacks SET reported_at = now() - interval '1 minute' WHERE id = $1::uuid`, watched.ID)

	reportProxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	reportReplica := deploy.apiReplica(reportProxy)
	playReplica := deploy.apiReplica(nil)
	held := make(chan struct{})
	var once sync.Once
	release := reportProxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("reported_at = CASE WHEN")) },
		func() { once.Do(func() { close(held) }) })
	t.Cleanup(release)

	reported := make(chan answer, 1)
	go func() { reported <- reportTo(t, reportReplica, deploy.credential, watched.ID, 0) }()
	<-held

	played := make(chan playback, 1)
	go func() { played <- playTo(t, playReplica, deploy.credential, play) }()
	var ninth playback
	gotPlay := false
	servertest.WaitUntil(t, "the ninth Play to wait for the held report", func() bool {
		select {
		case ninth = <-played:
			gotPlay = true
			return true
		default:
		}
		return deploy.count(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = $1 AND wait_event_type = 'Lock' AND query LIKE '%playbacks%'`, deploy.db.Name) > 0
	})
	release()

	if got := <-reported; got.status != http.StatusNoContent {
		t.Fatalf("the held report: %d %s, want 204", got.status, got.body)
	}
	if !gotPlay {
		servertest.WaitUntil(t, "the ninth Play to answer", func() bool {
			select {
			case ninth = <-played:
				gotPlay = true
				return true
			default:
				return false
			}
		})
	}
	if ninth.ID == "" {
		t.Fatal("the ninth Play answered no playback id")
	}
	if got := deploy.report(deploy.credential, watched.ID, 0); got.status != http.StatusNoContent {
		t.Errorf("the playback that was reporting: %d %s, want it still live", got.status, got.body)
	}
	wantRefused(t, "the silent peer", deploy.report(deploy.credential, silent.ID, 0),
		http.StatusGone, "playback-ended", "play-again")
	if got := deploy.count(`SELECT count(*) FROM playbacks WHERE ended_because = 'replaced'`); got != 1 {
		t.Errorf("%d replaced playbacks, want the silent peer only", got)
	}
}

// A report that crosses the silence limit while a Play counts live playbacks
// must not be revived after the Play decides there is room. The report's
// transaction starts first, with the playback's report just inside the limit;
// the delayed ninth Play starts after it would be silent, and the report is
// held until then. The lock makes the Play wait for the report's answer.
func TestAReportCrossingSilenceDoesNotOverrunTheDeviceCap(t *testing.T) {
	deploy := started(t, map[string][]byte{"Race Tide (2004).mkv": clip(t, ".mkv", "red", 180)})
	play := map[string]any{"titleId": deploy.filmID("Race Tide"), "device": phone()}
	var live []playback
	for range 8 {
		live = append(live, deploy.played(deploy.credential, play))
	}
	victim := live[0]

	reportProxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	reportReplica := deploy.apiReplica(reportProxy)
	playProxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	playProxy.Delay(200 * time.Millisecond)
	playReplica := deploy.apiReplica(playProxy)
	margin := 20 * time.Millisecond

	held := make(chan struct{})
	var once sync.Once
	release := reportProxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("device_id = $2::uuid FOR UPDATE")) },
		func() { once.Do(func() { close(held) }) })
	t.Cleanup(release)

	reported := make(chan answer, 1)
	go func() { reported <- reportTo(t, reportReplica, deploy.credential, victim.ID, 0) }()
	<-held
	since := openTransactionStart(t, deploy.db.Name)
	deploy.sql(`UPDATE playbacks SET reported_at = $2::timestamptz
			- $3::bigint * interval '1 millisecond' + $4::bigint * interval '1 millisecond'
		WHERE id = $1::uuid`, victim.ID, since, playbacks.Silence.Milliseconds(), margin.Milliseconds())

	lockSent := make(chan struct{})
	var onceLock sync.Once
	playProxy.OnStatement(func(sent []byte) bool { return bytes.Contains(sent, []byte("pg_advisory_xact_lock")) },
		func() { onceLock.Do(func() { close(lockSent) }) }, nil)
	insertHeld := make(chan struct{})
	var onceInsert sync.Once
	releaseInsert := playProxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("INSERT INTO playbacks")) },
		func() { onceInsert.Do(func() { close(insertHeld) }) })
	t.Cleanup(releaseInsert)

	played := make(chan playback, 1)
	go func() { played <- playTo(t, playReplica, deploy.credential, play) }()
	servertest.WaitUntil(t, "the ninth Play to reach the report's lock or its own insert", func() bool {
		select {
		case <-lockSent:
		default:
			return false
		}
		select {
		case <-insertHeld:
			return true
		default:
		}
		// The report's granted device lock means the Play is waiting for it. A
		// Play that got the lock itself goes on to its held insert instead.
		return deploy.count(`SELECT count(*) FROM pg_locks l
			JOIN pg_stat_activity a ON a.pid = l.pid
			WHERE a.datname = $1 AND l.locktype = 'advisory' AND l.granted AND a.xact_start <= $2`,
			deploy.db.Name, since) > 0
	})
	release()
	releaseInsert()

	if got := <-reported; got.status != http.StatusNoContent {
		t.Fatalf("the held report: %d %s, want 204", got.status, got.body)
	}
	var ninth playback
	servertest.WaitUntil(t, "the ninth Play to answer", func() bool {
		select {
		case ninth = <-played:
			return true
		default:
			return false
		}
	})
	if ninth.ID == "" {
		t.Fatal("the ninth Play answered no playback id")
	}
	if got := deploy.count(`SELECT count(*) FROM playbacks
		WHERE ended_at IS NULL AND reported_at > now() - $1::bigint * interval '1 millisecond'`,
		playbacks.Silence.Milliseconds()); got > 8 {
		t.Errorf("%d live playbacks after the ninth Play, want at most eight", got)
	}
	if got := deploy.count(`SELECT count(*) FROM playbacks WHERE ended_because = 'replaced'`); got != 1 {
		t.Errorf("%d replaced playbacks, want exactly one", got)
	}
}
