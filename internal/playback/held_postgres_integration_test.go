//go:build integration

package playback

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

// livePlayback puts a live playback, of a plan that is no conversion, on pool
// and returns the device that plays it and its id.
func livePlayback(t *testing.T, pool *pgxpool.Pool) (deviceID, playbackID string) {
	t.Helper()
	ctx := context.Background()
	accountID, profileID := uuid.NewString(), uuid.NewString()
	deviceID, playbackID = uuid.NewString(), uuid.NewString()
	credHash := []byte(uuid.NewString())[:32]
	if _, err := pool.Exec(ctx, `INSERT INTO accounts (id, issuer, subject, name, groups, approved)
		VALUES ($1::uuid, 'https://idp.test', $2, 'Test Viewer', '{}', true)`, accountID, accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO profiles (id, account_id, name, limited)
		VALUES ($1::uuid, $2::uuid, 'Default', false)`, profileID, accountID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO devices (id, account_id, profile_id, app, issuer, client_id, name, credential_hash, page_key_hash)
		VALUES ($1::uuid, $2::uuid, $3::uuid, 'android-mobile', 'https://idp.test', 'jellyscale', 'Phone', $4, NULL)`, deviceID, accountID, profileID, credHash); err != nil {
		t.Fatal(err)
	}
	_, err := pool.Exec(ctx, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_at)
		VALUES ($1::uuid, $2, $3::uuid, $4::uuid, gen_random_uuid(), gen_random_uuid(), '{}', 0, 0, now() - interval '10 seconds')`,
		playbackID, []byte(uuid.NewString()), deviceID, profileID)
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
	if _, err := service.beatHeld(ctx, playbackID, 2*time.Second, time.Now()); err != nil {
		t.Fatal(err)
	}
	first := heldAt(t, pool, playbackID)
	if first == nil {
		t.Fatal("a beat of a held ask left no time on the playback")
	}
	if _, err := service.beatHeld(ctx, playbackID, 4*time.Second, time.Now()); err != nil {
		t.Fatal(err)
	}
	if later := heldAt(t, pool, playbackID); later == nil || !later.After(*first) {
		t.Errorf("a later beat left %v, want a time after the first beat's %v", later, first)
	}
	// A playback deleted meanwhile has nothing to note, and that is no failure.
	if late, err := service.beatHeld(ctx, uuid.NewString(), 2*time.Second, time.Now()); err != nil || late {
		t.Errorf("a beat on a playback that is gone: late %v, error %v, want none", late, err)
	}
}

// A note is stamped as of the moment its ask was held, not the moment it is
// written: a note that waited ten seconds for Postgres leaves a time ten seconds
// back, so a wait for the database never lengthens a hold, and no note moves the
// time back before one that came earlier.
func TestAHeldAskIsStampedAsOfWhenItWasHeldNotWhenItsNoteIsWritten(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	_, playbackID := livePlayback(t, pool)
	service := &Service{Pool: pool, Silence: Silence}
	if _, err := service.beatHeld(ctx, playbackID, 2*time.Second, time.Now().Add(-10*time.Second)); err != nil {
		t.Fatal(err)
	}
	var tenSecondsBack bool
	if err := pool.QueryRow(ctx, `SELECT held_at <= clock_timestamp() - interval '10 seconds' FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&tenSecondsBack); err != nil {
		t.Fatal(err)
	}
	if !tenSecondsBack {
		t.Errorf("a note written ten seconds after the hold stamped %v, want a time at least ten seconds back", heldAt(t, pool, playbackID))
	}
	stamped := heldAt(t, pool, playbackID)
	if _, err := service.beatHeld(ctx, playbackID, 2*time.Second, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	if after := heldAt(t, pool, playbackID); !after.Equal(*stamped) {
		t.Errorf("a note of an earlier moment moved the time from %v to %v, want it kept", stamped, after)
	}
}

