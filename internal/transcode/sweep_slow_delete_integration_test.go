//go:build integration

package transcode

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"sync"
	"testing"
	"time"
)

// A delete of the sweep's that the store holds for longer than a transaction may idle (5 s) takes nothing a
// viewer is sent. The sweep once deleted inside the transaction that held the spec's lock; Postgres ended that
// transaction after 5 s idle, the viewer who asked meanwhile started a job, and the delete, still in flight,
// then removed a segment the job had just stored (docs/engine/stores.md).
//
// The store holds the sweep's third delete of one spec until the viewer who asks for a segment the sweep has
// already deleted is answered, the job that request starts has ended, and more than 5 s have passed. Then it
// lets the delete go. Every segment the viewer's job stored must still be there, and each one asked for again
// must be the bytes sent the first time. The viewer must be answered while the delete is held: no lock of the
// sweep's is held while its store works.
//
// A mutant it must fail every run: a sweep that does not move the spec to its next generation before it
// deletes (spec_generations' increment taken out of evict), so the viewer's job stores into the keys the
// held delete then removes.
func TestADeleteTheStoreHoldsPastAnIdleTransactionTakesNothingAViewerIsSent(t *testing.T) {
	for _, tg := range targets(t) {
		t.Run(tg.name, func(t *testing.T) {
			tg := tg.fresh(t)
			st := tg.open(t)
			var mu sync.Mutex
			var stored []string
			writer := &spyStore{Store: st}
			writer.afterPut = func(key string) {
				mu.Lock()
				stored = append(stored, key)
				mu.Unlock()
			}
			r := newRig(t, writer)
			// Production's lease timings, as in the between-deletes check: this one is about the sweep.
			r.worker(t, func(w *Worker) { w.Lease, w.Heartbeat = 10*time.Second, 3*time.Second })
			ctx := context.Background()
			first := r.jobs(t)
			if _, err := r.fetch(t, first, psid(0), 0); err != nil {
				t.Fatal(err)
			}
			idle := func() bool {
				return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state IN ('queued', 'running')") == 0
			}
			waitFor(t, "the film's job to end", time.Minute, idle)
			if err := first.Stop(ctx, r.user, psid(0), "device", ""); err != nil {
				t.Fatal(err)
			}
			keys := keysUnder(t, st, "segments/"+r.hash)
			if len(keys) < 4 {
				t.Fatalf("the job stored %v: too few to hold a delete after the first two", keys)
			}
			number := func(key string) int {
				var n int
				if _, err := fmt.Sscanf(path.Base(key), "%d.mp4", &n); err != nil {
					t.Fatalf("the key to ask for is %s", key)
				}
				return n
			}
			// The sweep removes in key order, so keys[0] is gone when keys[2]'s delete is held.
			asked, held := number(keys[0]), keys[2]
			mu.Lock()
			stored = nil
			mu.Unlock()

			reached, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			letGo := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(letGo)
			spy := &spyStore{Store: st}
			spy.beforeDelete = func(key string) {
				if key == held {
					close(reached)
					<-release
				}
			}
			log, _ := newLogs()
			swept := make(chan error, 1)
			go func() { swept <- r.sweeper(spy, 1, log).Sweep(ctx) }()
			select {
			case <-reached:
			case err := <-swept:
				t.Fatalf("the sweep ended (%v) before it deleted %s: nothing was held", err, held)
			case <-time.After(time.Minute):
				t.Fatalf("timed out waiting for the sweep to delete %s", held)
			}
			heldSince := time.Now()

			viewerPool := openNamed(t, r.dsn, "viewer-during-slow-delete")
			vctx, stop := context.WithCancel(ctx)
			defer stop()
			hub := &Hub{Pool: viewerPool, Log: r.log}
			go hub.Run(vctx)
			viewer := &Jobs{Pool: viewerPool, Segments: st, Hub: hub, QueueTimeout: 5 * time.Second, WaitTimeout: 90 * time.Second}
			sent, err := r.fetchAt(t, viewer, psid(1), asked, 0)
			if err != nil {
				t.Fatalf("the viewer asking for segment %d while the sweep's delete was held got an error: %v", asked, err)
			}
			select {
			case <-release:
				t.Fatal("the delete was let go before the viewer was answered")
			default:
			}
			waitFor(t, "the viewer's job to end while the delete is held", time.Minute, idle)
			// Past the 5 s a transaction may idle, after which a lock held by one would be gone.
			time.Sleep(time.Until(heldSince.Add(6 * time.Second)))
			letGo()
			select {
			case err := <-swept:
				if err != nil {
					t.Fatalf("the sweep: %v", err)
				}
			case <-time.After(time.Minute):
				t.Fatal("the released sweep did not return in a minute")
			}

			mu.Lock()
			written := append([]string{}, stored...)
			mu.Unlock()
			if len(written) == 0 {
				t.Fatal("the viewer's request started no job that stored anything, so nothing was checked")
			}
			var lost []string
			for _, key := range written {
				if _, err := st.Stat(ctx, key); err != nil {
					lost = append(lost, key)
				}
			}
			if len(lost) > 0 {
				t.Errorf("the held delete removed %d of the %d objects the viewer's job stored: %v", len(lost), len(written), lost)
			}
			again, err := r.fetchAt(t, viewer, psid(1), asked, 0)
			if err != nil || !bytes.Equal(again, sent) {
				t.Errorf("segment %d asked for again after the sweep: %d bytes (sent %d), %v", asked, len(again), len(sent), err)
			}
			if data, err := r.fetchAt(t, viewer, psid(1), number(held), 0); err != nil || len(data) == 0 {
				t.Errorf("segment %d, whose old copy's delete was held, after the sweep: %d bytes, %v", number(held), len(data), err)
			}
		})
	}
}
