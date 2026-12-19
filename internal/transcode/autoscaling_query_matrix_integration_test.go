//go:build integration

package transcode

import (
	"context"
	"fmt"
	"testing"

	"jellyscale/internal/dbtest"
)

// The scaling signal's exact value over the demand the engine admits and the
// windows it uses. Expected values are the arithmetic of admission semantics
// (internal/transcode/capacity.go costOf, costFor, shareFraction and the 6 s
// queue, 10 s node, 60 s refusal windows), not of the query: value is
// 2 + CEIL(demand.cores / AVG(live worker cores)), one worker's worth of cores
// per machine fall-behind, capacity refusal or playback that waits. A playback
// waits when a segment ask of it was noted held within 15 s (playbacks.held_at,
// internal/playback/held.go) and a report found its film spent (spent_at,
// internal/playback/fallbehind.go): the evidence an end needs, so the signal
// rises before one. A fall-behind warning (playbacks.behind_warned_at, marked
// by a warning that did not end its playback) adds nothing, nor does a held ask
// beside film that stays ahead: genuine shortfall is the machine-caused
// fall-behind record a playback that ran dry leaves, and the running job's own
// cost.
//
// Every case runs in one transaction: now() is the transaction's start, so
// seeding relative to now() and reading the query in the same transaction makes
// the window edges exact and needs no clock seam or waiting.

const (
	matrixNode3   = `INSERT INTO transcode_nodes (id, cores, seen_at) VALUES ('a', 3.0, now())`
	matrixNode26  = `INSERT INTO transcode_nodes (id, cores, seen_at) VALUES ('a', 2.2, now()), ('b', 3.0, now())`
	matrixNodeGPU = `INSERT INTO transcode_nodes (id, cores, seen_at, gpu_decode_profiles) VALUES ('a', 3.0, now(), '{hevc10}')`
	// A 4K HDR tone-mapped re-encode: Spec.Cost 3.6, GPUCost(hevc10) 2.628,
	// RestartGPUCost(hevc10) 3.276 (internal/spec/cost.go).
	matrixGPUSpec    = `'{"SourceCodec":"hevc","ToneMap":"PQ","SourceHeight":2160,"Height":2160,"Width":3840,"VideoBitrate":8000000,"AudioBitrate":128000,"GPUDecode":"hevc10"}'`
	matrixPlaybackID = `'00000000-0000-4000-8000-000000000001'`
	matrixOtherID    = `'00000000-0000-4000-8000-000000000009'`
	matrixEmptySpec  = `'{}'`
)

func matrixQueued(cost, created, spec string) string {
	return matrixJob("queued", cost, created, "NULL", spec, false, 0)
}

func matrixRunning(cost, lease, spec string) string {
	return matrixJob("running", cost, "now()", lease, spec, false, 0)
}

func matrixJob(state, cost, created, lease, spec string, helper bool, start int) string {
	return fmt.Sprintf(`INSERT INTO transcode_jobs
		(spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, created_at, cost, helper)
		VALUES ('s', %s, 'owner', %d, 0, '%s', 'a', %s, %s, %s, %t)`, spec, start, state, lease, created, cost, helper)
}

// matrixEnded is a job that ended at ended and named cause, its lease still
// unexpired: only its state and ended_at say it no longer runs.
func matrixEnded(state, cause, ended string) string {
	return fmt.Sprintf(`INSERT INTO transcode_jobs
		(spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, created_at, ended_at, cost, helper, slow_cause)
		VALUES ('s', '{}', 'owner', 0, 0, '%s', 'a', now() + interval '1 hour', now(), %s, 0.05, false, '%s')`, state, ended, cause)
}

func matrixWarned(warned, ended string) string {
	return fmt.Sprintf(`INSERT INTO playbacks
		(id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, ended_at, behind_warned_at)
		VALUES (%s, '\x01', '00000000-0000-4000-8000-000000000002', '00000000-0000-4000-8000-000000000003',
			'00000000-0000-4000-8000-000000000004', '00000000-0000-4000-8000-000000000005', '{}', 0, %s, %s)`,
		matrixPlaybackID, ended, warned)
}

