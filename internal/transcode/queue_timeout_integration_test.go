//go:build integration

package transcode

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"jellyscale/internal/db"
	"jellyscale/internal/dbtest"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/testenv"
)

func (r *rig) proxyJobs(t *testing.T, queue time.Duration) (*Jobs, *testenv.DBProxy) {
	t.Helper()
	proxy := testenv.NewDBProxy(t, r.dsn)
	pool, err := dbtest.OpenDSN(context.Background(), proxy.DSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hub := &Hub{Pool: pool, Log: r.log}
	go hub.Run(ctx)
	return &Jobs{
		Pool:         pool,
		Segments:     r.segments,
		Hub:          hub,
		QueueTimeout: queue,
		WaitTimeout:  30 * time.Second,
	}, proxy
}

func startWaitingFetch(t *testing.T, r *rig, j *Jobs, session string, n int) <-chan error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() {
		_, err := j.Segment(ctx, r.spec, r.hash, r.viewer(session), n, n)
		done <- err
	}()
	return done
}

func waitForQueued(t *testing.T, r *rig, done <-chan error, sql string, args ...any) {
	t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if r.count(t, sql, args...) == 1 {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("waiter returned before job was queued: %v", err)
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", sql)
		case <-ticker.C:
		}
	}
}

func awaitErr(t *testing.T, ch <-chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(15 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return nil
	}
}

