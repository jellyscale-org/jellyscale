//go:build integration

package playback_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"jellyscale/internal/db"
	"jellyscale/internal/people"
	"jellyscale/internal/place"
	playbacks "jellyscale/internal/playback"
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
		"places":    `SELECT count(*) FROM places WHERE profile_id = $1::uuid`,
		"playbacks": `SELECT count(*) FROM playbacks WHERE profile_id = $1::uuid`,
		"profiles":  `SELECT count(*) FROM profiles WHERE id = $1::uuid`,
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