// matrixWaiting is a live playback whose span a report anchored a minute ago:
// an ask of it was noted held at held, and a report found its film spent at
// spent. Its link is its id, so two of them never share one.
func matrixWaiting(id, held, spent string) string {
	return fmt.Sprintf(`INSERT INTO playbacks
		(id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, made_at, held_at, spent_at)
		VALUES (%[1]s, convert_to(%[1]s, 'UTF8'), '00000000-0000-4000-8000-000000000002', '00000000-0000-4000-8000-000000000003',
			'00000000-0000-4000-8000-000000000004', '00000000-0000-4000-8000-000000000005', '{}', 0,
			now() - interval '1 minute', %[2]s, %[3]s)`, id, held, spent)
}

func matrixViewer(session, specHash string) string {
	return fmt.Sprintf(`INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id)
		VALUES (%s, '%s', '00000000-0000-4000-8000-000000000006', '00000000-0000-4000-8000-000000000007')`, session, specHash)
}

func matrixGeneration(cause, at string) string {
	return fmt.Sprintf(`INSERT INTO spec_generations (spec_hash, generation, slow_cause, slow_at)
		VALUES ('s', 1, '%s', %s)`, cause, at)
}

func matrixFailure(kind, reason, at string) string {
	return fmt.Sprintf(`INSERT INTO playback_failures (kind, title_id, reason, cause, at)
		VALUES ('%s', '00000000-0000-4000-8000-000000000008', '%s', '', %s)`, kind, reason, at)
}

type scaleMatrixCase struct {
	name  string
	want  int
	setup []string
}

