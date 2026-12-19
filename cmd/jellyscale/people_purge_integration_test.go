//go:build integration

package main_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/testenv/servertest"
)

const (
	householdID = "a1000000-0000-4000-8000-000000000001"
	cousinsID   = "a1000000-0000-4000-8000-000000000002"

	keptID     = "b1000000-0000-4000-8000-000000000001" // The household's earliest person who stays.
	guestID    = "b1000000-0000-4000-8000-000000000002" // The household's person who was removed.
	newestID   = "b1000000-0000-4000-8000-000000000003" // The household's latest person who stays.
	cousinID   = "b1000000-0000-4000-8000-000000000004" // The cousins' person who was removed.
	neighborID = "b1000000-0000-4000-8000-000000000005" // The cousins' person who stays.

	onGuestID  = "c1000000-0000-4000-8000-000000000001" // A device still on the removed guest.
	onNewestID = "c1000000-0000-4000-8000-000000000002"
	onNeighbor = "c1000000-0000-4000-8000-000000000003"

	harborID = "d1000000-0000-4000-8000-000000000001"
	cliffID  = "d1000000-0000-4000-8000-000000000002"
)

// removedPeopleFixture is two accounts that each removed a person and kept
// everything the removal leaves behind, plus what each stays person kept, so a
// purge can be shown to take the guest's and no one else's.
func removedPeopleFixture(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	insertAccount(t, pool, householdID, "Ada Household")
	insertAccount(t, pool, cousinsID, "Cyd Relatives")
	insertPerson(t, pool, keptID, householdID, "Ada", "2026-01-01T00:00:00Z", "")
	insertPerson(t, pool, guestID, householdID, "Guest", "2026-01-02T00:00:00Z", "2026-03-01T10:00:00Z")
	insertPerson(t, pool, newestID, householdID, "Newest", "2026-01-03T00:00:00Z", "")
	insertPerson(t, pool, cousinID, cousinsID, "Cousin", "2026-01-04T00:00:00Z", "2026-03-02T10:00:00Z")
	insertPerson(t, pool, neighborID, cousinsID, "Neighbor", "2026-01-05T00:00:00Z", "")
	insertDevice(t, pool, onGuestID, householdID, guestID, "android-mobile", "Old Phone")
	insertDevice(t, pool, onNewestID, householdID, newestID, "apple-mobile", "Tablet")
	insertDevice(t, pool, onNeighbor, cousinsID, neighborID, "android-mobile", "Relatives Phone")
	insertTitle(t, pool, harborID, "Harbor End", 1)
	insertTitle(t, pool, cliffID, "Cliff Walk", 2)

	for _, kept := range []struct{ profile, title string }{
		{guestID, harborID}, {guestID, cliffID}, {keptID, harborID}, {cousinID, harborID},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO places (profile_id, title_id, position_ms, moved_at) VALUES ($1::uuid, $2::uuid, 5000, now())`,
			kept.profile, kept.title); err != nil {
			t.Fatal(err)
		}
	}
	for _, profile := range []string{guestID, keptID, cousinID} {
		if _, err := pool.Exec(ctx, `INSERT INTO profile_track_picks (profile_id, title_id, audio_track_id, subtitle_track_id) VALUES ($1::uuid, $2::uuid, 'a1', 's1')`,
			profile, harborID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE profiles SET audio_mode = 'preferred', preferred_audio_language = 'private-language-marker' WHERE id = $1::uuid`, guestID); err != nil {
		t.Fatal(err)
	}
	for _, code := range []struct{ code, profile, account string }{
		{"guestcode", guestID, householdID}, {"keptcode", keptID, householdID}, {"cousincode", cousinID, cousinsID}, {"opencode", "", ""},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO tv_sign_ins (code, challenge, app, expires_at, approved_account, approved_profile)
			VALUES ($1, convert_to($1, 'UTF8'), 'tv', now() + interval '10 minutes', NULLIF($3, '')::uuid, NULLIF($2, '')::uuid)`,
			code.code, code.profile, code.account); err != nil {
			t.Fatal(err)
		}
	}
	// Ended and silent playbacks of the guest and of two who stay, as a viewer's
	// last week of viewing leaves them.
	insertPersonPlayback(t, pool, "e1000000-0000-4000-8000-000000000001", guestID, onGuestID, harborID, "ended")
	insertPersonPlayback(t, pool, "e1000000-0000-4000-8000-000000000002", guestID, onGuestID, cliffID, "silent")
	insertPersonPlayback(t, pool, "e1000000-0000-4000-8000-000000000003", keptID, onNewestID, harborID, "ended")
	insertPersonPlayback(t, pool, "e1000000-0000-4000-8000-000000000004", cousinID, onNeighbor, harborID, "ended")
	for _, viewer := range []struct{ session, spec, profile string }{
		{"e1000000-0000-4000-8000-000000000001", "spec-one", guestID},
		{"e1000000-0000-4000-8000-000000000002", "spec-two", guestID},
		{"e1000000-0000-4000-8000-000000000003", "spec-one", keptID},
		{"e1000000-0000-4000-8000-000000000004", "spec-three", cousinID},
	} {
		if _, err := pool.Exec(ctx, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id) VALUES ($1, $2, $3::uuid, $1)`,
			viewer.session, viewer.spec, viewer.profile); err != nil {
			t.Fatal(err)
		}
	}
}

