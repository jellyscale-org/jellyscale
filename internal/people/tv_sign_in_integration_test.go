//go:build integration

package people_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// A TV gets a short code, and a person signed in on a phone finds it with the
// app and name the TV gave, approves it with nothing more, and the TV is then
// signed in as that person, in their list of devices. The code is typed in any
// case and without its hyphen. Only the TV's own verifier collects the sign-in,
// once. Nothing in any answer is kept by a browser or anything in between, and
// where to approve is the server's own address whatever the request named.
func TestATVApprovedFromAPhoneIsSignedInAsThatPerson(t *testing.T) {
	web := newWebServer(t)
	phone := web.phone("tv-owner")
	tv := newTV(t, web.base)

	before := time.Now()
	header := appHeader("")
	header.Set("Host", "films.attacker.test")
	started := tv.startWith(header, "Living Room TV")
	if started.status != http.StatusCreated || !tvCodeShape.MatchString(tv.code) {
		t.Fatalf("a TV asking for a code: status %d, want 201 with an eight-letter code: %s", started.status, started.body)
	}
	wantUncached(t, "startTvSignIn", started)
	given := started.object(t)
	if given["approveAt"] != web.deploy.publicAddress+"/tv" {
		t.Fatalf("approveAt is %v, want the server's public address and /tv, never the request's host", given["approveAt"])
	}
	if pollAfter, ok := given["pollAfter"].(float64); !ok || pollAfter <= 0 {
		t.Fatalf("pollAfter is %v, want a number of seconds", given["pollAfter"])
	}
	expires, err := time.Parse(time.RFC3339, stringField(t, given, "expiresAt"))
	if err != nil || expires.Before(before.Add(10*time.Minute-time.Minute)) || expires.After(time.Now().Add(10*time.Minute+time.Minute)) {
		t.Fatalf("the code ends at %v, want ten minutes after it was given", given["expiresAt"])
	}

	waiting := tv.finish()
	if waiting.status != http.StatusAccepted || waiting.object(t)["expiresAt"] != given["expiresAt"] {
		t.Fatalf("the TV's finish before approval: status %d, want 202 with the code's end: %s", waiting.status, waiting.body)
	}
	wantUncached(t, "finishTvSignIn while waiting", waiting)

	typed := strings.ToLower(strings.ReplaceAll(tv.code, "-", ""))
	found := findTV(t, web.base, phone, typed)
	if found.status != http.StatusOK {
		t.Fatalf("a phone finding the code typed as %q: status %d, want 200: %s", typed, found.status, found.body)
	}
	wantUncached(t, "findTvApproval", found)
	shown := found.object(t)
	if shown["code"] != tv.code || shown["app"] != tvApp || shown["name"] != "Living Room TV" || shown["expiresAt"] != given["expiresAt"] {
		t.Fatalf("the phone is shown %s, want the code %s, the app %s, the TV's name and the code's end", found.body, tv.code, tvApp)
	}

	approved := approveTV(t, web.base, phone, typed)
	if approved.status != http.StatusNoContent {
		t.Fatalf("a phone approving with no proof: status %d, want 204: %s", approved.status, approved.body)
	}
	wantUncached(t, "approveTvSignIn", approved)

	wantRefusal(t, "a finish with another verifier", tv.finishWith(randomToken(t, 32)).reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	done := tv.finish()
	if done.status != http.StatusCreated {
		t.Fatalf("the TV's own finish after a wrong verifier: status %d, want 201: %s", done.status, done.body)
	}
	wantUncached(t, "finishTvSignIn once approved", done)
	credential := stringField(t, done.object(t), "credential")
	device, _ := done.object(t)["device"].(map[string]any)
	if device == nil || device["app"] != tvApp || device["name"] != "Living Room TV" {
		t.Fatalf("the TV's finish gives the device %v, want the TV app and its name", done.object(t)["device"])
	}
	wantRefusal(t, "the same code finished again", tv.finish().reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")

	if got := me(t, web.base, credential); got.status != http.StatusOK {
		t.Fatalf("the TV's credential: status %d, want 200: %s", got.status, got.body)
	}
	var listed map[string]any
	for _, entry := range deviceList(t, web.base, phone) {
		if entry["id"] == device["id"] {
			listed = entry
		}
	}
	if listed == nil {
		t.Fatalf("the phone's person's list does not hold the TV %v", device["id"])
	}
	wantEntry(t, "the TV in its approver's list", listed, tvApp, "Living Room TV", false)
	wantRefusal(t, "a phone finding the code once used", findTV(t, web.base, phone, tv.code).reply, http.StatusNotFound, "code-ended", "reload")
	wantPublished(t, web.base, "/api/{version}/tv-approvals/{code}", "get", "code-ended", http.StatusNotFound, "reload")
}

// A code lives ten minutes: once that has passed, the TV is told its sign-in
// has ended and a person is told no TV waits with it. A proof begun for it and
// never brought back approves nothing meanwhile.
func TestATVCodeEndsByItselfAndAnUnfinishedProofApprovesNothing(t *testing.T) {
	web := newWebServer(t)
	tab, _ := web.signIn(web.browser(), "patient-viewer", "")
	phone := web.phone("patient-viewer")
	tv := newTV(t, web.base)
	tv.start("")
	// The person goes to the provider and never comes back.
	if _, start := tab.startProof(tv.code, tab.key); start.status != http.StatusFound {
		t.Fatalf("starting a proof: status %d, want a redirect to the provider: %s", start.status, start.body)
	}
	tv.wantWaiting("a proof left at the provider")

	// Moved, never waited for.
	servertest.RunSQL(t, web.deploy.db.Name, "UPDATE tv_sign_ins SET expires_at = now() - interval '1 second'")
	wantRefusal(t, "the TV's finish after ten minutes", tv.finish().reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")
	wantRefusal(t, "a phone finding the ended code", findTV(t, web.base, phone, tv.code).reply, http.StatusNotFound, "code-ended", "reload")
	wantRefusal(t, "a phone approving the ended code", approveTV(t, web.base, phone, tv.code).reply, http.StatusNotFound, "code-ended", "reload")
	if got := tvDevices(t, web.base, phone); got != 0 {
		t.Fatalf("%d TVs are signed in from an ended code", got)
	}
}
