//go:build integration

package people_test

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
)

// The operator lists one account's devices from the deployment, with the facts
// the person's app shows, with the provider down, and no device of another account.
func TestTheOperatorListsAnAccountsDevicesWithTheFactsTheAppShows(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	person := deploy.provider.Person(subject)
	android := signInAs(t, base, person, "android-mobile", map[string]any{"name": "Pixel 8"})
	signInAs(t, base, person, "apple-mobile", nil)
	signInAs(t, base, deploy.provider.Person(deploy.viewer("viewer-b")), "android-mobile", nil)
	accountID := deploy.accountOf(subject)["id"]

	proxy := deploy.provider.Proxy()
	proxy.Down(true)
	defer proxy.Down(false)
	out, code := deploy.operateWithoutSecrets("account", "devices", "--account", accountID)
	if code != 0 {
		t.Fatalf("account devices exited %d with the provider down:\n%s", code, out)
	}
	rows := parseDeviceList(t, out)
	// The person's list is the reference the operator's facts must match.
	fromApp := deviceList(t, base, android)
	if len(rows) != len(fromApp) {
		t.Fatalf("the operator's list holds %d devices, the person's list %d:\n%s", len(rows), len(fromApp), out)
	}
	want := map[string][]string{}
	for _, device := range fromApp {
		name, _ := device["name"].(string)
		id := stringField(t, device, "id")
		want[id] = []string{id, stringField(t, device, "app"), name, stringField(t, device, "signedInAt"), stringField(t, device, "lastUsedAt")}
	}
	for _, row := range rows {
		values := []string{row["id"], row["app"], row["name"], row["signedInAt"], row["lastUsedAt"]}
		if !slices.Equal(values, want[row["id"]]) {
			t.Fatalf("the operator's row %v, want the person's facts %v", values, want[row["id"]])
		}
	}
}

// The operator signs one device of an account out from the deployment, with the
// provider down, and the other device of the account stays signed in.
func TestTheOperatorSignsOneDeviceOutWithTheProviderDown(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	person := deploy.provider.Person(subject)
	kept := signInAs(t, base, person, "android-mobile", nil)
	ended := signInAs(t, base, person, "apple-mobile", nil)
	endedID := deviceIDOf(t, deploy, ended)
	accountID := deploy.accountOf(subject)["id"]

	proxy := deploy.provider.Proxy()
	proxy.Down(true)
	defer proxy.Down(false)
	out, code := deploy.operateWithoutSecrets("account", "sign-out", "--account", accountID, "--device", endedID)
	if code != 0 || out != "Device "+endedID+" is signed out.\n" {
		t.Fatalf("signing out one device with the provider down: exit %d, output %q; want exit 0 and the device named", code, out)
	}
	wantRefusal(t, "the signed-out device", me(t, base, ended), http.StatusUnauthorized, "not-signed-in", "sign-in")
	if got := me(t, base, kept); got.status != http.StatusOK {
		t.Fatalf("the other device after the operator signed one out: status %d, want 200: %s", got.status, got.body)
	}
}

// Every device command refuses what it cannot name, and ends nothing when it
// refuses: no device named, an empty or non-uuid id, another account's device, both
// flags, and an account that does not exist.
func TestTheOperatorsDeviceCommandsEndNothingWithoutANamedDevice(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	mine := deploy.provider.Person(subject)
	first := signInAs(t, base, mine, "android-mobile", nil)
	second := signInAs(t, base, mine, "apple-mobile", nil)
	secondID := deviceIDOf(t, deploy, second)
	other := signInAs(t, base, deploy.provider.Person(deploy.viewer("viewer-b")), "android-mobile", nil)
	otherID := deviceIDOf(t, deploy, other)
	accountID := deploy.accountOf(subject)["id"]

	rows := []struct {
		label string
		args  []string
		out   string
	}{
		{"an empty device and every device", []string{"account", "sign-out", "--account", accountID, "--device", "", "--all"},
			"Not done: give --device or --all, not both.\n"},
		{"no device named", []string{"account", "sign-out", "--account", accountID},
			"Not done: name a device with --device, or every device with --all.\n"},
		{"an empty device", []string{"account", "sign-out", "--account", accountID, "--device", ""},
			"Not done: no device of that account has that id.\n"},
		{"a device id that is not a uuid", []string{"account", "sign-out", "--account", accountID, "--device", "not-a-uuid"},
			"Not done: no device of that account has that id.\n"},
		{"another account's device", []string{"account", "sign-out", "--account", accountID, "--device", otherID},
			"Not done: no device of that account has that id.\n"},
		{"both flags", []string{"account", "sign-out", "--account", accountID, "--device", secondID, "--all"},
			"Not done: give --device or --all, not both.\n"},
	}
	for _, row := range rows {
		out, code := deploy.operate(row.args...)
		if code != 1 || out != row.out {
			t.Fatalf("%s: exit %d, output %q; want exit 1 and %q", row.label, code, out, row.out)
		}
		for _, credential := range []string{first, second, other} {
			if got := me(t, base, credential); got.status != http.StatusOK {
				t.Fatalf("%s ended a device: a signed-in device answers %d, want 200: %s", row.label, got.status, got.body)
			}
		}
	}

	out, code := deploy.operate("account", "devices", "--account", unknownDevice)
	if code != 1 || out != "Not done: no account has that id.\n" {
		t.Fatalf("the devices of an account that does not exist: exit %d, output %q", code, out)
	}
}

// The operator signs every device of an account out at once, and its provider
// grants go with them. The words of the answer are the design's.
func TestTheOperatorSignsEveryDeviceOfAnAccountOut(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	person := deploy.provider.Person(subject)
	first := signInAs(t, base, person, "android-mobile", nil)
	second := signInAs(t, base, person, "apple-mobile", nil)
	accountID := deploy.accountOf(subject)["id"]

	out, code := deploy.operate("account", "sign-out", "--account", accountID, "--all")
	for _, credential := range []string{first, second} {
		wantRefusal(t, "a device after the operator signed every device out", me(t, base, credential), http.StatusUnauthorized, "not-signed-in", "sign-in")
	}
	if got := deploy.grants(); got != 0 {
		t.Fatalf("%d provider grants are left after every device ended, want none", got)
	}
	if want := fmt.Sprintf("Account %s: 2 devices signed out.\n", accountID); code != 0 || out != want {
		t.Fatalf("signing out every device: exit %d, output %q; want exit 0 and %q", code, out, want)
	}
}