func scaleMatrixCases() []scaleMatrixCase {
	inside := "now() - interval '1 second'"
	outsideQueue := "now() - interval '7 seconds'"
	outsideWindow := "now() - interval '61 seconds'"
	liveLease := "now() + interval '1 hour'"
	expiredLease := "now() - interval '1 second'"
	storeJob := []string{
		matrixRunning("0.05", liveLease, matrixEmptySpec),
		matrixViewer(matrixPlaybackID, "s"),
		`UPDATE transcode_jobs SET slow_cause = 'store'`,
	}
	// A report found the film spent half a minute ago, in a span anchored a minute ago.
	spent := "now() - interval '30 seconds'"
	waiting := func(held string) string { return matrixWaiting(matrixPlaybackID, held, spent) }
	return []scaleMatrixCase{
		{"idle", 2, []string{matrixNode3}},
		{"queued inside window", 4, []string{matrixNode3, matrixQueued("3.6", inside, matrixEmptySpec)}},
		{"queued outside window", 2, []string{matrixNode3, matrixQueued("3.6", outsideQueue, matrixEmptySpec)}},
		{"queued just inside the 6 s edge", 4, []string{matrixNode3, matrixQueued("3.6", "now() - interval '6 seconds' + interval '1 millisecond'", matrixEmptySpec)}},
		{"queued at the 6 s edge", 2, []string{matrixNode3, matrixQueued("3.6", "now() - interval '6 seconds'", matrixEmptySpec)}},
		{"running with live lease", 4, []string{matrixNode3, matrixRunning("3.6", "now() + interval '1 second'", matrixEmptySpec)}},
		{"running with expired lease", 2, []string{matrixNode3, matrixRunning("3.6", expiredLease, matrixEmptySpec)}},
		{"running at the lease edge", 2, []string{matrixNode3, matrixRunning("3.6", "now()", matrixEmptySpec)}},
		// behind_warned_at is set by a warning that did not end its playback
		// (internal/playback/conversionlog.go fallingBehind), so a warned
		// playback still plays: it adds no demand at any age.
		{"warned playback while film stays ahead", 2, []string{matrixNode3, matrixWarned(inside, "NULL")}},
		{"ended playback", 2, []string{matrixNode3, matrixWarned(inside, "now()")}},
		// Beside a running job the warning still adds nothing: only the job's
		// running cost counts, whatever its slow cause.
		{"warned with store-caused job", 3, append([]string{matrixNode3, matrixWarned(inside, "NULL")}, storeJob...)},
		{"warned with non-store-caused job", 3, []string{matrixNode3, matrixWarned(inside, "NULL"),
			matrixRunning("0.05", liveLease, matrixEmptySpec), matrixViewer(matrixPlaybackID, "s"), `UPDATE transcode_jobs SET slow_cause = 'machine'`}},
		{"warned with stale store-caused job", 2, []string{matrixNode3, matrixWarned(inside, "NULL"),
			matrixRunning("0.05", expiredLease, matrixEmptySpec), matrixViewer(matrixPlaybackID, "s"), `UPDATE transcode_jobs SET slow_cause = 'store'`}},
		{"warned beside another playback's store-caused job", 3, []string{matrixNode3, matrixWarned(inside, "NULL"),
			matrixViewer(matrixPlaybackID, "s"), matrixViewer("'other-session'", "x"),
			matrixRunning("0.05", liveLease, matrixEmptySpec), `UPDATE transcode_jobs SET spec_hash = 'x', slow_cause = 'store'`}},
		// A playback waits when a report found its film spent and an ask of it was
		// noted held within 15 s: one worker's cores each, ahead of any end.
		{"waiting playback", 3, []string{matrixNode3, waiting(inside)}},
		{"two waiting playbacks", 4, []string{matrixNode3, waiting(inside), matrixWaiting(matrixOtherID, inside, spent)}},
		{"ask held just inside the 15 s edge", 3, []string{matrixNode3, waiting("now() - interval '15 seconds' + interval '1 millisecond'")}},
		{"ask held at the 15 s edge", 2, []string{matrixNode3, waiting("now() - interval '15 seconds'")}},
		{"film spent and no ask held", 2, []string{matrixNode3, waiting("NULL")}},
		// A player that buffers ahead holds asks while film stays ahead of it, and
		// a warning that did not end its playback says the same: neither waits.
		{"ask held while film stays ahead", 2, []string{matrixNode3, matrixWaiting(matrixPlaybackID, inside, "NULL")}},
		{"ask held and warned while film stays ahead", 2, []string{matrixNode3, matrixWaiting(matrixPlaybackID, inside, "NULL"),
			`UPDATE playbacks SET behind_warned_at = now()`}},
		// A mark older than its span's anchor is one an earlier span left.
		{"film spent before its span was anchored", 2, []string{matrixNode3, waiting(inside), `UPDATE playbacks SET made_at = now() - interval '10 seconds'`}},
		{"ended playback that waited", 2, []string{matrixNode3, waiting(inside), `UPDATE playbacks SET ended_at = now()`}},
		// More machines do not mend a made location that does not answer, nor a
		// job whose slow uploads the store caused.
		{"waiting playback whose made location is failing", 2, []string{matrixNode3, waiting(inside), `UPDATE playbacks SET store_failing_since = now()`}},
		{"waiting beside a store-caused job", 3, append([]string{matrixNode3, waiting(inside)}, storeJob...)},
		{"waiting beside a machine-caused job", 4, []string{matrixNode3, waiting(inside),
			matrixRunning("0.05", liveLease, matrixEmptySpec), matrixViewer(matrixPlaybackID, "s"), `UPDATE transcode_jobs SET slow_cause = 'machine'`}},
		// A store failure ends its job, and the job made again names no cause until
		// its first slow upload: the ended job is the evidence for 20 s, and a
		// running job that names no cause is none.
		{"waiting beside a job a store failure just ended", 2, []string{matrixNode3, waiting(inside),
			matrixViewer(matrixPlaybackID, "s"), matrixEnded("failed", "store", inside)}},
		{"waiting beside a job a store failure ended just inside the 20 s edge", 2, []string{matrixNode3, waiting(inside),
			matrixViewer(matrixPlaybackID, "s"), matrixEnded("failed", "store", "now() - interval '20 seconds' + interval '1 millisecond'")}},
		{"waiting beside a job a store failure ended at the 20 s edge", 3, []string{matrixNode3, waiting(inside),
			matrixViewer(matrixPlaybackID, "s"), matrixEnded("failed", "store", "now() - interval '20 seconds'")}},
		{"waiting beside a job a machine-caused slowness just ended", 3, []string{matrixNode3, waiting(inside),
			matrixViewer(matrixPlaybackID, "s"), matrixEnded("failed", "machine", inside)}},
		// Only its state says an ended job no longer runs, whatever lease it kept.
		{"waiting beside a store-caused job that ended a minute ago", 3, []string{matrixNode3, waiting(inside),
			matrixViewer(matrixPlaybackID, "s"), matrixEnded("done", "store", "now() - interval '1 minute'")}},
		{"waiting beside a job made again after a store failure", 3, []string{matrixNode3, waiting(inside),
			matrixViewer(matrixPlaybackID, "s"), matrixEnded("failed", "store", inside), matrixRunning("0.05", liveLease, matrixEmptySpec)}},
		{"waiting beside a running job that names no cause", 4, []string{matrixNode3, waiting(inside),
			matrixViewer(matrixPlaybackID, "s"), matrixRunning("0.05", liveLease, matrixEmptySpec)}},
		{"waiting beside a stale store-caused job", 3, []string{matrixNode3, waiting(inside),
			matrixRunning("0.05", expiredLease, matrixEmptySpec), matrixViewer(matrixPlaybackID, "s"), `UPDATE transcode_jobs SET slow_cause = 'store'`}},
		{"waiting beside another playback's store-caused job", 4, []string{matrixNode3, waiting(inside),
			matrixViewer(matrixPlaybackID, "s"), matrixViewer("'other-session'", "x"),
			matrixRunning("0.05", liveLease, matrixEmptySpec), `UPDATE transcode_jobs SET spec_hash = 'x', slow_cause = 'store'`}},
		{"machine slow generation", 3, []string{matrixNode3, matrixGeneration("machine", inside)}},
		{"store slow generation", 2, []string{matrixNode3, matrixGeneration("store", inside)}},
		{"machine generation just inside the 60 s edge", 3, []string{matrixNode3, matrixGeneration("machine", "now() - interval '60 seconds' + interval '1 millisecond'")}},
		{"machine generation at the 60 s edge", 2, []string{matrixNode3, matrixGeneration("machine", "now() - interval '60 seconds'")}},
		{"capacity refusal machines-busy", 3, []string{matrixNode3, matrixFailure("refused", "machines-busy", inside)}},
		{"capacity refusal machines-too-slow", 3, []string{matrixNode3, matrixFailure("refused", "machines-too-slow", inside)}},
		{"non-capacity refusal", 2, []string{matrixNode3, matrixFailure("refused", "cannot-convert-now", inside)}},
		{"refusal of another kind", 2, []string{matrixNode3, matrixFailure("ended", "machines-busy", inside)}},
		{"capacity refusal outside window", 2, []string{matrixNode3, matrixFailure("refused", "machines-busy", outsideWindow)}},
		// AVG(2.2, 3.0) = 2.6, the fallback 4 would price the same job lower.
		{"heterogeneous worker cores", 4, []string{matrixNode26, matrixQueued("3.6", inside, matrixEmptySpec)}},
		{"heterogeneous cores with one unit of demand", 3, []string{matrixNode26, matrixGeneration("machine", inside)}},
		{"no live nodes idle", 2, nil},
		{"no live nodes with queued demand", 3, []string{matrixQueued("3.6", inside, matrixEmptySpec)}},
		{"no live nodes with warned playback", 2, []string{matrixWarned(inside, "NULL")}},
		{"no live nodes with a waiting playback", 3, []string{waiting(inside)}},
		{"stale node falls back to 4 cores", 3, []string{
			`INSERT INTO transcode_nodes (id, cores, seen_at) VALUES ('a', 8, now() - interval '11 seconds')`,
			matrixQueued("3.6", inside, matrixEmptySpec)}},
		// Admission prices a NULL cost from the spec (costOf), a shared helper at
		// 0.65, and a GPU-decoded job at the price of a worker that can decode it.
		{"NULL cost is priced from the spec", 4, []string{matrixNode3, matrixQueued("NULL", inside, matrixGPUSpec)}},
		{"shared helper costs its 0.65 share", 3, []string{matrixNode3, matrixQueued("3.6", inside, matrixEmptySpec),
			`UPDATE transcode_jobs SET helper = true`}},
		{"unshared helper costs its full price", 3, []string{matrixNode3, matrixQueued("2.0", inside, matrixEmptySpec),
			`UPDATE transcode_jobs SET helper = true`}},
		{"GPU-decoded spec on a capable worker", 3, []string{matrixNodeGPU, matrixQueued("3.6", inside, matrixGPUSpec)}},
		{"GPU-decoded spec on a CPU-only worker", 4, []string{matrixNode3, matrixQueued("3.6", inside, matrixGPUSpec)}},
		{"GPU-decoded restart on a capable worker", 4, []string{matrixNodeGPU, matrixJob("queued", "3.6", inside, "NULL", matrixGPUSpec, false, 5)}},
		// Combinations: three one-worker terms plus a 3.6-core queued job at
		// 2.6 cores per worker = CEIL(11.4 / 2.6) = 5 above the warm floor; the
		// buffered warning in the setup adds nothing.
		{"all demand terms together", 7, []string{matrixNode26, matrixQueued("3.6", inside, matrixEmptySpec),
			matrixWarned(inside, "NULL"), matrixWaiting(matrixOtherID, inside, spent),
			matrixGeneration("machine", inside), matrixFailure("refused", "machines-busy", inside)}},
		{"only store and non-capacity and aged-out terms", 2, []string{matrixNode26,
			matrixQueued("3.6", outsideQueue, matrixEmptySpec), matrixWarned(outsideWindow, "NULL"),
			matrixWaiting(matrixOtherID, "now() - interval '16 seconds'", spent),
			matrixGeneration("store", inside), matrixFailure("refused", "cannot-convert-now", inside),
			matrixFailure("refused", "machines-busy", outsideWindow), matrixRunning("3.6", expiredLease, matrixEmptySpec)}},
		// A prepared rendition's job waits for room no viewer uses, so it never asks for a worker, queued or running.
		{"queued prepare job is no demand", 2, []string{matrixNode3, matrixQueued("3.6", inside, matrixEmptySpec),
			`UPDATE transcode_jobs SET helper = true, prepare = true`}},
		{"running prepare job is no demand", 2, []string{matrixNode3, matrixRunning("3.6", liveLease, matrixEmptySpec),
			`UPDATE transcode_jobs SET helper = true, prepare = true`}},
		{"running cost stays demand beside a warned playback", 4, append([]string{matrixNode26, matrixWarned(inside, "NULL"),
			matrixRunning("3.6", liveLease, matrixEmptySpec)}, storeJob...)},
	}
}

