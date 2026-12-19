//go:build integration

package people_test

import (
	"fmt"
	"net/http"
	"testing"
)

// The races below hold the first request just before its account lock while the
// second finishes, so the two meet in the same order every run.

// Two removals that each find another person listed cannot both be kept: the
// account lock makes the second see the first, so the account is never left with
// no one to be.
func TestRemovalsRacingForTheLastTwoPeopleCannotRemoveBoth(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	heldBase, replica := deploy.serveThroughProxy()
	credential := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	accountID := deploy.accountOf("household")["id"]
	first := currentProfileScope(t, deploy, credential)
	second := insertProfile(t, deploy, accountID, "Second")

	held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")
	waiting := startProfileEdit(http.MethodDelete, heldBase+"/api/v1/profiles/"+first, credential, "")
	awaitStep(t, "the first removal waiting at the account lock", held, waiting)
	wantRemoved(t, "the removal that finished meanwhile", removeProfile(t, base, credential, second))
	release()

	late := <-waiting
	if late.err != nil {
		t.Fatalf("the held removal gave no answer: %v", late.err)
	}
	wantRefusal(t, "the held removal once one person was left", late.answer, http.StatusConflict, "last-person", "reload")
	wantProfileNames(t, "the list after the race", listProfilesAt(t, base, credential), "Ada")
	wantStoredPeople(t, "after the race", deploy, accountID, true, "Second")
}

// A selection held before its account lock is refused when the person it picks is
// removed meanwhile, as a person who is not listed is, and the device stays where it was.
func TestASelectionRacingARemovalOfItsPersonIsRefusedAndMovesNothing(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	heldBase, replica := deploy.serveThroughProxy()
	phone := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	tablet := signInNamed(t, provider, base, "household", "Ada", "apple-mobile")
	accountID := deploy.accountOf("household")["id"]
	first := currentProfileScope(t, deploy, phone)
	second := insertProfile(t, deploy, accountID, "Second")

	held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")
	waiting := startProfileEdit(http.MethodPut, heldBase+"/api/v1/profiles/selected", tablet, fmt.Sprintf(`{"profileId":%q}`, second))
	awaitStep(t, "the selection waiting at the account lock", held, waiting)
	wantRemoved(t, "the removal that finished meanwhile", removeProfile(t, base, phone, second))
	release()

	late := <-waiting
	if late.err != nil {
		t.Fatalf("the held selection gave no answer: %v", late.err)
	}
	wantRefusal(t, "the held selection of a person removed meanwhile", late.answer, http.StatusBadRequest, "invalid-request", "update-app")
	wantDevicesOn(t, "after the race", deploy, base, map[string]string{phone: first, tablet: first})
}

// A removal held before its account lock still moves a device that selects the
// person meanwhile: the fallback is decided where the removal is kept, not where
// the request was read.
func TestARemovalRacingASelectionOfItsPersonMovesTheDeviceThatSelected(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	heldBase, replica := deploy.serveThroughProxy()
	phone := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	tablet := signInNamed(t, provider, base, "household", "Ada", "apple-mobile")
	accountID := deploy.accountOf("household")["id"]
	first := currentProfileScope(t, deploy, phone)
	second := insertProfile(t, deploy, accountID, "Second")

	held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")
	waiting := startProfileEdit(http.MethodDelete, heldBase+"/api/v1/profiles/"+second, phone, "")
	awaitStep(t, "the removal waiting at the account lock", held, waiting)
	if picked := selectProfileAt(t, base, tablet, second); picked.status != http.StatusNoContent {
		t.Fatalf("selecting the second person while the removal waits: status %d, want 204: %s", picked.status, picked.body)
	}
	release()

	late := <-waiting
	if late.err != nil {
		t.Fatalf("the held removal gave no answer: %v", late.err)
	}
	if late.answer.status != http.StatusNoContent {
		t.Fatalf("the held removal: status %d, want 204: %s", late.answer.status, late.answer.body)
	}
	wantDevicesOn(t, "after the race", deploy, base, map[string]string{phone: first, tablet: first})
}

// A removal held before its account lock gets not-signed-in when its device signs
// out meanwhile, and removes no one.
func TestARemovalRefusesNotSignedInWhenItsDeviceSignsOutWhileItWaits(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	heldBase, replica := deploy.serveThroughProxy()
	credential := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	accountID := deploy.accountOf("household")["id"]
	guest := insertProfile(t, deploy, accountID, "Guest")

	held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")
	waiting := startProfileEdit(http.MethodDelete, heldBase+"/api/v1/profiles/"+guest, credential, "")
	awaitStep(t, "the removal waiting at the account lock", held, waiting)
	if out := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(credential), nil); out.status != http.StatusNoContent {
		t.Fatalf("signing the device out while the removal waits: status %d, want 204: %s", out.status, out.body)
	}
	release()

	answer := <-waiting
	if answer.err != nil {
		t.Fatalf("the removal gave no answer: %v", answer.err)
	}
	wantRefusal(t, "the removal after sign-out", answer.answer, http.StatusUnauthorized, "not-signed-in", "sign-in")
	wantStoredPeople(t, "after the refused removal", deploy, accountID, false, "Ada", "Guest")
}

// An approval held before its account lock approves as the person its device is on
// once the account is held, not as the one the request found: a person removed
// meanwhile is not named, and one purged meanwhile cannot be, so the TV starts as
// the earliest person the account still lists.
func TestAnApprovalRacingTheRemovalOfItsPersonApprovesAsTheEarliestRemainingPerson(t *testing.T) {
	for _, meanwhile := range []struct {
		label  string
		purged bool
	}{{"removed", false}, {"removed and purged", true}} {
		t.Run(meanwhile.label, func(t *testing.T) {
			provider := newFakeProvider(t)
			deploy := newFakeDeployment(t, provider)
			base, _ := deploy.serve()
			heldBase, replica := deploy.serveThroughProxy()
			phone := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
			accountID := deploy.accountOf("household")["id"]
			first := currentProfileScope(t, deploy, phone)
			second := insertProfile(t, deploy, accountID, "Second")
			if picked := selectProfileAt(t, base, phone, second); picked.status != http.StatusNoContent {
				t.Fatalf("the phone selecting the second person: status %d, want 204: %s", picked.status, picked.body)
			}
			tv := newTV(t, base)
			tv.start("Living Room")

			held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")
			waiting := startProfileEdit(http.MethodPost, heldBase+tvApprovalRoute+tv.code, phone, "{}")
			awaitStep(t, "the approval waiting at the account lock", held, waiting)
			wantRemoved(t, "the removal that finished meanwhile", removeProfile(t, base, phone, second))
			if meanwhile.purged {
				if out, code := deploy.operate("people", "purge", "--profile", second); code != 0 {
					t.Fatalf("the purge that finished meanwhile exited %d:\n%s", code, out)
				}
			}
			release()

			late := <-waiting
			if late.err != nil {
				t.Fatalf("the held approval gave no answer: %v", late.err)
			}
			if late.answer.status != http.StatusNoContent {
				t.Fatalf("the held approval: status %d, want 204: %s", late.answer.status, late.answer.body)
			}
			if approved := deploy.row(`SELECT approved_profile::text FROM tv_sign_ins WHERE approved_account IS NOT NULL`); approved != first {
				t.Fatalf("the approval names profile %s, want the earliest remaining person, %s", approved, first)
			}
			tvCredential := tv.signedIn("a TV approved while its approver's person was removed")
			wantDevicesOn(t, "after the race", deploy, base, map[string]string{phone: first, tvCredential: first})
		})
	}
}
