//go:build integration

package people_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// A name the app sends at sign-in is shown as cleaned: without characters that
// would change how it reads, its ends trimmed, cut to 64 characters, and none when
// nothing is left. A name is cleaned, never refused.
func TestTheNameAnAppSendsIsCleanedCutAndNoneWhenNothingIsLeft(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	person := deploy.provider.Person(deploy.viewer("viewer-a"))
	rows := []struct {
		sent string
		want string
	}{
		{sent: "  Pixel​ 8\u0007 ", want: "Pixel 8"},
		{sent: strings.Repeat("é", 70), want: strings.Repeat("é", 64)},
		{sent: "​\u0007", want: ""},
		{sent: "   ", want: ""},
	}
	for _, row := range rows {
		credential := signInAs(t, base, person, "android-mobile", map[string]any{"name": row.sent})
		own := ownDevice(t, base, credential)
		var want any
		if row.want != "" {
			want = row.want
		}
		if own["name"] != want {
			t.Fatalf("the name sent as %q is listed as %v, want %v", row.sent, own["name"], want)
		}
	}
}

// The 201 answer of a sign-in says what was applied, so an app can show the name
// the server kept: the device with its cleaned name, the app and the flag for the
// device in use, and the same id the list gives.
func TestTheCreatedDeviceAnswerSaysWhatWasApplied(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	ph, code := codeFor(t, base, deploy, deploy.viewer("viewer-a"))
	created := ph.exchangeWith(code, map[string]any{"name": "Pixel​ 8"})
	if created.status != http.StatusCreated {
		t.Fatalf("the device request with a name: status %d, want 201: %s", created.status, created.body)
	}
	applied, ok := created.object(t)["device"].(map[string]any)
	if !ok {
		t.Fatalf("the 201 answer holds no device: %s", created.body)
	}
	wantEntry(t, "the device the 201 answer names", applied, "android-mobile", "Pixel 8", true)
	own := ownDevice(t, base, stringField(t, created.object(t), "credential"))
	if applied["id"] != own["id"] {
		t.Fatalf("the 201 answer names device %v, the list marks %v as in use", applied["id"], own["id"])
	}
}

// A name that is not a string is refused as any malformed body is, and a refused
// body spends nothing: the same code still makes the device.
func TestANameThatIsNotAStringIsRefusedAndSpendsNoCode(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	ph, code := codeFor(t, base, deploy, deploy.viewer("viewer-a"))
	refused := ph.exchangeWith(code, map[string]any{"name": 5})
	wantRefusal(t, "a name that is a number", refused, http.StatusBadRequest, "invalid-request", "update-app")
	if got := ph.exchange(code); got.status != http.StatusCreated {
		t.Fatalf("the same code after the refused body: status %d, want 201: %s", got.status, got.body)
	}
}

// Identity says which request fields an app may send to this version, so an app
// sends a name only where the server takes one.
func TestIdentityTellsAnAppThatTheServerTakesAName(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	identity := send(t, appClient, http.MethodGet, base+"/api", nil, nil).object(t)
	versions, ok := identity["versions"].([]any)
	if !ok || len(versions) != 1 {
		t.Fatalf("identity lists %v, want the one version served", identity["versions"])
	}
	version, _ := versions[0].(map[string]any)
	optional, _ := version["optionalFields"].(map[string]any)
	fields, _ := optional["createDevice"].([]any)
	if !slices.Contains(fields, any("name")) {
		t.Fatalf("identity's optional fields are %v, want createDevice to take name", optional)
	}
}