// insertPerson adds a person to an account, removed at the time given unless it is empty.
func insertPerson(t *testing.T, pool *pgxpool.Pool, id, accountID, name, created, removed string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO profiles (id, account_id, name, created_at, hidden_at)
		VALUES ($1::uuid, $2::uuid, $3, $4::timestamptz, NULLIF($5, '')::timestamptz)`,
		id, accountID, name, created, removed); err != nil {
		t.Fatal(err)
	}
}

// insertPersonPlayback adds a playback that is no longer live: one that ended, or one that fell silent.
func insertPersonPlayback(t *testing.T, pool *pgxpool.Pool, id, profileID, deviceID, titleID, how string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_position_ms, paused, started_at, reported_at, ended_at, ended_because)
		VALUES ($1::uuid, $2, $3::uuid, $4::uuid, $5::uuid, $6::uuid, '{}'::jsonb, 0, 0, 0, false, now() - interval '2 hours', now() - interval '1 hour',
			CASE WHEN $7 = 'ended' THEN now() - interval '1 hour' END, CASE WHEN $7 = 'ended' THEN 'ended' END)`,
		id, secretHash(id), deviceID, profileID, titleID, "f1000000-0000-4000-8000-000000000001", how); err != nil {
		t.Fatal(err)
	}
}

// keptOf counts what each table keeps of a person, and the rows that name them
// in an account's devices and a TV's pending sign-ins.
func keptOf(t *testing.T, pool *pgxpool.Pool, profileID string) map[string]string {
	t.Helper()
	kept := map[string]string{}
	for table, query := range map[string]string{
		"profiles":           `SELECT count(*) FROM profiles WHERE id = $1::uuid`,
		"devices":            `SELECT count(*) FROM devices WHERE profile_id = $1::uuid`,
		"tv sign-ins":        `SELECT count(*) FROM tv_sign_ins WHERE approved_profile = $1::uuid`,
		"places":             `SELECT count(*) FROM places WHERE profile_id = $1::uuid`,
		"track picks":        `SELECT count(*) FROM profile_track_picks WHERE profile_id = $1::uuid`,
		"playbacks":          `SELECT count(*) FROM playbacks WHERE profile_id = $1::uuid`,
		"conversion viewers": `SELECT count(*) FROM transcode_viewers WHERE user_id = $1::uuid`,
	} {
		kept[table] = deployRow(t, pool, query, profileID)
	}
	return kept
}

func wantKept(t *testing.T, what string, pool *pgxpool.Pool, profileID string, want map[string]string) {
	t.Helper()
	got := keptOf(t, pool, profileID)
	for table, count := range want {
		if got[table] != count {
			t.Errorf("%s: %s keeps %s rows of %s, want %s (all: %v)", what, table, got[table], profileID, count, got)
		}
	}
}

const keptNothing = "0"

// livePlaying is what a purge says when a playback of the person is live.
const livePlaying = "Not done: a playback of that person is live. Wait for it to end, or end it with: jellyscale playback stop --config FILE --playback ID (jellyscale playback list names it).\n"

