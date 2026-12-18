//go:build integration

package main_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
	"jellyscale/internal/people"
	"jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
)

func operatorPool(t *testing.T, database servertest.Database) *pgxpool.Pool {
	t.Helper()
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: database.Name, User: database.User, Password: database.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func secretHash(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

func insertAccount(t *testing.T, pool *pgxpool.Pool, id, name string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO accounts (id, issuer, subject, name, email, state)
		VALUES ($1::uuid, 'https://id.example.test', $2, $3, $2 || '@example.test', 'active')`, id, id, name); err != nil {
		t.Fatal(err)
	}
}

func insertProfile(t *testing.T, pool *pgxpool.Pool, id, accountID, name string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO profiles (id, account_id, name) VALUES ($1::uuid, $2::uuid, $3)`,
		id, accountID, name); err != nil {
		t.Fatal(err)
	}
}

func insertDevice(t *testing.T, pool *pgxpool.Pool, id, accountID, profileID, app, name string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO devices (id, account_id, profile_id, app, issuer, client_id, credential_hash, name, created_at, last_used_at)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, 'https://id.example.test', 'jellyscale', $5, $6,
			'2026-01-02T03:04:05Z', '2026-01-02T03:04:05.123456Z')`,
		id, accountID, profileID, app, []byte("credential-private-"+id), name); err != nil {
		t.Fatal(err)
	}
}

func insertTitle(t *testing.T, pool *pgxpool.Pool, id, name string, created int64) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `INSERT INTO items (id, kind, name, year, name_key, created)
		VALUES ($1::uuid, 'film', $2, 2004, 'film|' || lower($2) || '|2004|', $3)`, id, name, created); err != nil {
		t.Fatal(err)
	}
}

// The operator's account view lists every signed-in account with its profiles
// and devices, and the playback list lists each live playback with its title,
// delivery and state. Neither shows watched history, preferences, credentials
// or any other private fact.
func TestOperatorListsSignedInAccountsAndLivePlaybacksWithoutPrivateFacts(t *testing.T) {
	database := servertest.NewDatabase(t)
	pool := operatorPool(t, database)
	ctx := context.Background()

	const (
		signedInID = "10000000-0000-4000-8000-000000000001"
		noDeviceID = "10000000-0000-4000-8000-000000000002"
		offID      = "10000000-0000-4000-8000-000000000003"
		profileOne = "20000000-0000-4000-8000-000000000001"
		profileTwo = "20000000-0000-4000-8000-000000000002"
		deviceOne  = "30000000-0000-4000-8000-000000000001"
		deviceTwo  = "30000000-0000-4000-8000-000000000002"
		unusedProf = "20000000-0000-4000-8000-000000000011"
		alphaID    = "40000000-0000-4000-8000-000000000001"
		betaID     = "40000000-0000-4000-8000-000000000002"
		gammaID    = "40000000-0000-4000-8000-000000000003"
		endedID    = "40000000-0000-4000-8000-000000000004"
		silentID   = "50000000-0000-4000-8000-000000000001"
		watchedID  = "40000000-0000-4000-8000-000000000005"
		versionID  = "60000000-0000-4000-8000-000000000001"
	)
	insertAccount(t, pool, signedInID, "Alice Viewer")
	insertAccount(t, pool, noDeviceID, "Bob Signed-Out")
	insertAccount(t, pool, offID, "Carol Off")
	if _, err := pool.Exec(ctx, `UPDATE accounts SET state = 'off' WHERE id = $1::uuid`, offID); err != nil {
		t.Fatal(err)
	}
	insertProfile(t, pool, profileOne, signedInID, "Living Room")
	insertProfile(t, pool, profileTwo, signedInID, "Guest")
	insertProfile(t, pool, unusedProf, noDeviceID, "Unused")
	insertProfile(t, pool, "20000000-0000-4000-8000-000000000012", offID, "Off Profile")
	insertDevice(t, pool, "30000000-0000-4000-8000-000000000003", offID, "20000000-0000-4000-8000-000000000012", "android-mobile", "Off Phone")
	insertDevice(t, pool, deviceOne, signedInID, profileOne, "android-mobile", "Pixel 8")
	insertDevice(t, pool, deviceTwo, signedInID, profileTwo, "apple-mobile", "")

	// Private facts that no operator listing may show.
	const (
		preferredLanguage = "private-language-marker"
		trackChoice       = "private-track-choice-marker"
		credentialMarker  = "private-credential-marker"
		sealedMarker      = "private-sealed-marker"
	)
	if _, err := pool.Exec(ctx, `UPDATE profiles SET audio_mode = 'preferred', preferred_audio_language = $1,
		subtitle_mode = 'always', preferred_subtitle_language = $1 WHERE id = $2::uuid`, preferredLanguage, profileOne); err != nil {
		t.Fatal(err)
	}
	insertTitle(t, pool, watchedID, "Private Watched Tide", 1)
	insertTitle(t, pool, alphaID, "Alpha Tide", 2)
	insertTitle(t, pool, betaID, "Beta Tide", 3)
	insertTitle(t, pool, gammaID, "Gamma Tide", 4)
	if _, err := pool.Exec(ctx, `INSERT INTO profile_track_picks (profile_id, title_id, audio_track_id, subtitle_track_id)
		VALUES ($1::uuid, $2::uuid, $3, $3)`, profileOne, watchedID, trackChoice); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO places (profile_id, title_id, position_ms, moved_at) VALUES ($1::uuid, $2::uuid, 987654321, now())`,
		profileOne, watchedID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE devices SET credential_hash = $2 WHERE id = $1::uuid`, deviceOne, []byte(credentialMarker+"-1")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO provider_grants (account_id, issuer, client_id, refresh_sealed, check_at)
		VALUES ($1::uuid, 'https://id.example.test', 'jellyscale', $2, now())`, signedInID, []byte(sealedMarker)); err != nil {
		t.Fatal(err)
	}

	insertPlayback := func(id, titleID, secret string, plan string, paused bool, reportedAgo string, ended bool) {
		t.Helper()
		endedAt := "NULL"
		if ended {
			endedAt = "now()"
		}
		reported := "now()"
		if reportedAgo != "" {
			reported = "now() - interval '" + reportedAgo + "'"
		}
		if _, err := pool.Exec(ctx, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_position_ms, paused, started_at, reported_at, ended_at, ended_because)
			VALUES ($1::uuid, $2, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7::jsonb, 0, 0, 0, $8, now() - interval '1 minute', `+reported+`, `+endedAt+`, CASE WHEN $9 THEN 'ended' END)`,
			id, secretHash(secret), deviceOne, profileOne, titleID, versionID, plan, paused, ended); err != nil {
			t.Fatal(err)
		}
	}
	fileSecret := base64.RawURLEncoding.EncodeToString([]byte("01234567890123456789012345678901"))
	convertedSecret := base64.RawURLEncoding.EncodeToString([]byte("12345678901234567890123456789012"))
	reencodedSecret := base64.RawURLEncoding.EncodeToString([]byte("23456789012345678901234567890123"))
	insertPlayback(alphaID, alphaID, fileSecret, `{}`, false, "", false)
	insertPlayback(betaID, betaID, convertedSecret, `{"delivery":"hls"}`, true, "", false)
	insertPlayback(gammaID, gammaID, reencodedSecret, `{"delivery":"hls","reencoded":true}`, false, "", false)
	insertPlayback(endedID, alphaID, base64.RawURLEncoding.EncodeToString([]byte("34567890123456789012345678901234")), `{}`, false, "", true)
	insertPlayback(silentID, alphaID, base64.RawURLEncoding.EncodeToString([]byte("45678901234567890123456789012345")), `{}`, false, "3 minutes", false)

	env := servertest.Env(database.Password)
	config := servertest.ConfigFile(t, servertest.Settings(t, database, "127.0.0.1:0"))

	code, out := runCommand(t, env, "account", "view", "--config", config)
	if code != 0 {
		t.Fatalf("account view exited %d:\n%s", code, out)
	}
	for _, want := range []string{
		"accounts:\n", "profiles:\n", "devices:\n",
		signedInID, "Alice Viewer", profileOne, "Living Room", profileTwo, "Guest",
		deviceOne, "android-mobile", "Pixel 8", profileOne,
		deviceTwo, "apple-mobile", "2026-01-02T03:04:05Z", "2026-01-02T03:04:05.123456Z",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("account view is missing %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{
		noDeviceID, "Bob Signed-Out", offID, "Carol Off", unusedProf, "Unused", "Off Profile", "Off Phone", "30000000-0000-4000-8000-000000000003",
		preferredLanguage, trackChoice, credentialMarker, sealedMarker, "987654321", "Private Watched Tide",
	} {
		if strings.Contains(out, unwanted) {
			t.Errorf("account view showed %q:\n%s", unwanted, out)
		}
	}

	code, out = runCommand(t, env, "playback", "list", "--config", config)
	if code != 0 {
		t.Fatalf("playback list exited %d:\n%s", code, out)
	}
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	if len(lines) != 4 {
		t.Fatalf("playback list has %d lines, want a header and three live playbacks:\n%s", len(lines), out)
	}
	if header := lines[0]; header != "id\tprofile\tdevice\ttitle\tdelivery\tstate\tstartedAt\treportedAt" {
		t.Fatalf("playback list header is %q", header)
	}
	rows := map[string][]string{}
	for _, line := range lines[1:] {
		columns := strings.Split(line, "\t")
		if len(columns) != 8 {
			t.Fatalf("a playback line has %d columns: %q", len(columns), line)
		}
		rows[columns[0]] = columns
	}
	wantRows := map[string][4]string{
		alphaID: {profileOne, deviceOne, "Alpha Tide", "file"},
		betaID:  {profileOne, deviceOne, "Beta Tide", "converted"},
		gammaID: {profileOne, deviceOne, "Gamma Tide", "reencoded"},
	}
	for id, want := range wantRows {
		row, ok := rows[id]
		if !ok {
			t.Errorf("playback list has no row for %s:\n%s", id, out)
			continue
		}
		if got := row[1:5]; !slices.Equal(got, []string{want[0], want[1], want[2], want[3]}) {
			t.Errorf("playback %s row is %v, want %v", id, got, want)
		}
	}
	if rows[betaID][5] != "paused" || rows[alphaID][5] != "playing" || rows[gammaID][5] != "playing" {
		t.Errorf("playback states are alpha=%q beta=%q gamma=%q, want playing, paused, playing",
			rows[alphaID][5], rows[betaID][5], rows[gammaID][5])
	}
	if _, err := time.Parse(time.RFC3339Nano, rows[alphaID][6]); err != nil {
		t.Errorf("startedAt %q is not RFC 3339: %v", rows[alphaID][6], err)
	}
	if _, err := time.Parse(time.RFC3339Nano, rows[alphaID][7]); err != nil {
		t.Errorf("reportedAt %q is not RFC 3339: %v", rows[alphaID][7], err)
	}
	for _, unwanted := range []string{endedID, silentID, fileSecret, convertedSecret, reencodedSecret,
		credentialMarker, sealedMarker, preferredLanguage, trackChoice, "Private Watched Tide"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("playback list showed %q:\n%s", unwanted, out)
		}
	}
}

// Stopping one selected playback ends it immediately, leaves the device signed
// in, the account active and another playback live, and cancels only the
// conversion job watched by the stopped playback. A playback that is not live,
// or an id that names none, is refused and changes nothing.
func TestOperatorStopsOneLivePlaybackAndItsConversionWorkOnly(t *testing.T) {
	database := servertest.NewDatabase(t)
	pool := operatorPool(t, database)
	ctx := context.Background()

	const (
		accountID  = "11000000-0000-4000-8000-000000000001"
		profileID  = "22000000-0000-4000-8000-000000000001"
		deviceID   = "33000000-0000-4000-8000-000000000001"
		titleID    = "44000000-0000-4000-8000-000000000001"
		versionID  = "66000000-0000-4000-8000-000000000001"
		stoppedID  = "55000000-0000-4000-8000-000000000001"
		otherID    = "55000000-0000-4000-8000-000000000002"
		endedID    = "55000000-0000-4000-8000-000000000003"
		silentID   = "55000000-0000-4000-8000-000000000004"
		unknownID  = "55000000-0000-4000-8000-000000000099"
		otherSpec  = "other-spec"
		stoppedSep = "stopped-spec"
	)
	insertAccount(t, pool, accountID, "Viewer")
	insertProfile(t, pool, profileID, accountID, "Main")
	insertDevice(t, pool, deviceID, accountID, profileID, "android-mobile", "Phone")
	insertTitle(t, pool, titleID, "Long Tide", 1)

	secretA := base64.RawURLEncoding.EncodeToString([]byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	secretB := base64.RawURLEncoding.EncodeToString([]byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"))
	insertPlayback := func(id, secret, plan string, paused bool, reportedAgo string, ended bool) {
		t.Helper()
		reported := "now()"
		if reportedAgo != "" {
			reported = "now() - interval '" + reportedAgo + "'"
		}
		endedAt := "NULL"
		if ended {
			endedAt = "now()"
		}
		if _, err := pool.Exec(ctx, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_position_ms, paused, reported_at, ended_at, ended_because)
			VALUES ($1::uuid, $2, $3::uuid, $4::uuid, $5::uuid, $6::uuid, $7::jsonb, 0, 0, 0, $8, `+reported+`, `+endedAt+`, CASE WHEN $9 THEN 'ended' END)`,
			id, secretHash(secret), deviceID, profileID, titleID, versionID, plan, paused, ended); err != nil {
			t.Fatal(err)
		}
	}
	insertPlayback(stoppedID, secretA, `{"delivery":"hls"}`, false, "", false)
	insertPlayback(otherID, secretB, `{"delivery":"hls"}`, false, "", false)
	insertPlayback(endedID, base64.RawURLEncoding.EncodeToString([]byte("cccccccccccccccccccccccccccccccc")), `{}`, false, "", true)
	insertPlayback(silentID, base64.RawURLEncoding.EncodeToString([]byte("dddddddddddddddddddddddddddddddd")), `{}`, false, "3 minutes", false)

	insertJob := func(specHash, owner string) int64 {
		t.Helper()
		var id int64
		if err := pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at)
			VALUES ($1, '{}', $2, 0, 0, 'running', 'some-worker', now() + interval '1 hour') RETURNING id`, specHash, owner).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}
	stoppedJob := insertJob(stoppedSep, stoppedID)
	otherJob := insertJob(otherSpec, otherID)
	insertViewer := func(session, specHash string, jobID int64) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, job_id)
			VALUES ($1, $2, $3::uuid, $4, $5)`, session, specHash, profileID, session, jobID); err != nil {
			t.Fatal(err)
		}
	}
	insertViewer(stoppedID, stoppedSep, stoppedJob)
	insertViewer(otherID, otherSpec, otherJob)

	service := &playback.Service{Pool: pool, Silence: playback.Silence}
	if _, err := service.OpenLink(ctx, secretA); err != nil {
		t.Fatalf("the playback before stopping: %v", err)
	}
	if _, err := service.OpenLink(ctx, secretB); err != nil {
		t.Fatalf("the other playback before stopping: %v", err)
	}

	env := servertest.Env(database.Password)
	config := servertest.ConfigFile(t, servertest.Settings(t, database, "127.0.0.1:0"))
	code, out := runCommand(t, env, "playback", "stop", "--config", config, "--playback", stoppedID)
	if code != 0 || out != "Playback "+stoppedID+" stopped.\n" {
		t.Fatalf("playback stop exited %d, output %q; want exit 0 and the playback named", code, out)
	}

	if _, err := service.OpenLink(ctx, secretA); !errors.Is(err, playback.Ended) {
		t.Fatalf("the stopped playback's link error is %v, want playback-ended", err)
	}
	if _, err := service.OpenLink(ctx, secretB); err != nil {
		t.Fatalf("the other playback after the stop: %v", err)
	}
	if state := deployRow(t, pool, `SELECT ended_because || ':' || (ended_at IS NOT NULL)::text FROM playbacks WHERE id = $1::uuid`, stoppedID); state != "ended:true" {
		t.Errorf("the stopped playback row reads %q, want ended:true", state)
	}
	if live := deployRow(t, pool, `SELECT (ended_at IS NULL)::text FROM playbacks WHERE id = $1::uuid`, otherID); live != "true" {
		t.Errorf("the other playback is live = %s, want true", live)
	}
	if signedIn, err := people.DeviceSignedIn(ctx, pool, deviceID); err != nil || !signedIn {
		t.Errorf("the device after the stop: signed in %t, error %v; want still signed in", signedIn, err)
	}
	if state := deployRow(t, pool, `SELECT state FROM accounts WHERE id = $1::uuid`, accountID); state != "active" {
		t.Errorf("the account state after the stop is %q, want active", state)
	}
	if stopped := deployRow(t, pool, `SELECT stopped::text FROM transcode_viewers WHERE play_session_id = $1 AND spec_hash = $2`, stoppedID, stoppedSep); stopped != "true" {
		t.Errorf("the stopped playback's viewer stopped = %s, want true", stopped)
	}
	if stopped := deployRow(t, pool, `SELECT stopped::text FROM transcode_viewers WHERE play_session_id = $1 AND spec_hash = $2`, otherID, otherSpec); stopped != "false" {
		t.Errorf("the other playback's viewer stopped = %s, want false", stopped)
	}
	if state := deployRow(t, pool, `SELECT state FROM transcode_jobs WHERE id = $1`, stoppedJob); state != "cancelled" {
		t.Errorf("the stopped playback's conversion job is %q, want cancelled", state)
	}
	if state := deployRow(t, pool, `SELECT state FROM transcode_jobs WHERE id = $1`, otherJob); state != "running" {
		t.Errorf("the other playback's conversion job is %q, want running", state)
	}

	for _, row := range []struct {
		label string
		args  []string
		out   string
	}{
		{"the stopped playback again", []string{"playback", "stop", "--config", config, "--playback", stoppedID},
			"Not done: no live playback has that id.\n"},
		{"an ended playback", []string{"playback", "stop", "--config", config, "--playback", endedID},
			"Not done: no live playback has that id.\n"},
		{"a silent playback", []string{"playback", "stop", "--config", config, "--playback", silentID},
			"Not done: no live playback has that id.\n"},
		{"an unknown playback", []string{"playback", "stop", "--config", config, "--playback", unknownID},
			"Not done: no live playback has that id.\n"},
		{"a misshapen playback id", []string{"playback", "stop", "--config", config, "--playback", "not-a-uuid"},
			"Not done: no live playback has that id.\n"},
		{"a missing playback flag", []string{"playback", "stop", "--config", config},
			"Not done: name the playback with --playback, as: jellyscale playback stop --config FILE --playback ID.\n"},
	} {
		code, out := runCommand(t, env, row.args...)
		if code != 1 || out != row.out {
			t.Errorf("%s: exit %d, output %q; want exit 1 and %q", row.label, code, out, row.out)
		}
	}
	if _, err := service.OpenLink(ctx, secretB); err != nil {
		t.Fatalf("the other playback after refused stops: %v", err)
	}
	if state := deployRow(t, pool, `SELECT state FROM transcode_jobs WHERE id = $1`, otherJob); state != "running" {
		t.Errorf("the other playback's conversion job after refused stops is %q, want running", state)
	}
}

