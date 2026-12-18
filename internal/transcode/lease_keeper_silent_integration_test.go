//go:build integration

package transcode

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/testenv"
)

// isThePing matches the statement a ping sends.
func isThePing(sent []byte) bool { return bytes.Contains(sent, []byte("-- ping")) }

// behindAProxy points the worker's keeper at Postgres through a proxy, and gives the worker a job
// that a viewer wants, for a job nobody wants is cancelled.
func behindAProxy(t *testing.T, r *rig, w *Worker) (*testenv.DBProxy, int64) {
	t.Helper()
	proxy := testenv.NewDBProxy(t, r.dsn)
	config, err := pgx.ParseConfig(withParam(t, proxy.DSN(), "default_query_exec_mode", "exec")) // Sends each statement's text, which the proxy reads.
	if err != nil {
		t.Fatal(err)
	}
	w.Pool, w.KeeperConfig = r.pool, config
	r.insertNode(t, w.ID, 1, playback.OutputVersion)
	job := r.insertRunning(t, "spec", w.ID, playback.OutputVersion, false)
	r.exec(t, "INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id) VALUES ('viewer', 'spec', $1, 'device')", r.user)
	return proxy, job
}

// keepJob has the worker's keeper keep the job's lease, and stops it when the test ends.
func keepJob(t *testing.T, w *Worker, job int64) *leasedJob {
	t.Helper()
	_, kept := w.keeper().keep(context.Background(), &leasedJob{id: leaseID{id: job}, lost: func(context.Context, queryer) string { return "lost" }}, nil)
	t.Cleanup(kept.stop)
	return kept
}