// The operator lists the people removed from any account and not yet purged,
// with the account each belongs to and when they were removed, and nothing that
// they kept. The account view shows no one removed.
func TestOperatorListsRemovedPeopleOfEveryAccount(t *testing.T) {
	database := servertest.NewDatabase(t)
	pool := operatorPool(t, database)
	removedPeopleFixture(t, pool)

	env := servertest.Env(database.Password)
	config := servertest.ConfigFile(t, servertest.Settings(t, database, "127.0.0.1:0"))
	code, out := runCommand(t, env, "people", "list", "--config", config)
	if code != 0 {
		t.Fatalf("people list exited %d:\n%s", code, out)
	}
	want := "id\taccount\tname\tremovedAt\n" +
		guestID + "\t" + householdID + "\tGuest\t2026-03-01T10:00:00Z\n" +
		cousinID + "\t" + cousinsID + "\tCousin\t2026-03-02T10:00:00Z\n"
	if out != want {
		t.Errorf("people list printed:\n%s\nwant:\n%s", out, want)
	}
	for _, unwanted := range []string{keptID, "Ada", newestID, neighborID, "private-language-marker", "5000"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("people list showed %q:\n%s", unwanted, out)
		}
	}

	code, out = runCommand(t, env, "account", "view", "--config", config)
	if code != 0 {
		t.Fatalf("account view exited %d:\n%s", code, out)
	}
	for _, unwanted := range []string{guestID, "Guest", cousinID, "Cousin"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("account view showed the removed %q:\n%s", unwanted, out)
		}
	}
}

// A purge refuses what it must not take, and changes nothing when it does: a
// person who is not removed, one that does not exist, a request that names no
// one, and a person whose playback is live. Once that playback is ended by the
// operator, the same purge goes through.
func TestOperatorPurgeRefusesWhatItMustNotTakeAndChangesNothing(t *testing.T) {
	database := servertest.NewDatabase(t)
	pool := operatorPool(t, database)
	removedPeopleFixture(t, pool)
	livePlayback := "e1000000-0000-4000-8000-000000000009"
	if _, err := pool.Exec(context.Background(), `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_position_ms, paused, reported_at)
		VALUES ($1::uuid, $2, $3::uuid, $4::uuid, $5::uuid, $6::uuid, '{}'::jsonb, 0, 0, 0, false, now())`,
		livePlayback, secretHash("a playback that is live"), onGuestID, guestID, harborID, "f1000000-0000-4000-8000-000000000001"); err != nil {
		t.Fatal(err)
	}

	env := servertest.Env(database.Password)
	config := servertest.ConfigFile(t, servertest.Settings(t, database, "127.0.0.1:0"))
	before := keptOf(t, pool, guestID)
	for _, row := range []struct {
		label string
		args  []string
		out   string
	}{
		{"a person who stays", []string{"people", "purge", "--config", config, "--profile", keptID},
			"Not done: that person is not removed, and only a removed person can be purged.\n"},
		{"an unknown person", []string{"people", "purge", "--config", config, "--profile", "b1000000-0000-4000-8000-0000000000ff"},
			"Not done: no person has that id.\n"},
		{"a misshapen id", []string{"people", "purge", "--config", config, "--profile", "not-a-uuid"},
			"Not done: no person has that id.\n"},
		{"no person named", []string{"people", "purge", "--config", config},
			"Not done: name the person with --profile, as: jellyscale people purge --config FILE --profile ID.\n"},
		{"no configuration named", []string{"people", "purge", "--profile", guestID},
			"Not started: name the configuration file with --config.\n"},
		{"no verb", []string{"people"},
			"Not done: name what to do with people: list or purge.\n"},
		{"a person with a live playback", []string{"people", "purge", "--config", config, "--profile", guestID}, livePlaying},
	} {
		code, out := runCommand(t, env, row.args...)
		if code != 1 || out != row.out {
			t.Errorf("%s: exit %d, output %q; want exit 1 and %q", row.label, code, out, row.out)
		}
	}
	wantKept(t, "after the refused purges", pool, guestID, before)
	wantKept(t, "after the refused purges", pool, keptID, map[string]string{"profiles": "1", "places": "1", "track picks": "1", "playbacks": "1", "conversion viewers": "1"})

	if code, out := runCommand(t, env, "playback", "stop", "--config", config, "--playback", livePlayback); code != 0 {
		t.Fatalf("playback stop exited %d:\n%s", code, out)
	}
	code, out := runCommand(t, env, "people", "purge", "--config", config, "--profile", guestID)
	if want := "Person " + guestID + " purged.\n"; code != 0 || out != want {
		t.Fatalf("the purge after the playback was stopped: exit %d, output %q; want exit 0 and %q", code, out, want)
	}
	wantKept(t, "after the purge", pool, guestID, map[string]string{"profiles": keptNothing})
}

