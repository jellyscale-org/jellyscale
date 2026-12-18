//go:build integration

package transcode

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	playback "jellyscale/internal/spec"
	"jellyscale/internal/testenv"
)

// A keeper whose connection went silent while it was idle (a pooler recycled
// the server side and no packet told the client) asks the connection when it
// wakes, so that it renews on a new one. A keeper that only looks at the
// socket sends its next renewal into the silent connection and renews on a new
// one after that has failed.
func TestTheKeeperReplacesAConnectionThatWentSilentBeforeItsNextRenewal(t *testing.T) {
	r := newRig(t, nil)
	proxy := testenv.NewDBProxy(t, r.dsn)
	config, err := pgx.ParseConfig(withParam(t, proxy.DSN(), "default_query_exec_mode", "exec")) // Sends each statement's text, which the proxy reads.
	if err != nil {
		t.Fatal(err)
	}
	w := &Worker{ID: "keeper-asks", Pool: r.pool, Log: r.log, Heartbeat: time.Second, KeeperConfig: config}
	r.insertNode(t, w.ID, 1, playback.OutputVersion)
	job := r.insertRunning(t, "spec", w.ID, playback.OutputVersion, false)
	r.exec(t, "INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id) VALUES ('viewer', 'spec', $1, 'device')", r.user) // A job nobody wants is cancelled.
	// The first renewal is answered, and then its connection goes silent. The hook for the next renewal is armed
	// before that answer goes on, so the keeper cannot send it before the test is ready for it. Postgres may not
	// offer TLS, so a connection can be more than one accept: the connections are counted from the cut.
	atCut, atRenewal, answered := make(chan int, 1), make(chan int, 1), make(chan struct{})
	proxy.OnStatement(isTheRenewal, nil, func() {
		atCut <- proxy.Accepted()
		proxy.CutServers()
		proxy.OnStatement(isTheRenewal, func() { atRenewal <- proxy.Accepted() }, func() { close(answered) })
	})
	_, kept := w.keeper().keep(context.Background(), &leasedJob{id: leaseID{id: job}, lost: func(context.Context, queryer) string { return "lost" }}, nil)
	t.Cleanup(kept.stop)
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