// A keeper whose connection went silent while it was idle (a pooler recycled
// the server side and no packet told the client) asks the connection when it
// has stood idle, so that it renews on a new one. A keeper that only looks at the
// socket sends its next renewal into the silent connection and renews on a new
// one after that has failed.
func TestTheKeeperReplacesAConnectionThatWentSilentBeforeItsNextRenewal(t *testing.T) {
	r := newRig(t, nil)
	w := &Worker{ID: "keeper-asks", Heartbeat: time.Second}
	proxy, job := behindAProxy(t, r, w)
	// The connection goes silent as the keeper's first ping reaches the proxy, whenever that is. The hook for
	// the next renewal is armed in the same step, so the keeper cannot send it before the test is ready for it.
	// Postgres may not offer TLS, so a connection can be more than one accept: the connections are counted from the cut.
	atCut, atRenewal, answered := make(chan int, 1), make(chan int, 1), make(chan struct{})
	proxy.OnStatement(isThePing, func() {
		atCut <- proxy.Accepted()
		proxy.CutServers()
		proxy.OnStatement(isTheRenewal, func() { atRenewal <- proxy.Accepted() }, func() { close(answered) })
	}, nil)
	keepJob(t, w, job)
	select {
	case at := <-atRenewal:
		if cut := <-atCut; at == cut {
			t.Fatal("the next renewal was sent on the connection that had gone silent")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the keeper sent no second renewal")
	}
	select { // Not ended in the middle of its renewal, which the test's cleanup would fail.
	case <-answered:
	case <-time.After(30 * time.Second):
		t.Fatal("the next renewal was not answered")
	}
}

// A new connection takes as long as half a lease when Postgres gives no answer to it either. A fence asked
// meanwhile is not waited for, as one is not after a renewal that went unanswered: the keeper has nothing to
// answer it with, and the job's loop, which also pauses its ffmpeg at the lead, goes on.
func TestAFenceIsNotWaitedForWhileTheKeeperRemakesAConnectionThatWentSilent(t *testing.T) {
	r := newRig(t, nil)
	var logged logBuffer
	w := &Worker{ID: "keeper-remakes", Log: logged.logger(), Heartbeat: time.Second}
	proxy, job := behindAProxy(t, r, w)
	// After the first renewal is answered, the proxy passes nothing on from the keeper's next statement, its
	// ping, to this connection or to the ones made later. The hook is armed before that answer goes on.
	proxy.OnStatement(isTheRenewal, nil, func() { proxy.OnStatement(isThePing, proxy.Hold, nil) })
	t.Cleanup(proxy.Release) // After the keeper's stop, which a connection made in the dark would hold up.
	keepJob(t, w, job)
	waitFor(t, "the keeper to give up the connection that did not answer", keeperHang, func() bool {
		return strings.Contains(logged.String(), "did not answer a ping")
	})
	_, err := w.keeper().fence(context.Background(), leaseID{id: job})
	if !errors.Is(err, errWaiting) || !strings.Contains(err.Error(), "the last renewal was not answered") {
		t.Fatalf("a fence asked while the keeper makes its connection again: %v, want it refused at once, for no renewal has been answered since the connection went silent", err)
	}
}

// A keeper asks its connection when it has stood idle for a renewal's bound, and not when something woke it:
// a job that came, a fence and a job that ended are each a wake, which sends a renewal on the connection
// or, when the last job ended, has no use for it. The heartbeat of an hour leaves it no idle time here.
func TestTheKeeperAsksItsConnectionOnlyWhenItHasStoodIdle(t *testing.T) {
	r := newRig(t, nil)
	w := &Worker{ID: "keeper-wakes", Heartbeat: time.Hour, Lease: time.Hour}
	proxy, job := behindAProxy(t, r, w)
	kept := keepJob(t, w, job)
	select {
	case answered := <-kept.Beats:
		if !answered {
			t.Fatal("the first renewal was not answered")
		}
	case <-time.After(keeperHang):
		t.Fatal("the keeper sent no renewal")
	}
	if _, err := w.keeper().fence(context.Background(), leaseID{id: job}); err != nil {
		t.Fatal(err)
	}
	kept.stop()
	k := w.keeper()
	waitFor(t, "the keeper to end", keeperHang, func() bool {
		k.mu.Lock()
		defer k.mu.Unlock()
		return !k.running
	})
	pings := 0
	for _, sql := range proxy.Statements() {
		if isThePing([]byte(sql)) {
			pings++
		}
	}
	if pings != 0 {
		t.Errorf("the keeper sent %d pings, though a job came, a fence was asked and the job ended, and it stood idle for no time", pings)
	}
}

// The last job's end leaves nobody to need the answer to a ping in flight, which a connection that went
// silent does not give for as long as the ping's bound: half a heartbeat, an hour here.
func TestTheEndOfTheLastJobEndsAPingInFlight(t *testing.T) {
	r := newRig(t, nil)
	var logged logBuffer
	w := &Worker{ID: "keeper-ends", Log: logged.logger(), Heartbeat: 2 * time.Hour}
	proxy, _ := behindAProxy(t, r, w)
	conn, k := aConnectionAndItsKeeper(t, w)
	last := &leasedJob{id: leaseID{id: 1}, keeper: k, cancel: func(error) {}, stale: time.AfterFunc(time.Hour, func() {})}
	k.jobs[last.id] = last
	pinging, pinged := make(chan struct{}), make(chan struct{})
	proxy.OnStatement(isThePing, func() { proxy.Hold(); close(pinging) }, nil)
	t.Cleanup(proxy.Release)
	go func() {
		k.ping(&conn)
		close(pinged)
	}()
	select {
	case <-pinging:
	case <-time.After(keeperHang):
		t.Fatal("the keeper sent no ping")
	}
	last.stop()
	select {
	case <-pinged:
	case <-time.After(keeperHang):
		t.Fatal("the ping went on after the last job ended")
	}
	if log := logged.String(); strings.Contains(log, "did not answer") {
		t.Errorf("a ping that the last job's end ended was logged as a connection that did not answer:\n%s", log)
	}
}

// A fence asked while the keeper's ping is out is not left to wait for a renewal on a new connection,
// which takes as long as half a lease when Postgres gives no answer to it either. The ping that failed
// answers it as a renewal that was not answered does.
func TestAFenceAskedWhileAPingIsOutIsAnsweredWhenTheConnectionFails(t *testing.T) {
	r := newRig(t, nil)
	w := &Worker{ID: "keeper-asked", Heartbeat: 2 * time.Hour}
	proxy, _ := behindAProxy(t, r, w)
	conn, k := aConnectionAndItsKeeper(t, w)
	asked := &leasedJob{id: leaseID{id: 1}, keeper: k, cancel: func(error) {}, stale: time.AfterFunc(time.Hour, func() {})}
	k.jobs[asked.id] = asked
	pinging, pinged, fenced := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	proxy.OnStatement(isThePing, func() { proxy.Hold(); close(pinging) }, nil)
	t.Cleanup(proxy.Release)
	go func() {
		k.ping(&conn)
		close(pinged)
	}()
	select {
	case <-pinging:
	case <-time.After(keeperHang):
		t.Fatal("the keeper sent no ping")
	}
	go func() {
		_, err := k.fence(context.Background(), asked.id)
		fenced <- err
	}()
	waitFor(t, "the fence to be asked", keeperHang, func() bool {
		k.mu.Lock()
		defer k.mu.Unlock()
		return len(k.asks) == 1
	})
	proxy.Sever() // The ping fails with the fence waiting, and no renewal is sent after it.
	select {
	case err := <-fenced:
		if !errors.Is(err, errWaiting) || !strings.Contains(err.Error(), "the renewal was not answered") {
			t.Fatalf("a fence asked while the ping was out: %v, want it answered when the ping failed", err)
		}
	case <-time.After(keeperHang):
		t.Fatal("the fence was not answered")
	}
	select {
	case <-pinged:
	case <-time.After(keeperHang):
		t.Fatal("the failed ping went on")
	}
}

// A keeper that wakes to ask its connection as its last job ends has nobody to ask it for. The stop that
// ended the job found no ping to end, so the ping is not sent, and the keeper does not wait for its answer.
func TestNoPingIsSentWhenTheLastJobHasEnded(t *testing.T) {
	r := newRig(t, nil)
	w := &Worker{ID: "keeper-nobody", Heartbeat: 2 * time.Hour}
	proxy, _ := behindAProxy(t, r, w)
	conn, k := aConnectionAndItsKeeper(t, w)
	proxy.OnStatement(isThePing, proxy.Hold, nil)
	t.Cleanup(proxy.Release)
	pinged := make(chan struct{})
	go func() {
		k.ping(&conn)
		close(pinged)
	}()
	select {
	case <-pinged:
	case <-time.After(keeperHang):
		t.Fatal("the keeper waited for the answer of a ping that nobody needed")
	}
}

// aConnectionAndItsKeeper is a connection made as the keeper makes its own, and the worker's keeper, which
// has no job and has not been started.
func aConnectionAndItsKeeper(t *testing.T, w *Worker) (*pgx.Conn, *leaseKeeper) {
	t.Helper()
	conn, err := pgx.ConnectConfig(context.Background(), w.KeeperConfig)
	if err != nil {
		t.Fatal(err)
	}
	return conn, w.keeper()
}
