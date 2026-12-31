//go:build integration

package transcode

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/store"
)

// Segments nothing names any more are removed, with no budget set: no viewer's row, no job's row in any state (it
// lasts a day after the job ended, which is how long a playback that left the spec has to come back) and no rendition
// kept.
func TestTheSweepRemovesSegmentsNothingNames(t *testing.T) {
	ctx := context.Background()
	st := store.NewPosix(t.TempDir())
	r := newRig(t, st)
	seed := func(c string) string {
		r.seedSpec(t, st, hex32(c), []int64{100, 100}, -1)
		return hex32(c)
	}

	orphan := seed("a")
	tombstoned := seed("b")
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, evicted_at)
		VALUES ($1, 's', 0, 1, now())`, tombstoned)
	longEnded := seed("c")
	r.jobRow(t, longEnded, "done", false)
	r.exec(t, "UPDATE transcode_jobs SET ended_at = now() - interval '25 hours' WHERE spec_hash = $1", longEnded)
	// The playback switched to other sound before any job of the spec was needed.
	switched := seed("d")
	r.exec(t, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id) VALUES ($1, $2, $3, 'd')`,
		psid(1), switched, r.user)
	if err := pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		_, err := r.jobs(t).LeaveSpecTx(ctx, tx, psid(1), switched)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	kept := map[string]string{}
	for c, state := range map[string]string{"1": "queued", "2": "running", "3": "done", "4": "failed", "5": "cancelled"} {
		hash := seed(c)
		r.jobRow(t, hash, state, false)
		kept[hash] = "a " + state + " job's"
	}
	prepared := seed("6")
	r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments) VALUES ($1, 's', 0, 1)`, prepared)
	kept[prepared] = "a kept rendition's"
	watched := seed("7")
	r.viewerAt(t, watched, time.Hour, false)
	kept[watched] = "a viewer's"

	log, _ := newLogs()
	if err := r.sweeper(st, 0, log).Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	for _, hash := range []string{orphan, tombstoned, longEnded, switched} {
		if left := keysUnder(t, st, "segments/"+hash); len(left) != 0 {
			t.Errorf("segments nothing names stayed: %v", left)
		}
	}
	for hash, whose := range kept {
		if left := keysUnder(t, st, "segments/"+hash); len(left) != 2 {
			t.Errorf("%s segments were removed: %v left", whose, left)
		}
	}
}

// The sweep looks again under the spec's lock: whoever comes to name the spec after it chose it keeps its segments,
// whether a viewer, the job of a worker of an earlier release or a Play demanding an evicted rendition.
func TestSegmentsNamedAfterTheSweepChoseThemAreKept(t *testing.T) {
	for name, arrive := range map[string]string{
		"viewer": `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id) VALUES ('late', $1, gen_random_uuid(), 'd')`,
		"job": `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, output_version)
			VALUES ($1, '{}', 'late', 0, 0, 'running', 'older-worker', now() + interval '1 hour', 1)`,
		"demanded rendition": `UPDATE prepared_renditions SET evicted_at = NULL, kept_at = now() WHERE spec_hash = $1`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			st := store.NewPosix(t.TempDir())
			r := newRig(t, st)
			hash := hex32("a")
			r.seedSpec(t, st, hash, []int64{100, 100}, -1)
			r.exec(t, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, evicted_at)
				VALUES ($1, 's', 0, 1, now())`, hash)

			tx, err := r.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", hash); err != nil {
				t.Fatal(err)
			}
			log, _ := newLogs()
			w := r.sweeper(st, 0, log)
			w.Pool = openNamed(t, r.dsn, "sweeper-of-unnamed-segments")
			swept := make(chan error, 1)
			go func() { swept <- w.Sweep(ctx) }()
			waitFor(t, "the sweep to wait for the spec's lock", 30*time.Second, func() bool {
				return r.count(t, `SELECT count(*) FROM pg_stat_activity
					WHERE application_name = 'sweeper-of-unnamed-segments' AND wait_event = 'advisory'`) > 0
			})
			if _, err := tx.Exec(ctx, arrive, hash); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if err := <-swept; err != nil {
				t.Fatal(err)
			}
			if left := keysUnder(t, st, "segments/"+hash); len(left) != 2 {
				t.Errorf("segments named after the sweep chose them were removed: %v left", left)
			}
		})
	}
}
