//go:build integration

package people_test

import (
	"net/http"
	"testing"
	"time"
)

// A sign-out that has read its credential and waits for the account's lock is
// answered not-signed-in once the device has ended: under the lock the device is
// checked again, so a device that is already ended cannot end again. The other
// request is the device's own sign-out, through another replica.
func TestASignOutHeldBeforeItsLockAnswersNotSignedInWhenTheDeviceEndedFirst(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	heldBase, replica := deploy.serveThroughProxy(freeAddress(t))
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")

	first := startAnswer(http.MethodPost, heldBase+"/api/v1/sign-out", bearer(credential))
	awaitStep(t, "the device's first sign-out", held, first)
	// The test's own move comes after the held request is parked at its lock.
	time.Sleep(time.Second)
	second := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(credential), nil)
	if second.status != http.StatusNoContent {
		t.Fatalf("the device's second sign-out while the first waits: status %d, want 204: %s", second.status, second.body)
	}
	release()

	answer := <-first
	if answer.err != nil {
		t.Fatalf("the held sign-out gave no answer: %v", answer.err)
	}
	wantRefusal(t, "the held sign-out after the device ended", answer.answer, http.StatusUnauthorized, "not-signed-in", "sign-in")
	if got := me(t, base, credential); got.status != http.StatusUnauthorized {
		t.Fatalf("the device after both sign-outs: status %d, want 401: %s", got.status, got.body)
	}
}

// Two devices of one person sign each other out at once. The first one's
// sign-out is held before its lock while the second ends the first. The held
// request then answers not-signed-in, and the second device stays signed in: the
// held request ends nothing it had not checked under the lock.
func TestTwoDevicesSigningEachOtherOutEndOnlyTheFirstAndTheHeldOneIsRefused(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	heldBase, replica := deploy.serveThroughProxy(freeAddress(t))
	person := deploy.provider.Person(deploy.viewer("viewer-a"))
	first, _ := signIn(t, base, person)
	second := signInAs(t, base, person, "apple-mobile", nil)
	secondID := deviceIDOf(t, deploy, second)
	firstID := deviceIDOf(t, deploy, first)

	held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")
	heldAnswer := startAnswer(http.MethodDelete, heldBase+"/api/v1/devices/"+secondID, bearer(first))
	awaitStep(t, "the first device's sign-out of the second", held, heldAnswer)
	// The test's own move comes after the held request is parked at its lock.
	time.Sleep(time.Second)
	ended := deleteDevice(t, base, second, firstID)
	if ended.status != http.StatusNoContent {
		t.Fatalf("the second device signing out the first: status %d, want 204: %s", ended.status, ended.body)
	}
	release()

	answer := <-heldAnswer
	if answer.err != nil {
		t.Fatalf("the held sign-out gave no answer: %v", answer.err)
	}
	wantRefusal(t, "the held sign-out after its device ended", answer.answer, http.StatusUnauthorized, "not-signed-in", "sign-in")
	if got := me(t, base, second); got.status != http.StatusOK {
		t.Fatalf("the second device after the held sign-out: status %d, want 200: %s", got.status, got.body)
	}
	if got := me(t, heldBase, second); got.status != http.StatusOK {
		t.Fatalf("the second device on the replica that held the sign-out: status %d, want 200: %s", got.status, got.body)
	}
	wantRefusal(t, "the first device", me(t, base, first), http.StatusUnauthorized, "not-signed-in", "sign-in")
}