// A purge takes the removed person and what was kept of them in every table that
// names a person, and takes no one else's: their places, track picks, playbacks
// and conversion-viewer rows, the TV sign-ins they approved, and their row with
// its language choices and name. Devices still on them move to the earliest
// person who stays. Another account's removed person is kept until it is purged.
func TestOperatorPurgeTakesWhatWasKeptOfARemovedPersonAndNoOneElses(t *testing.T) {
	database := servertest.NewDatabase(t)
	pool := operatorPool(t, database)
	removedPeopleFixture(t, pool)
	wantKept(t, "before the purge", pool, guestID, map[string]string{
		"profiles": "1", "devices": "1", "tv sign-ins": "1", "places": "2", "track picks": "1", "playbacks": "2", "conversion viewers": "2",
	})

	env := servertest.Env(database.Password)
	config := servertest.ConfigFile(t, servertest.Settings(t, database, "127.0.0.1:0"))
	code, out := runCommand(t, env, "people", "purge", "--config", config, "--profile", strings.ToUpper(guestID))
	if want := "Person " + strings.ToUpper(guestID) + " purged.\n"; code != 0 || out != want {
		t.Fatalf("people purge exited %d, output %q; want exit 0 and %q", code, out, want)
	}

	wantKept(t, "the purged person", pool, guestID, map[string]string{
		"profiles": keptNothing, "devices": keptNothing, "tv sign-ins": keptNothing, "places": keptNothing,
		"track picks": keptNothing, "playbacks": keptNothing, "conversion viewers": keptNothing,
	})
	// Their conversion viewers' rows stay, so that the sweep that ages out a
	// spec's segments still finds them, but name no one and are stopped: with no
	// person left to stop them by, nothing else would end the claim they make on
	// the spec's conversions.
	if rows := deployRow(t, pool, `SELECT count(*) FROM transcode_viewers WHERE play_session_id IN ($1, $2)
		AND user_id = '00000000-0000-0000-0000-000000000000' AND stopped`,
		"e1000000-0000-4000-8000-000000000001", "e1000000-0000-4000-8000-000000000002"); rows != "2" {
		t.Errorf("%s conversion viewer rows of the purged person's playbacks remain stopped and naming no one, want 2", rows)
	}
	if stopped := deployRow(t, pool, `SELECT count(*) FROM transcode_viewers WHERE stopped`); stopped != "2" {
		t.Errorf("%s conversion viewer rows are stopped after the purge, want only the purged person's 2", stopped)
	}
	for device, want := range map[string]string{onGuestID: keptID, onNewestID: newestID, onNeighbor: neighborID} {
		if got := deployRow(t, pool, `SELECT profile_id::text FROM devices WHERE id = $1::uuid`, device); got != want {
			t.Errorf("device %s acts as %s after the purge, want %s", device, got, want)
		}
	}
	if codes := deployRow(t, pool, `SELECT string_agg(code, ' ' ORDER BY code) FROM tv_sign_ins`); codes != "cousincode keptcode opencode" {
		t.Errorf("the TV sign-ins after the purge are %q, want those of no purged person", codes)
	}
	wantKept(t, "the person who stays", pool, keptID, map[string]string{
		"profiles": "1", "places": "1", "track picks": "1", "playbacks": "1", "conversion viewers": "1",
	})
	wantKept(t, "the other account's removed person", pool, cousinID, map[string]string{
		"profiles": "1", "devices": keptNothing, "tv sign-ins": "1", "places": "1", "track picks": "1", "playbacks": "1", "conversion viewers": "1",
	})
	if name := deployRow(t, pool, `SELECT count(*) FROM profiles WHERE account_id = $1::uuid AND lower(name) = 'guest'`, householdID); name != "0" {
		t.Errorf("the purged person's name is still kept by %s rows", name)
	}

	code, out = runCommand(t, env, "people", "list", "--config", config)
	if want := "id\taccount\tname\tremovedAt\n" + cousinID + "\t" + cousinsID + "\tCousin\t2026-03-02T10:00:00Z\n"; code != 0 || out != want {
		t.Errorf("people list after the purge: exit %d, output %q; want only the other account's removed person: %q", code, out, want)
	}
	code, out = runCommand(t, env, "people", "purge", "--config", config, "--profile", guestID)
	if want := "Not done: no person has that id.\n"; code != 1 || out != want {
		t.Errorf("purging the purged person again: exit %d, output %q; want exit 1 and %q", code, out, want)
	}
}
