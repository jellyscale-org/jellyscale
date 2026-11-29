//go:build integration

package people_test

import (
	"net/http"
	"net/url"
	"slices"
	"testing"
)

// A person's app lists each device signed in as them with the facts that tell
// one from another: its name and app, when it signed in, when it was last used,
// and whether it is the one in use. Every replica gives the same list.
func TestAPersonsListShowsEachDeviceWithItsFactsAndTheOneInUse(t *testing.T) {
	deploy := newDeployment(t)
	base1, _ := deploy.serve()
	base2, _ := deploy.replica()
	person := deploy.provider.Person(deploy.viewer("viewer-a"))
	android := signInAs(t, base1, person, "android-mobile", map[string]any{"name": "Pixel 8"})
	apple := signInAs(t, base1, person, "apple-mobile", nil)

	listed := deviceList(t, base1, android)
	if len(listed) != 2 {
		t.Fatalf("the list holds %d devices, want the 2 the person signed in: %v", len(listed), listed)
	}
	if listed[0]["app"] != "apple-mobile" {
		t.Fatalf("the list is not newest sign-in first: %v", listed)
	}
	wantEntry(t, "the apple device, listed from the android one", listed[0], "apple-mobile", "", false)
	wantEntry(t, "the android device, listed from itself", listed[1], "android-mobile", "Pixel 8", true)

	fromApple := deviceList(t, base2, apple)
	if !slices.Equal(idsOf(fromApple), idsOf(listed)) {
		t.Fatalf("the other replica lists %v, want the same devices in the same order as %v", idsOf(fromApple), idsOf(listed))
	}
	if ownDevice(t, base2, apple)["id"] != listed[0]["id"] {
		t.Fatalf("the apple device is not the one in use in its own list on the other replica")
	}
}

// The device list reads the credential from the Authorization header only: a
// credential in a link or a cookie is refused as not signed in.
func TestTheDeviceListReadsTheCredentialFromTheHeaderOnly(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	inLink := send(t, appClient, http.MethodGet, base+"/api/v1/devices?credential="+url.QueryEscape(credential), nil, nil)
	wantRefusal(t, "the credential in a link", inLink, http.StatusUnauthorized, "not-signed-in", "sign-in")
	inCookie := send(t, appClient, http.MethodGet, base+"/api/v1/devices", map[string]string{"Cookie": "credential=" + credential}, nil)
	wantRefusal(t, "the credential in a cookie", inCookie, http.StatusUnauthorized, "not-signed-in", "sign-in")
}

// Every lasting sign-in of a person is listed, whichever app made it and whether
// or not it was named, and the list is not capped: seven devices, more than the
// five provider grants kept, are all there and all signed in.
func TestEverySignInIsListedHoweverItWasMade(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	person := deploy.provider.Person(deploy.viewer("viewer-a"))
	credentials := []string{
		signInAs(t, base, person, "android-mobile", map[string]any{"name": "Pixel 8"}),
		signInAs(t, base, person, "android-mobile", nil),
		signInAs(t, base, person, "apple-mobile", map[string]any{"name": "iPad"}),
		signInAs(t, base, person, "apple-mobile", nil),
		signInAs(t, base, person, "android-mobile", nil),
		signInAs(t, base, person, "android-mobile", map[string]any{"name": "Tablet"}),
		signInAs(t, base, person, "apple-mobile", nil),
	}
	listed := deviceList(t, base, credentials[0])
	if len(listed) != len(credentials) {
		t.Fatalf("the list holds %d devices, want all %d sign-ins: %v", len(listed), len(credentials), listed)
	}
	for index, credential := range credentials {
		if got := me(t, base, credential); got.status != http.StatusOK {
			t.Fatalf("sign-in %d: status %d, want 200 as a signed-in device: %s", index+1, got.status, got.body)
		}
	}
	apps := map[any]int{}
	for _, device := range listed {
		apps[device["app"]]++
	}
	if apps["android-mobile"] != 4 || apps["apple-mobile"] != 3 {
		t.Fatalf("the list holds %v devices by app, want 4 android-mobile and 3 apple-mobile", apps)
	}
}
