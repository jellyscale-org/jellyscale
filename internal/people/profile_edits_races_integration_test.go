//go:build integration

package people_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// The races below hold the first request just before its account lock while the
// second finishes, so the two meet in the same order every run.

// Two additions that each find room for one more person cannot both be kept: the
// account lock makes the second see the first.
func TestAdditionsRacingForTheLastPlaceCannotExceedTheLimit(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	heldBase, replica := deploy.serveThroughProxy()
	credential := signInNamed(t, provider, base, "full-house", "Ada", "android-mobile")
	accountID := deploy.accountOf("full-house")["id"]
	for index := 2; index < defaultProfileLimit; index++ {
		insertProfile(t, deploy, accountID, fmt.Sprintf("Person %d", index))
	}

	held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")
	waiting := startProfileEdit(http.MethodPost, heldBase+"/api/v1/profiles", credential, nameBody(t, "Late"))
	awaitStep(t, "the first addition waiting at the account lock", held, waiting)
	wantProfile(t, "the addition that finished meanwhile", addProfile(t, base, credential, "Early").reply, http.StatusCreated, "Early", false)
	release()

	late := <-waiting
	if late.err != nil {
		t.Fatalf("the held addition gave no answer: %v", late.err)
	}
	wantRefusal(t, "the held addition once the account was full", late.answer, http.StatusConflict, "too-many-people", "ask-operator")
	if got := len(listProfilesAt(t, base, credential)); got != defaultProfileLimit {
		t.Fatalf("the account lists %d people, want %d", got, defaultProfileLimit)
	}
}

// Two additions of one name in other capitals cannot both be kept.
func TestAdditionsRacingForTheSameNameCannotBothBeKept(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	heldBase, replica := deploy.serveThroughProxy()
	credential := signInNamed(t, provider, base, "same-name-house", "Ada", "android-mobile")

	held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")
	waiting := startProfileEdit(http.MethodPost, heldBase+"/api/v1/profiles", credential, nameBody(t, "Kids"))
	awaitStep(t, "the first addition waiting at the account lock", held, waiting)
	wantProfile(t, "the addition that finished meanwhile", addProfile(t, base, credential, "kids").reply, http.StatusCreated, "kids", false)
	release()

	late := <-waiting
	if late.err != nil {
		t.Fatalf("the held addition gave no answer: %v", late.err)
	}
	wantRefusal(t, "the held addition of the same name", late.answer, http.StatusConflict, "name-taken", "reload")
	wantProfileNames(t, "the list after the race", listProfilesAt(t, base, credential), "Ada", "kids")
}

// Two renames to one name in other capitals cannot both be kept.
func TestRenamesRacingForTheSameNameCannotBothBeKept(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	heldBase, replica := deploy.serveThroughProxy()
	credential := signInNamed(t, provider, base, "same-rename-house", "Ada", "android-mobile")
	accountID := deploy.accountOf("same-rename-house")["id"]
	one := insertProfile(t, deploy, accountID, "One")
	two := insertProfile(t, deploy, accountID, "Two")

	held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")
	waiting := startProfileEdit(http.MethodPut, heldBase+"/api/v1/profiles/"+one+"/name", credential, nameBody(t, "Shared"))
	awaitStep(t, "the first rename waiting at the account lock", held, waiting)
	wantProfile(t, "the rename that finished meanwhile", renameProfile(t, base, credential, two, "shared").reply, http.StatusOK, "shared", false)
	release()

	late := <-waiting
	if late.err != nil {
		t.Fatalf("the held rename gave no answer: %v", late.err)
	}
	wantRefusal(t, "the held rename to the same name", late.answer, http.StatusConflict, "name-taken", "reload")
	wantProfileNames(t, "the list after the race", listProfilesAt(t, base, credential), "Ada", "One", "shared")
}

// An addition or a rename held before its account lock gets not-signed-in when its
// device signs out meanwhile, and changes nothing.
func TestAnAdditionOrRenameRefusesNotSignedInWhenItsDeviceSignsOutWhileItWaits(t *testing.T) {
	for _, row := range []struct{ label, method, path string }{
		{"an addition", http.MethodPost, "/api/v1/profiles"},
		{"a rename", http.MethodPut, "/api/v1/profiles/{id}/name"},
	} {
		t.Run(row.label, func(t *testing.T) {
			provider := newFakeProvider(t)
			deploy := newFakeDeployment(t, provider)
			base, _ := deploy.serve()
			heldBase, replica := deploy.serveThroughProxy()
			credential := signInNamed(t, provider, base, "sign-out-edit-race", "Ada", "android-mobile")
			accountID := deploy.accountOf("sign-out-edit-race")["id"]
			guest := insertProfile(t, deploy, accountID, "Guest")

			held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")
			waiting := startProfileEdit(row.method, heldBase+strings.ReplaceAll(row.path, "{id}", guest), credential, nameBody(t, "Changed"))
			awaitStep(t, row.label+" waiting at the account lock", held, waiting)
			if out := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(credential), nil); out.status != http.StatusNoContent {
				t.Fatalf("signing the device out while %s waits: status %d, want 204: %s", row.label, out.status, out.body)
			}
			release()

			answer := <-waiting
			if answer.err != nil {
				t.Fatalf("%s gave no answer: %v", row.label, answer.err)
			}
			wantRefusal(t, row.label+" after sign-out", answer.answer, http.StatusUnauthorized, "not-signed-in", "sign-in")
			names := deploy.texts(fmt.Sprintf("select name from profiles where account_id = '%s'::uuid order by created_at, id", accountID))
			if !slices.Equal(names, []string{"Ada", "Guest"}) {
				t.Fatalf("the account's people after %s was refused: %q, want Ada and Guest", row.label, names)
			}
		})
	}
}