// Stopping a live playback by an uppercase UUID ends both its playback row and
// the conversion work it watched, which is stored under the canonical
// lowercase id.
func TestOperatorStopsUppercasePlaybackIDAndItsConversionWorkOnly(t *testing.T) {
	database := servertest.NewDatabase(t)
	pool := operatorPool(t, database)
	ctx := context.Background()

	const (
		accountID  = "12000000-0000-4000-8000-000000000001"
		profileID  = "23000000-0000-4000-8000-000000000001"
		deviceID   = "34000000-0000-4000-8000-000000000001"
		titleID    = "45000000-0000-4000-8000-000000000001"
		versionID  = "67000000-0000-4000-8000-000000000001"
		playbackID = "55000000-0000-4000-8000-0000000000ab"
		upperID    = "55000000-0000-4000-8000-0000000000AB"
		specHash   = "uppercase-spec"
	)
	insertAccount(t, pool, accountID, "Viewer")
	insertProfile(t, pool, profileID, accountID, "Main")
	insertDevice(t, pool, deviceID, accountID, profileID, "android-mobile", "Phone")
	insertTitle(t, pool, titleID, "Long Tide", 1)
	secret := base64.RawURLEncoding.EncodeToString([]byte("eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"))
	if _, err := pool.Exec(ctx, `INSERT INTO playbacks (id, link_hash, device_id, profile_id, title_id, version_id, plan, file_start_ms, position_ms, reported_position_ms, paused, reported_at)
		VALUES ($1::uuid, $2, $3::uuid, $4::uuid, $5::uuid, $6::uuid, '{"delivery":"hls"}'::jsonb, 0, 0, 0, false, now())`,
		playbackID, secretHash(secret), deviceID, profileID, titleID, versionID); err != nil {
		t.Fatal(err)
	}
	var jobID int64
	if err := pool.QueryRow(ctx, `INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at)
		VALUES ($1, '{}', $2, 0, 0, 'running', 'some-worker', now() + interval '1 hour') RETURNING id`, specHash, playbackID).Scan(&jobID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_viewers (play_session_id, spec_hash, user_id, device_id, job_id)
		VALUES ($1, $2, $3::uuid, $4, $5)`, playbackID, specHash, profileID, playbackID, jobID); err != nil {
		t.Fatal(err)
	}

	env := servertest.Env(database.Password)
	config := servertest.ConfigFile(t, servertest.Settings(t, database, "127.0.0.1:0"))
	code, out := runCommand(t, env, "playback", "stop", "--config", config, "--playback", upperID)
	if code != 0 || out != "Playback "+upperID+" stopped.\n" {
		t.Fatalf("playback stop with an uppercase id exited %d, output %q; want exit 0 and the playback named", code, out)
	}
	if state := deployRow(t, pool, `SELECT ended_because || ':' || (ended_at IS NOT NULL)::text FROM playbacks WHERE id = $1::uuid`, playbackID); state != "ended:true" {
		t.Errorf("the stopped playback row reads %q, want ended:true", state)
	}
	if stopped := deployRow(t, pool, `SELECT stopped::text FROM transcode_viewers WHERE play_session_id = $1 AND spec_hash = $2`, playbackID, specHash); stopped != "true" {
		t.Errorf("the stopped playback's viewer stopped = %s, want true", stopped)
	}
	if state := deployRow(t, pool, `SELECT state FROM transcode_jobs WHERE id = $1`, jobID); state != "cancelled" {
		t.Errorf("the stopped playback's conversion job is %q, want cancelled", state)
	}
	if code, out := runCommand(t, env, "playback", "stop", "--config", config, "--playback", playbackID); code != 1 || out != "Not done: no live playback has that id.\n" {
		t.Errorf("stopping the uppercase-stopped playback again: exit %d, output %q; want exit 1 and the refusal", code, out)
	}
}

func deployRow(t *testing.T, pool *pgxpool.Pool, query string, args ...any) string {
	t.Helper()
	var value string
	if err := pool.QueryRow(context.Background(), query, args...).Scan(&value); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return value
}