// An ask that is held more than the four seconds after the report that warned
// of a fall behind is counted, once for that report: the ask must have waited the
// four seconds itself, past a report that is that old when it was held, and a
// playback no report flagged has nothing to count.
func TestAHeldAskIsLateWhenItOutlastsTheReportThatWarnedItsPlayback(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	service := &Service{Pool: pool, Silence: Silence}
	for _, row := range []struct {
		name string
		aged string        // What the report left on the row.
		held time.Duration // How long the ask has been held.
		ago  time.Duration // How long before its note was written the ask was held.
		late bool
	}{
		{"a warning ten seconds ago", `behind_flagged_at = now() - interval '10 seconds'`, 6 * time.Second, 0, true},
		{"a warning, then the viewer's own stop", `behind_flagged_at = now() - interval '10 seconds', ended_at = now()`, 6 * time.Second, 0, true},
		{"a warning that has just come", `behind_flagged_at = clock_timestamp()`, 6 * time.Second, 0, false},
		{"an ask that has waited three seconds", `behind_flagged_at = now() - interval '10 seconds'`, 3 * time.Second, 0, false},
		{"a playback no report flagged", `behind_flagged_at = NULL`, 6 * time.Second, 0, false},
		// The warning was eight seconds back when the note was written, five when
		// the ask was held: held more than four seconds after it.
		{"a note written three seconds late for an ask held after the warning", `behind_flagged_at = now() - interval '8 seconds'`, 6 * time.Second, 3 * time.Second, true},
		// Five seconds back when the note was written, two when the ask was held:
		// the write is what is more than four seconds after the warning.
		{"a note written three seconds late for an ask held soon after the warning", `behind_flagged_at = now() - interval '5 seconds'`, 6 * time.Second, 3 * time.Second, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			_, playbackID := livePlayback(t, pool)
			aged(t, pool, playbackID, row.aged)
			wasFlagged := flagged(t, pool, playbackID)
			at := time.Now().Add(-row.ago)
			late, err := service.beatHeld(ctx, playbackID, row.held, at)
			if err != nil {
				t.Fatal(err)
			}
			if late != row.late {
				t.Errorf("the beat counted late %v, want %v", late, row.late)
			}
			if heldAt(t, pool, playbackID) == nil {
				t.Error("the beat left no time on the playback")
			}
			if now := flagged(t, pool, playbackID); now != (wasFlagged && !row.late) {
				t.Errorf("the playback is flagged %v after the beat, want it spent exactly when it was counted", now)
			}
			if again, err := service.beatHeld(ctx, playbackID, row.held+500*time.Millisecond, at); err != nil || again {
				t.Errorf("a beat after the count: late %v, %v, want nothing more for the same report", again, err)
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
			out, err := service.report(ctx, tx, deviceID, playbackID, 0, false, "", joinExpired, 0)
			if err != nil {
				t.Fatal(err)
			}
			if out.sample.held != row.want {
				t.Errorf("the report read held %v, want %v", out.sample.held, row.want)
			}
		})
	}
}

