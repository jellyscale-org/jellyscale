//go:build integration

package people_test

import (
	"context"
	"fmt"
	"net/http"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// startProfileSelection sends a selection in the background and returns its answer.
func startProfileSelection(base, credential, profileID string) <-chan inFlight {
	answers := make(chan inFlight, 1)
	go func() {
		header := http.Header{}
		header.Set("Content-Type", "application/json")
		header.Set("Authorization", "Bearer "+credential)
		answer, err := rawSend(appClient, http.MethodPut, base+"/api/v1/profiles/selected", header,
			[]byte(fmt.Sprintf(`{"profileId":%q}`, profileID)))
		answers <- inFlight{answer: answer.reply, err: err}
	}()
	return answers
}

// An expired web session gets not-signed-in from both profile operations and
// changes nothing.
func TestExpiredWebSessionCannotListOrSelectProfiles(t *testing.T) {
	web := newWebServer(t)
	// The periodic check sweeps an ended web sign-in away; held, its row stays to be
	// refused by the requests and read back.
	web.deploy.holdPeriodicChecks()
	visitor := web.browser()
	tab, _ := web.signIn(visitor, "expired-web-profile", "Expired Web")
	accountID := web.deploy.accountOf("expired-web-profile")["id"]
	conn := servertest.Connect(t, web.deploy.db.Name)
	var firstProfile string
	if err := conn.QueryRow(context.Background(),
		`SELECT id::text FROM profiles WHERE account_id = $1::uuid ORDER BY created_at, id LIMIT 1`, accountID).Scan(&firstProfile); err != nil {
		conn.Close(context.Background())
		t.Fatalf("the web account's first profile: %v", err)
	}
	var deviceID string
	if err := conn.QueryRow(context.Background(),
		`SELECT id::text FROM devices WHERE account_id = $1::uuid AND app = 'web'`, accountID).Scan(&deviceID); err != nil {
		conn.Close(context.Background())
		t.Fatalf("the web session's device: %v", err)
	}
	conn.Close(context.Background())
	secondProfile := insertProfile(t, web.deploy, accountID, "Web Guest")
	web.ago("last_used_at", "337 hours")

	listAnswer := tab.request(http.MethodGet, "/api/v1/profiles")
	wantRefusal(t, "the expired web profile list", listAnswer.reply, http.StatusUnauthorized, "not-signed-in", "sign-in")
	wantNoProfileSecrets(t, "the expired web profile list", listAnswer.reply, firstProfile, secondProfile, "Expired Web", "Web Guest")
	header := visitor.sameOrigin(http.MethodPut, tab.key)
	header.Set("Content-Type", "application/json")
	selectAnswer := webSend(t, visitor.client, http.MethodPut, web.base+"/api/v1/profiles/selected", header,
		[]byte(fmt.Sprintf(`{"profileId":%q}`, secondProfile)))
	wantRefusal(t, "the expired web profile selection", selectAnswer.reply, http.StatusUnauthorized, "not-signed-in", "sign-in")
	wantNoProfileSecrets(t, "the expired web profile selection", selectAnswer.reply, firstProfile, secondProfile, "Expired Web", "Web Guest")
	stored := servertest.Connect(t, web.deploy.db.Name)
	defer stored.Close(context.Background())
	var selected string
	if err := stored.QueryRow(context.Background(),
		`SELECT profile_id::text FROM devices WHERE id = $1::uuid`, deviceID).Scan(&selected); err != nil {
		t.Fatalf("the expired web session's stored selection: %v", err)
	}
	if selected != firstProfile {
		t.Fatalf("the expired web session's stored selection changed from %s to %s", firstProfile, selected)
	}
}

// A selection held before its account lock gets not-signed-in when its device
// signs out first, and the signed-out credential cannot use the selected profile.
func TestSelectProfileRefusesNotSignedInWhenItsDeviceSignsOutWhileItWaits(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	heldBase, replica := deploy.serveThroughProxy()
	credential := signInNamed(t, provider, base, "sign-out-profile-race", "Race", "android-mobile")
	accountID := deploy.accountOf("sign-out-profile-race")["id"]
	first := currentProfileScope(t, deploy, credential)
	second := insertProfile(t, deploy, accountID, "Second")

	held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")
	answers := startProfileSelection(heldBase, credential, second)
	awaitStep(t, "the profile selection waiting at the account lock", held, answers)
	signedOut := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(credential), nil)
	if signedOut.status != http.StatusNoContent {
		t.Fatalf("signing the device out while a selection waits: status %d, want 204: %s", signedOut.status, signedOut.body)
	}
	release()

	answer := <-answers
	if answer.err != nil {
		t.Fatalf("the held selection gave no answer: %v", answer.err)
	}
	wantRefusal(t, "the held selection after sign-out", answer.answer, http.StatusUnauthorized, "not-signed-in", "sign-in")
	wantNoProfileSecrets(t, "the held selection after sign-out", answer.answer, first, second)
	wantRefusal(t, "the signed-out device after the held selection", me(t, base, credential),
		http.StatusUnauthorized, "not-signed-in", "sign-in")
	wantRefusal(t, "the signed-out device listing profiles",
		send(t, appClient, http.MethodGet, base+"/api/v1/profiles", bearer(credential), nil),
		http.StatusUnauthorized, "not-signed-in", "sign-in")
}

// A selection racing a delete of its device row between the signed-in check
// and the update gets not-signed-in, not an unknown-profile refusal: it locks
// the target device after its account so a concurrent delete is observed.
func TestSelectProfileRefusesNotSignedInWhenItsDeviceIsDeletedWhileItWaits(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "delete-profile-race", "Deleted", "android-mobile")
	accountID := deploy.accountOf("delete-profile-race")["id"]
	first := currentProfileScope(t, deploy, credential)
	second := insertProfile(t, deploy, accountID, "Second")
	deviceID := deviceIDOf(t, deploy, credential)

	holder := servertest.Connect(t, deploy.db.Name)
	defer holder.Close(context.Background())
	tx, err := holder.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	var holderPID int
	if err := tx.QueryRow(context.Background(), "SELECT pg_backend_pid()").Scan(&holderPID); err != nil {
		t.Fatal(err)
	}
	var locked string
	if err := tx.QueryRow(context.Background(), "SELECT id::text FROM devices WHERE id = $1::uuid FOR UPDATE", deviceID).Scan(&locked); err != nil {
		t.Fatal(err)
	}

	answers := startProfileSelection(base, credential, second)
	servertest.WaitUntil(t, "the profile selection waiting on the device row", func() bool {
		return servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock'
			AND $1::int = ANY(pg_blocking_pids(pid))`, holderPID) >= 1
	})
	if _, err := tx.Exec(context.Background(), "DELETE FROM devices WHERE id = $1::uuid", deviceID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(context.Background()); err != nil {
		t.Fatal(err)
	}

	answer := <-answers
	if answer.err != nil {
		t.Fatalf("the selection after its device was deleted gave no answer: %v", answer.err)
	}
	wantRefusal(t, "the selection after its device was deleted", answer.answer,
		http.StatusUnauthorized, "not-signed-in", "sign-in")
	wantNoProfileSecrets(t, "the selection after its device was deleted", answer.answer, first, second)
	if got := deploy.count(fmt.Sprintf("select count(*)::text from devices where id = '%s'::uuid", deviceID)); got != 0 {
		t.Fatalf("the deleted device still has %d rows", got)
	}
}
