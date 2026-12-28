//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/db"
	"jellyscale/internal/people"
	"jellyscale/internal/place"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// A purge that meets a report in flight for the removed person waits for it and
// then leaves nothing of them: not the place the report wrote last, and no
// deadlock with the report, even with a device still to be moved off the person.
func TestAPurgeWaitsForAReportInFlightAndLeavesNothingOfThePerson(t *testing.T) {
	ctx := context.Background()
	films := filmsNamed(t, "Harbor End (2004).mkv")
	deploy := started(t, films)
	titleID := deploy.filmID("Harbor End")
	length := deploy.onlyVersion(titleID).LengthMs
	first, second := profilePair(t, deploy, deploy.credential)

	if got := selectProfileTo(t, deploy.base, deploy.credential, second); got.status != http.StatusNoContent {
		t.Fatalf("selecting the second person: %d %s, want 204", got.status, got.body)
	}
	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
	if got := deploy.removeProfile(deploy.credential, second); got.status != http.StatusNoContent {
		t.Fatalf("removing the second person: %d %s, want 204", got.status, got.body)
	}
	// A live playback of the person refuses the purge, so theirs ends first.
	if got := deploy.end(deploy.credential, watching.ID); got.status != http.StatusNoContent {
		t.Fatalf("ending the playback: %d %s, want 204", got.status, got.body)
	}

	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(ctx)
	var deviceID string
	if err := conn.QueryRow(ctx, `SELECT device_id::text FROM playbacks WHERE id = $1::uuid`, watching.ID).Scan(&deviceID); err != nil {
		t.Fatal(err)
	}
	// A replica that is older than the removal still lets a device select the person.
	if _, err := conn.Exec(ctx, `UPDATE devices SET profile_id = $2::uuid WHERE id = $1::uuid`, deviceID, second); err != nil {
		t.Fatal(err)
	}
	if n := deploy.count(`SELECT count(*) FROM places WHERE profile_id = $1::uuid`, second); n != 0 {
		t.Fatalf("%d places of the second person before the report, want none", n)
	}

	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(ctx, db.Settings{
		Host: host, Port: port, Name: deploy.db.Name, User: deploy.db.User, Password: deploy.db.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	// The report holds its playback, then reads its device, then writes the
	// place, as Report does; the purge starts once it holds the playback.
	if _, err := conn.Exec(ctx, `INSERT INTO continue_watching_hidden (profile_id, title_id, hidden_at) VALUES ($1::uuid, $2::uuid, clock_timestamp())`, second, titleID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO place_watched_marks (profile_id, title_id, watched, marked_at) VALUES ($1::uuid, $2::uuid, true, clock_timestamp())`, second, titleID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `INSERT INTO place_continue_overrides (profile_id, show_id, episode_id, at, marked_at) VALUES ($1::uuid, $2::uuid, NULL, clock_timestamp(), clock_timestamp())`, second, titleID); err != nil {
		t.Fatal(err)
	}
	report, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer report.Rollback(ctx) //nolint:errcheck // Rolls back only a report that did not commit.
	if _, err := report.Exec(ctx, `SELECT 1 FROM playbacks WHERE id = $1::uuid FOR UPDATE`, watching.ID); err != nil {
		t.Fatal(err)
	}
	purged := make(chan error, 1)
	go func() { purged <- people.Purge(ctx, pool, second, playbacks.ForgetPersonIn) }()
	servertest.WaitUntil(t, "purge waiting for the playback the report holds", func() bool {
		return deploy.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE '%DELETE FROM playbacks%'`) == 1
	})
	if _, err := people.DeviceProfileIn(ctx, report, deviceID); err != nil {
		t.Fatalf("the report reading its device while the purge waits: %v", err)
	}
	moved := place.Move{ProfileID: second, TitleID: titleID, PositionMs: length / 2, LengthMs: length, At: time.Now()}
	if err := place.Record(ctx, report, moved); err != nil {
		t.Fatalf("the report moving the place while the purge waits: %v", err)
	}
	if err := report.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-purged; err != nil {
		t.Fatalf("the purge that waited for the report: %v", err)
	}

	for what, query := range map[string]string{
		"places":                   `SELECT count(*) FROM places WHERE profile_id = $1::uuid`,
		"place_watched_marks":      `SELECT count(*) FROM place_watched_marks WHERE profile_id = $1::uuid`,
		"place_continue_overrides": `SELECT count(*) FROM place_continue_overrides WHERE profile_id = $1::uuid`,
		"continue_watching_hidden": `SELECT count(*) FROM continue_watching_hidden WHERE profile_id = $1::uuid`,
		"playbacks":                `SELECT count(*) FROM playbacks WHERE profile_id = $1::uuid`,
		"profiles":                 `SELECT count(*) FROM profiles WHERE id = $1::uuid`,
	} {
		if n := deploy.count(query, second); n != 0 {
			t.Errorf("%d %s of the purged person are left, want none", n, what)
		}
	}
	var acting string
	if err := conn.QueryRow(ctx, `SELECT profile_id::text FROM devices WHERE id = $1::uuid`, deviceID).Scan(&acting); err != nil || acting != first {
		t.Errorf("the device acts as %q (%v) after the purge, want the person left, %q", acting, err, first)
	}
}

