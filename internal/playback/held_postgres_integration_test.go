//go:build integration

package playback

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// livePlayback puts a live playback, of a plan that is no conversion, on pool
// and returns the device that plays it and its id.
func livePlayback(t *testing.T, pool *pgxpool.Pool) (deviceID, playbackID string) {
	t.Helper()
	deviceID, playbackID = uuid.NewString(), uuid.NewString()
	_, err := pool.Exec(context.Background(), `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_at)
		VALUES ($1::uuid, $2, $3::uuid, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), '{}', 0, 0, now() - interval '10 seconds')`,
		playbackID, []byte(uuid.NewString()), deviceID)
	if err != nil {
		t.Fatal(err)
	}
	return deviceID, playbackID
}

// aged runs the assignments on the playback's row, as its report times are aged
// in the checks that need a flag older than the checks' own run.
func aged(t *testing.T, pool *pgxpool.Pool, playbackID, assignments string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE playbacks SET `+assignments+` WHERE id = $1::uuid`, playbackID); err != nil {
		t.Fatal(err)
	}
}

func heldAt(t *testing.T, pool *pgxpool.Pool, playbackID string) *time.Time {
	t.Helper()
	var at *time.Time
	if err := pool.QueryRow(context.Background(), `SELECT held_at FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

func flagged(t *testing.T, pool *pgxpool.Pool, playbackID string) bool {
	t.Helper()
	var set bool
	if err := pool.QueryRow(context.Background(), `SELECT behind_flagged_at IS NOT NULL FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&set); err != nil {
		t.Fatal(err)
	}
	return set
}

// Each beat of a held ask puts the time on its playback's row, where the
// report of any replica reads it: later beats move it on, and a playback that
// was never held has none.
func TestAHeldAskStampsWhenItWasLastHeldOnItsPlayback(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	_, playbackID := livePlayback(t, pool)
	service := &Service{Pool: pool, Silence: Silence}
	if at := heldAt(t, pool, playbackID); at != nil {
		t.Fatalf("a playback no ask was held on was held at %v", at)
	}
	if _, err := service.beatHeld(ctx, playbackID, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	first := heldAt(t, pool, playbackID)
	if first == nil {
		t.Fatal("a beat of a held ask left no time on the playback")
	}
	if _, err := service.beatHeld(ctx, playbackID, 4*time.Second); err != nil {
		t.Fatal(err)
	}
	if later := heldAt(t, pool, playbackID); later == nil || !later.After(*first) {
		t.Errorf("a later beat left %v, want a time after the first beat's %v", later, first)
	}
	// A playback deleted meanwhile has nothing to note, and that is no failure.
	if event, err := service.beatHeld(ctx, uuid.NewString(), 2*time.Second); err != nil || event != "" {
		t.Errorf("a beat on a playback that is gone: event %q, error %v, want none", event, err)
	}
}

// An ask that is held more than the four seconds after the report that warned
// of a fall behind or ended its playback is counted, once for that report: the
// ask must have waited the four seconds itself, past a report that is that
// old, and a playback no report flagged has nothing to count.
func TestAHeldAskIsLateWhenItOutlastsTheReportThatFlaggedItsPlayback(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	service := &Service{Pool: pool, Silence: Silence}
	for _, row := range []struct {
		name  string
		aged  string        // What the report left on the row.
		held  time.Duration // How long the ask has been held.
		event string        // What is counted, or "" for nothing.
	}{
		{"a warning ten seconds ago", `behind_flagged_at = now() - interval '10 seconds'`, 6 * time.Second, "warned"},
		{"an end ten seconds ago", `behind_flagged_at = now() - interval '10 seconds', ended_at = now() - interval '10 seconds'`, 6 * time.Second, "ended"},
		{"a warning, then the viewer's own stop", `behind_flagged_at = now() - interval '10 seconds', ended_at = now()`, 6 * time.Second, "warned"},
		{"a warning that has just come", `behind_flagged_at = clock_timestamp()`, 6 * time.Second, ""},
		{"an ask that has waited three seconds", `behind_flagged_at = now() - interval '10 seconds'`, 3 * time.Second, ""},
		{"a playback no report flagged", `behind_flagged_at = NULL`, 6 * time.Second, ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			_, playbackID := livePlayback(t, pool)
			aged(t, pool, playbackID, row.aged)
			wasFlagged := flagged(t, pool, playbackID)
			event, err := service.beatHeld(ctx, playbackID, row.held)
			if err != nil {
				t.Fatal(err)
			}
			if event != row.event {
				t.Errorf("the beat counted %q, want %q", event, row.event)
			}
			if heldAt(t, pool, playbackID) == nil {
				t.Error("the beat left no time on the playback")
			}
			if now := flagged(t, pool, playbackID); now != (wasFlagged && row.event == "") {
				t.Errorf("the playback is flagged %v after the beat, want it spent exactly when it was counted", now)
			}
			if again, err := service.beatHeld(ctx, playbackID, row.held+500*time.Millisecond); err != nil || again != "" {
				t.Errorf("a beat after the count: %q, %v, want nothing more for the same report", again, err)
			}
		})
	}
}

// A report reads whether an ask was held on its playback since the report
// before, with the row's lock held, and a playback never held, or last held
// before that report, was not.
func TestAReportReadsWhetherAnAskWasHeldSinceTheReportBefore(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	service := &Service{Pool: pool, Silence: Silence}
	for _, row := range []struct {
		name string
		aged string
		want bool
	}{
		{"held after the report before", `held_at = reported_at + interval '1 second'`, true},
		{"held before the report before", `held_at = reported_at - interval '1 second'`, false},
		{"never held", `held_at = NULL`, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			deviceID, playbackID := livePlayback(t, pool)
			aged(t, pool, playbackID, row.aged)
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx)
			out, err := service.report(ctx, tx, deviceID, playbackID, 0, false, joinExpired)
			if err != nil {
				t.Fatal(err)
			}
			if out.sample.held != row.want {
				t.Errorf("the report read held %v, want %v", out.sample.held, row.want)
			}
		})
	}
}

// A report that brought no warning and no end leaves nothing for a later ask to
// be late after, so the flag of an earlier report goes.
func TestAReportThatBroughtNothingForgetsTheFlagOfTheReportBefore(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	service := &Service{Pool: pool, Silence: Silence}
	deviceID, playbackID := livePlayback(t, pool)
	aged(t, pool, playbackID, `behind_flagged_at = now() - interval '10 seconds'`)
	if _, err := service.Report(ctx, deviceID, playbackID, 0, false); err != nil {
		t.Fatal(err)
	}
	if flagged(t, pool, playbackID) {
		t.Error("a report that brought nothing left the flag of the report before")
	}
}