// An ask noted after a report read its clock and before it had its playback's row
// is read by that report, and by no report after it: the report is timed no
// earlier than the note it read.
func TestAHoldNotedWhileAReportWaitsForItsRowIsReadByThatReportOnly(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	service := &Service{Pool: pool, Silence: Silence}
	deviceID, playbackID := livePlayback(t, pool)
	noting, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer noting.Rollback(ctx) //nolint:errcheck // Rolls back only a note that did not commit.
	if _, err := noting.Exec(ctx, `SELECT 1 FROM playbacks WHERE id = $1::uuid FOR UPDATE`, playbackID); err != nil {
		t.Fatal(err)
	}
	reported := make(chan reportOutcome, 1)
	failed := make(chan error, 1)
	go func() {
		out, err := reportOnce(ctx, pool, service, deviceID, playbackID)
		failed <- err
		reported <- out
	}()
	servertest.WaitUntil(t, "the report waiting for the row the note holds", func() bool {
		var waiting int
		err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE '%AND device_id = $2::uuid FOR UPDATE%'`).Scan(&waiting)
		return err == nil && waiting == 1
	})
	if _, err := noting.Exec(ctx, `UPDATE playbacks SET held_at = clock_timestamp() WHERE id = $1::uuid`, playbackID); err != nil {
		t.Fatal(err)
	}
	if err := noting.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-failed; err != nil {
		t.Fatal(err)
	}
	if first := <-reported; !first.sample.held {
		t.Error("the report that had the row after the note read no ask held")
	}
	second, err := reportOnce(ctx, pool, service, deviceID, playbackID)
	if err != nil {
		t.Fatal(err)
	}
	if second.sample.held {
		t.Error("the report after it read an ask held, though none was held since the report before")
	}
}

// reportOnce is one report of the playback, in a transaction of its own.
func reportOnce(ctx context.Context, pool *pgxpool.Pool, service *Service, deviceID, playbackID string) (reportOutcome, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return reportOutcome{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // Rolls back only a report that did not commit.
	out, err := service.report(ctx, tx, deviceID, playbackID, 0, false, "", joinExpired, 0)
	if err != nil {
		return out, err
	}
	return out, tx.Commit(ctx)
}

// A stall is flagged by the report that warned of it and forgotten when the viewer
// recovers, however many reports come between: a report that finds the warning
// given already, and so warns no more, leaves the flag as it was, a flag spent on
// a counted ask is not set again for the same stall, and a report that ends the
// playback flags nothing. The report that first finds the film ahead spent does
// not end the playback, so it warns and flags as any other. Any film still ahead
// of the viewer, 12 s of it as well as a minute, is warned and flagged alike. A
// report that finds under two pieces lost warns of nothing; once warned, a stall
// is held while a piece or more is lost and forgotten under a piece, and by the
// first report of a span begun afresh, whose loss is not judged yet.
func TestAStallIsFlaggedByItsWarningAndForgottenWithItsRecovery(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	service := &Service{Pool: pool, Silence: Silence, Making: &transcode.Jobs{}}
	at := time.Now().Truncate(time.Microsecond)
	judged := func(aheadMs, shortfallMs int64) madeSample {
		return madeSample{valid: true, spanned: true, hash: "spec", at: at, aheadMs: aheadMs, shortfallMs: shortfallMs}
	}
	// A report ends the playback once an earlier one found its film spent and a piece was lost since.
	ending := func(aheadMs, shortfallMs int64) madeSample {
		sample := judged(aheadMs, shortfallMs)
		sample.lostMs = pieceMs
		return sample
	}
	behind := int64(madeSlackMs + 1000)
	tenSecondsAgo := `behind_warned_at = now() - interval '10 seconds', behind_flagged_at = now() - interval '10 seconds'`
	for _, row := range []struct {
		name    string
		aged    string // What the reports before left on the row.
		sample  madeSample
		warns   bool
		warned  bool   // The row is marked as warned after.
		flagged string // The flag after: "" for none, "kept" for the one before, "now" for this report's.
	}{
		{"the first report that warns", `behind_warned_at = NULL, behind_flagged_at = NULL`, judged(30_000, behind), true, true, "now"},
		{"the first report that warns with 12 s ahead", `behind_warned_at = NULL, behind_flagged_at = NULL`, judged(12_000, behind), true, true, "now"},
		{"a report after the warning, which warns no more", tenSecondsAgo, judged(26_000, behind), false, true, "kept"},
		{"a report after the warning with 12 s ahead, which warns no more", tenSecondsAgo, judged(12_000, behind), false, true, "kept"},
		{"a report after an ask was counted", `behind_warned_at = now() - interval '10 seconds', behind_flagged_at = NULL`, judged(26_000, behind), false, true, ""},
		{"a report that finds the viewer recovered", tenSecondsAgo, judged(30_000, 0), false, false, ""},
		{"a report that finds a piece and a half lost, too little to warn", `behind_warned_at = NULL, behind_flagged_at = NULL`, judged(30_000, 6_000), false, false, ""},
		{"a report after the warning that still finds a piece and a half lost", tenSecondsAgo, judged(30_000, 6_000), false, true, "kept"},
		{"a report after the warning that finds under a piece lost", tenSecondsAgo, judged(30_000, 3_000), false, false, ""},
		{"the first report of a span begun afresh", tenSecondsAgo, madeSample{valid: true, hash: "spec", at: at, aheadMs: 30_000}, false, false, ""},
		{"the report that finds the film spent, which does not end the playback yet", `behind_warned_at = NULL, behind_flagged_at = NULL`, judged(2_000, behind), true, true, "now"},
		{"the report that ends the playback", `behind_warned_at = NULL, behind_flagged_at = NULL`, ending(2_000, behind), true, false, ""},
	} {
		t.Run(row.name, func(t *testing.T) {
			_, playbackID := livePlayback(t, pool)
			aged(t, pool, playbackID, row.aged)
			var warnedBefore, flagBefore *time.Time
			if err := pool.QueryRow(ctx, `SELECT behind_warned_at, behind_flagged_at FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&warnedBefore, &flagBefore); err != nil {
				t.Fatal(err)
			}
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(ctx) //nolint:errcheck // Rolls back only a report that did not commit.
			notice := service.fallingBehind(ctx, tx, playbackID, row.sample, warnedBefore)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			if (notice != nil) != row.warns {
				t.Errorf("the report warned %v, want %v", notice != nil, row.warns)
			}
			var warned bool
			var flag *time.Time
			if err := pool.QueryRow(ctx, `SELECT behind_warned_at IS NOT NULL, behind_flagged_at FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&warned, &flag); err != nil {
				t.Fatal(err)
			}
			if warned != row.warned {
				t.Errorf("the playback is marked as warned %v, want %v", warned, row.warned)
			}
			switch {
			case row.flagged == "" && flag != nil:
				t.Errorf("the playback is flagged at %v, want no flag", flag)
			case row.flagged == "now" && (flag == nil || !flag.Equal(at)):
				t.Errorf("the playback is flagged at %v, want the report's clock, %v", flag, at)
			case row.flagged == "kept" && (flag == nil || !flag.Equal(*flagBefore)):
				t.Errorf("the playback is flagged at %v, want the flag it had, %v", flag, flagBefore)
			}
		})
	}
}

// A report that read nothing of the film leaves the flag of the stall as it was:
// only a report that read it ends the stall, by finding the viewer recovered or
// its span begun afresh.
func TestAReportThatJudgedNothingLeavesTheFlagOfTheStall(t *testing.T) {
	ctx := context.Background()
	pool := ownPlaybackPool(t)
	service := &Service{Pool: pool, Silence: Silence}
	deviceID, playbackID := livePlayback(t, pool)
	aged(t, pool, playbackID, `behind_warned_at = now() - interval '10 seconds', behind_flagged_at = now() - interval '10 seconds'`)
	if _, err := service.Report(ctx, deviceID, playbackID, 0, false); err != nil {
		t.Fatal(err)
	}
	if !flagged(t, pool, playbackID) {
		t.Error("a report that judged nothing forgot the flag of the stall")
	}
}