// A queued job cancelled by expireQueued (from sweep, Reserve, or
// another request's place) must cause a waiting request to return its refusal
// immediately rather than restart the job for a second queue timeout.
func TestQueuedJobExpiredByCompetingPathRefusesWaiterWithoutRestart(t *testing.T) {
	cases := []struct {
		name      string
		setupNode func(t *testing.T, r *rig)
		expire    func(t *testing.T, r *rig, j *Jobs)
		wantErr   error
	}{
		{
			name: "sweep expires with no worker",
			expire: func(t *testing.T, r *rig, _ *Jobs) {
				t.Helper()
				w := &Worker{Pool: r.pool, Log: r.log}
				if err := w.Sweep(context.Background()); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: ErrNoWorker,
		},
		{
			name: "place expires with busy worker",
			setupNode: func(t *testing.T, r *rig) {
				t.Helper()
				r.insertNode(t, "w", 1, playback.OutputVersion)
				r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, lease_expires_at, worker, output_version)
					VALUES ('busy', '{}', 'other', 0, 0, 'running', now() + interval '1 minute', 'w', $1)`, playback.OutputVersion)
			},
			expire: func(t *testing.T, r *rig, _ *Jobs) {
				t.Helper()
				other, otherHash := r.otherSpec()
				otherJobs := r.jobs(t)
				if _, _, err := otherJobs.ensure(context.Background(), other, otherHash, psid(1), 0, 0); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: ErrBusy,
		},
		{
			name: "admit expires with only another output version",
			setupNode: func(t *testing.T, r *rig) {
				t.Helper()
				r.insertNode(t, "old", 1, playback.OutputVersion-1)
			},
			expire: func(t *testing.T, r *rig, j *Jobs) {
				t.Helper()
				other, _ := r.otherSpec()
				otherJobs := &Jobs{Pool: r.pool, Segments: r.segments, QueueTimeout: queueTimeout}
				if _, err := otherJobs.Reserve(context.Background(), Reservation{Spec: other, Start: 0, UserID: r.user, DeviceID: psid(1)}, nil); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: ErrOtherVersion,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, nil)
			if tc.setupNode != nil {
				tc.setupNode(t, r)
			}
			// Keep the waiter's own age check far in the future so refusal can
			// only come from recognizing the competing path's queue expiry.
			j, _ := r.proxyJobs(t, time.Hour)
			done := startWaitingFetch(t, r, j, psid(0), 0)
			waitForQueued(t, r, done, "SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND state = 'queued'", psid(0))
			r.exec(t, "UPDATE transcode_jobs SET created_at = now() - make_interval(secs => $2) WHERE owner = $1", psid(0), (queueTimeout + time.Second).Seconds())
			tc.expire(t, r, j)

			if err := awaitErr(t, done, "waiter refusal"); !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %v, want %v", err, tc.wantErr)
			}
			if got := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE owner = $1", psid(0)); got != 1 {
				t.Fatalf("owner has %d jobs, want 1 (waiter must not restart an expired queued job)", got)
			}
		})
	}
}

// Force competing state transitions between queuedTooLong's state read and its
// conditional UPDATE so each race resolves deterministically.
func TestQueuedTooLongRespectsCompetingTransitionsBetweenReadAndUpdate(t *testing.T) {
	isQueuedCancel := func(sent []byte) bool {
		return bytes.Contains(sent, []byte("UPDATE transcode_jobs SET state = 'cancelled', error = $2"))
	}

	t.Run("expireQueued won", func(t *testing.T) {
		r := newRig(t, nil)
		j, proxy := r.proxyJobs(t, time.Second)
		fired := proxy.OnStatement(isQueuedCancel, func() {
			if err := expireQueued(context.Background(), r.pool, time.Second, reserveTimeout); err != nil {
				t.Errorf("expireQueued: %v", err)
			}
		}, nil)

		done := startWaitingFetch(t, r, j, psid(0), 0)
		waitForQueued(t, r, done, "SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND state = 'queued'", psid(0))
		r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '2 seconds' WHERE owner = $1", psid(0))
		waitForClosed(t, "queuedTooLong cancel update (expireQueued won)", fired)

		if err := awaitErr(t, done, "waiter refusal"); !errors.Is(err, ErrNoWorker) {
			t.Fatalf("got %v, want %v", err, ErrNoWorker)
		}
		if got := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE owner = $1", psid(0)); got != 1 {
			t.Fatalf("owner has %d jobs, want 1", got)
		}
	})

	t.Run("worker claim won", func(t *testing.T) {
		r := newRig(t, nil)
		r.insertNode(t, "w", 2, playback.OutputVersion)
		j, proxy := r.proxyJobs(t, time.Second)
		want := []byte("segment-0")
		fired := proxy.OnStatement(isQueuedCancel, func() {
			r.exec(t, `UPDATE transcode_jobs SET state = 'running', worker = 'w', lease_expires_at = now() + interval '1 minute' WHERE owner = $1`, psid(0))
		}, func() {
			if err := r.segments.Put(context.Background(), SegmentKey(r.hash, 0), bytes.NewReader(want)); err != nil {
				t.Errorf("put segment: %v", err)
			}
			r.exec(t, `UPDATE transcode_jobs SET next_segment = 1 WHERE owner = $1`, psid(0))
			Notify(context.Background(), r.pool, segmentHint(r.hash))
		})

		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		type res struct {
			body []byte
			err  error
		}
		done := make(chan res, 1)
		go func() {
			body, err := bytesOf(j.Segment(ctx, r.spec, r.hash, r.viewer(psid(0)), 0, 0))
			done <- res{body, err}
		}()
		waitFor(t, "queued job", 10*time.Second, func() bool {
			return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND state = 'queued'", psid(0)) == 1
		})
		r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '2 seconds' WHERE owner = $1", psid(0))
		waitForClosed(t, "queuedTooLong cancel update (worker claim won)", fired)

		select {
		case got := <-done:
			if got.err != nil || !bytes.Equal(got.body, want) {
				t.Fatalf("got %q, %v; want %q, nil (claimed job must not be refused)", got.body, got.err, want)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("timed out waiting for claimed job's segment")
		}
	})

	t.Run("stop won", func(t *testing.T) {
		r := newRig(t, nil)
		j, proxy := r.proxyJobs(t, time.Second)
		fired := proxy.OnStatement(isQueuedCancel, func() {
			if err := r.jobs(t).Stop(context.Background(), r.user, psid(0), "", ""); err != nil {
				t.Errorf("Stop: %v", err)
			}
		}, nil)

		done := startWaitingFetch(t, r, j, psid(0), 0)
		waitForQueued(t, r, done, "SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND state = 'queued'", psid(0))
		r.exec(t, "UPDATE transcode_jobs SET created_at = now() - interval '2 seconds' WHERE owner = $1", psid(0))
		waitForClosed(t, "queuedTooLong cancel update (stop won)", fired)

		if err := awaitErr(t, done, "stopped waiter"); !errors.Is(err, ErrStopped) {
			t.Fatalf("got %v, want %v (stopped job must not be refused as no worker)", err, ErrStopped)
		}
	})
}

// Two requests waiting on the same queued job both return the refusal at expiry
// without either restarting the job for a second wait.
func TestConcurrentWaitersShareOneQueueExpiryWithoutRestart(t *testing.T) {
	r := newRig(t, nil)
	j, _ := r.proxyJobs(t, time.Hour)
	first := startWaitingFetch(t, r, j, psid(0), 0)
	waitForQueued(t, r, first, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1 AND state = 'queued'", r.hash)
	second := startWaitingFetch(t, r, j, psid(1), 0)
	waitFor(t, "second viewer joined", 10*time.Second, func() bool {
		return r.count(t, "SELECT count(*) FROM transcode_viewers WHERE spec_hash = $1 AND job_id > 0", r.hash) == 2
	})
	r.exec(t, "UPDATE transcode_jobs SET created_at = now() - make_interval(secs => $2) WHERE spec_hash = $1", r.hash, (queueTimeout + time.Second).Seconds())
	if err := expireQueued(context.Background(), r.pool, queueTimeout, reserveTimeout); err != nil {
		t.Fatal(err)
	}
	for i, ch := range []<-chan error{first, second} {
		if err := awaitErr(t, ch, "waiter refusal"); !errors.Is(err, ErrNoWorker) {
			t.Errorf("waiter %d got %v, want %v", i, err, ErrNoWorker)
		}
	}
	if got := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE spec_hash = $1", r.hash); got != 1 {
		t.Fatalf("spec has %d jobs, want 1 (neither waiter should restart the expired job)", got)
	}
}

// A brief Postgres outage that pushes a queued job's raw created_at past the
// production queueTimeout (6 s) must still serve the waiter after recovery when
// a healthy worker is idle, both when a competing path already expired the row
// and when the lone waiter sees it still queued past raw created_at.
func TestQueuedJobBriefPostgresOutageServesAfterRecovery(t *testing.T) {
	cases := []struct {
		name   string
		expire bool
	}{
		{name: "competing expiry during outage", expire: true},
		{name: "lone waiter past raw queueTimeout", expire: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := newStack(t, 1)
			r, j, w := s.r, s.jobs, s.workers[0]
			j.QueueTimeout = 0 // Production default (queueTimeout = 6 s).
			waitFor(t, "healthy worker registered and locked", 15*time.Second, func() bool {
				return r.locked(w.id)
			})
			// Take the worker offline before the job exists so it can neither
			// claim nor sweep-expire the row during the outage.
			w.away(true)

			type res struct {
				body []byte
				err  error
			}
			done := make(chan res, 1)
			go func() {
				body, err := s.fetch(context.Background(), j, r.spec, psid(0), 0)
				done <- res{body, err}
			}()
			waitFor(t, "queued job", 10*time.Second, func() bool {
				return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE owner = $1 AND state = 'queued'", psid(0)) == 1
			})

			// Cut the waiter's connection to Postgres for longer than queueTimeout
			// so raw created_at passes 6 s while outage-discounted age stays under it.
			s.replica.Away()
			s.replica.Sever()
			waitFor(t, "outage to exceed queueTimeout", 15*time.Second, func() bool {
				return db.Of(j.Pool).Total() >= queueTimeout+time.Second
			})
			if tc.expire {
				if err := expireQueued(context.Background(), r.pool, queueTimeout, reserveTimeout); err != nil {
					t.Fatal(err)
				}
			} else if got := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'queued'"); got != 1 {
				t.Fatalf("queued jobs before recovery = %d, want 1 (lone-waiter path requires the row still queued)", got)
			}

			w.back()
			s.replica.Back()

			select {
			case got := <-done:
				if got.err != nil || !isMP4Segment(got.body) {
					t.Fatalf("got %d bytes, %v; want a served MP4 segment after recovery", len(got.body), got.err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("timed out waiting for segment after outage recovery")
			}
			if got := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE owner = $1", psid(0)); got != 2 {
				t.Fatalf("owner has %d jobs, want 2 (raw-expired job and replacement)", got)
			}
		})
	}
}

// A spec that cannot be priced is answered before anything is written: a queued
// job that has waited too long is left where it is.
func TestReserveAnswersAnUnpriceableSpecWithoutExpiringTheQueue(t *testing.T) {
	r := newRig(t, nil)
	r.exec(t, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, output_version, created_at)
		VALUES ('stale', '{}', 'other', 0, 0, 'queued', $1, now() - interval '1 hour')`, playback.OutputVersion)

	admission, err := r.jobs(t).Reserve(context.Background(), Reservation{Spec: playback.Spec{}, Start: 0, UserID: r.user, DeviceID: psid(0)}, nil)
	if err != nil || admission.Reason != playback.JobNotPriced {
		t.Fatalf("Reserve = %+v (%v); want %s", admission, err, playback.JobNotPriced)
	}
	if queued := r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'queued'"); queued != 1 {
		t.Errorf("%d jobs are still queued; want the one that waited too long left alone", queued)
	}
}
