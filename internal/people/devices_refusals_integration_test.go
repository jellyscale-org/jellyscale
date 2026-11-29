//go:build integration

package people_test

import (
	"net/http"
	"reflect"
	"testing"
)

// A device of another person and a uuid no device has are answered alike, so no
// answer shows whether another person's device exists. Neither ends anything.
func TestAnotherPersonsDeviceAndAnUnknownOneAreAnsweredAlike(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	mine, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	theirs := signInAs(t, base, deploy.provider.Person(deploy.viewer("viewer-b")), "apple-mobile", nil)
	theirsID := deviceIDOf(t, deploy, theirs)

	other := deleteDevice(t, base, mine, theirsID)
	unknown := deleteDevice(t, base, mine, unknownDevice)
	wantRefusal(t, "another person's device", other, http.StatusNotFound, "device-not-found", "reload")
	wantRefusal(t, "a device no one has", unknown, http.StatusNotFound, "device-not-found", "reload")
	if !reflect.DeepEqual(other.object(t), unknown.object(t)) {
		t.Fatalf("the two answers differ, so one shows another person's device exists: %s and %s", other.body, unknown.body)
	}
	if got := me(t, base, theirs); got.status != http.StatusOK {
		t.Fatalf("the other person's device after the attempt: status %d, want 200: %s", got.status, got.body)
	}
	for _, device := range deviceList(t, base, mine) {
		if device["id"] == theirsID {
			t.Fatalf("a person's list holds another person's device: %v", device)
		}
	}
}

// An id that is not a uuid is device-not-found, answered before any query uses
// it: a query on the raw text would fail, and the failure would be answered as
// failed. Each form below is a text, a NUL byte, or a uuid with a character short
// or not hexadecimal.
func TestAnIdThatIsNotAUuidIsDeviceNotFound(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	forms := []string{
		"not-a-uuid",
		"%00",
		"00000000-0000-4000-8000-00000000000",
		"00000000-0000-4000-8000-00000000000g",
	}
	for _, id := range forms {
		wantRefusal(t, "the id "+id, deleteDevice(t, base, credential, id), http.StatusNotFound, "device-not-found", "reload")
	}
	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("the device after the refused ids: status %d, want 200: %s", got.status, got.body)
	}
}
