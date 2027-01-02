//go:build integration

package playback_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sync"
	"testing"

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
	deploy.wantOneLine("a playback ended", "playback", silent.ID, map[string]any{"reason": "replaced", "app": "android-mobile",
		"device": deploy.text(`SELECT device_id::text FROM playbacks WHERE id = $1::uuid`, silent.ID)})
}

// A report that crosses the silence limit while a Play counts live playbacks
// must not be revived after the Play decides there is room. The report reads
// its clock, then the playback falls silent, and only then does the ninth Play
// count: it must wait for the report's answer. Holding statements orders the
// two, so the answer does not depend on how fast either one runs.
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
	playReplica := deploy.apiReplica(playProxy)

	// Park the ninth Play before it locks the device or reads its clock. Either
	// statement parks it, so a Play that takes no lock is parked too.
	atCount, count := make(chan struct{}), make(chan struct{})
	letCount := sync.OnceFunc(func() { close(count) })
	t.Cleanup(letCount)
	playProxy.OnStatement(func(sent []byte) bool {
		return bytes.Contains(sent, []byte("playbacks of device ")) || bytes.Contains(sent, []byte("SELECT clock_timestamp()"))
	}, func() { close(atCount); <-count }, nil)
	insertHeld := make(chan struct{})
	var onceInsert sync.Once
	releaseInsert := playProxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("INSERT INTO playbacks")) },
		func() { onceInsert.Do(func() { close(insertHeld) }) })
	t.Cleanup(releaseInsert)

	played := make(chan playback, 1)
	go func() { played <- playTo(t, playReplica, deploy.credential, play) }()
	servertest.WaitUntil(t, "the ninth Play to reach its count", func() bool {
		select {
		case <-atCount:
			return true
		default:
			return false
		}
	})

	held := make(chan struct{})
	var once sync.Once
	release := reportProxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("device_id = $2::uuid FOR UPDATE")) },
		func() { once.Do(func() { close(held) }) })
	t.Cleanup(release)
	reported := make(chan answer, 1)
	go func() { reported <- reportTo(t, reportReplica, deploy.credential, victim.ID, 0) }()
	<-held

	// The report has read its clock and not yet the row. The limit runs out now:
	// the playback is live to the report and silent to any count from here on.
	deploy.sql(`UPDATE playbacks SET reported_at = clock_timestamp() - $2::bigint * interval '1 millisecond'
		WHERE id = $1::uuid`, victim.ID, playbacks.Silence.Milliseconds())
	letCount()
	servertest.WaitUntil(t, "the ninth Play to wait for the report, or to pass it", func() bool {
		select {
		case <-insertHeld:
			return true
		default:
		}
		return deploy.count(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = $1 AND wait_event = 'advisory' AND query LIKE '%playbacks of device%'`, deploy.db.Name) > 0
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