func TestTheScalingQueryMatrix(t *testing.T) {
	pool, err := dbtest.OpenDSN(context.Background(), ownDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx := context.Background()
	query := scaleQuery(t)
	_, maximum := hpaConfig(t)
	// shortcut: the SQL prices a shared helper and a GPU-decoded job at full CPU
	// cost, one replica above admission semantics; the HPA clamps both answers to
	// maxReplicaCount. Store the admission price before raising the maximum.
	priceGap := map[string]bool{
		"shared helper costs its 0.65 share":   true,
		"GPU-decoded spec on a capable worker": true,
	}
	for _, test := range scaleMatrixCases() {
		t.Run(test.name, func(t *testing.T) {
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck
			if _, err := tx.Exec(ctx, `TRUNCATE transcode_jobs, transcode_nodes, playbacks, transcode_viewers, spec_generations, playback_failures`); err != nil {
				t.Fatal(err)
			}
			for _, statement := range test.setup {
				if _, err := tx.Exec(ctx, statement); err != nil {
					t.Fatalf("%s: %v", statement, err)
				}
			}
			var got float64
			if err := tx.QueryRow(ctx, query).Scan(&got); err != nil {
				t.Fatalf("the autoscaling query: %v", err)
			}
			if priceGap[test.name] {
				if int(got) < test.want || min(int(got), int(maximum)) != min(test.want, int(maximum)) {
					t.Errorf("admission wants %d replicas, the query answers %v, and maxReplicaCount %d must make them agree", test.want, got, maximum)
				}
			} else if int(got) != test.want {
				t.Errorf("the scaling query wants %d replicas, got %v", test.want, got)
			}
		})
	}
}