// A Play that makes room on a device and the purge of the person the device was
// left on do not wait for each other: the Play ends the person's oldest playback
// as the purge deletes it, and the device row the purge moves is the one the Play
// reads, so each takes the playbacks before the device, as a report does. Held
// where the Play ends the oldest playback, the purge reaches the device row
// first; a Play that already held the device row would deadlock with it.
func TestAPurgeAndAPlayThatMakesRoomOnTheDeviceNeverDeadlock(t *testing.T) {
	ctx := context.Background()
	deploy := started(t, filmsNamed(t, "Harbor End (2004).mkv"), withOptions(rigOptions{deleteEvery: time.Hour}))
	player := map[string]any{"titleId": deploy.filmID("Harbor End"), "device": phone()}
	first, guest := profilePair(t, deploy, deploy.credential)

	// The device holds as many playbacks as it may: the guest's first, then seven of the first person's.
	if got := selectProfileTo(t, deploy.base, deploy.credential, guest); got.status != http.StatusNoContent {
		t.Fatalf("selecting the guest: %d %s, want 204", got.status, got.body)
	}
	oldest := deploy.played(deploy.credential, player)
	if got := selectProfileTo(t, deploy.base, deploy.credential, first); got.status != http.StatusNoContent {
		t.Fatalf("selecting the first person: %d %s, want 204", got.status, got.body)
	}
	for range 7 {
		deploy.played(deploy.credential, player)
	}
	if got := deploy.removeProfile(deploy.credential, guest); got.status != http.StatusNoContent {
		t.Fatalf("removing the guest: %d %s, want 204", got.status, got.body)
	}
	deviceID := whoOf(t, deploy, deploy.credential).DeviceID
	// A replica that is older than the removal still lets a device select the person.
	deploy.sql(`UPDATE devices SET profile_id = $2::uuid WHERE id = $1::uuid`, deviceID, guest)

	proxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	replica := deploy.apiReplica(proxy)
	held := make(chan struct{})
	var once sync.Once
	release := proxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("ended_because = 'replaced'")) },
		func() { once.Do(func() { close(held) }) })
	t.Cleanup(release)
	played := make(chan answer, 1)
	go func() { played <- playAt(t, replica, deploy.credential, player) }()
	select {
	case <-held:
	case got := <-played:
		t.Fatalf("the Play answered %d %s before it ended the oldest playback", got.status, got.body)
	}

	// The Play read the time before it was held, and the purge reads it after: the
	// guest's playback is live to the one and silent to the other, so the purge may
	// delete it and the Play still ends it.
	var now time.Time
	if err := deploy.apiService.Pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	deploy.sql(`UPDATE playbacks SET reported_at = CASE WHEN id = $1::uuid THEN $2::timestamptz - $3::bigint * interval '1 millisecond' ELSE $2::timestamptz END
		WHERE device_id = $4::uuid`, oldest.ID, now, playbacks.Silence.Milliseconds(), deviceID)

	purged := make(chan error, 1)
	go func() { purged <- people.Purge(ctx, deploy.apiService.Pool, guest, playbacks.ForgetPersonIn) }()
	var purgeErr error
	purgeDone := false
	servertest.WaitUntil(t, "the purge to end or to wait for the device", func() bool {
		select {
		case purgeErr = <-purged:
			purgeDone = true
			return true
		default:
			return deploy.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
				AND wait_event_type = 'Lock' AND query LIKE '%UPDATE devices SET profile_id%'`) == 1
		}
	})
	release()

	if got := <-played; got.status != http.StatusCreated {
		t.Errorf("the Play that ended the oldest playback: %d %s, want 201", got.status, got.body)
	}
	if !purgeDone {
		purgeErr = <-purged
	}
	if purgeErr != nil {
		t.Errorf("the purge that deleted the oldest playback: %v", purgeErr)
	}
}
