//go:build integration

package people_test

import (
	"net/http"
	"strings"
	"testing"
)

// A profile keeps one audio and subtitle track pair for a title; every device
// acting as that profile reads it from any replica, while another profile and
// another account read and change only their own. Refused writes change
// nothing and unknown request fields are ignored.
func TestTrackPicksFollowTheProfileAndNoOneElse(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base1, _ := deploy.serve()
	base2, _ := deploy.replica()
	first := signInNamed(t, provider, base1, "track-picks-person", "Ada", "android-mobile")
	secondDevice := signInNamed(t, provider, base1, "track-picks-person", "Ada", "apple-mobile")
	other := signInNamed(t, provider, base1, "other-track-picks-person", "Other", "android-mobile")
	accountID := deploy.accountOf("track-picks-person")["id"]
	secondProfile := insertProfile(t, deploy, accountID, "Guest")
	const titleID = "5eb97db7-0e14-4f7e-a883-38f7173f875f"
	path := base1 + "/api/v1/titles/" + titleID + "/track-picks"
	path2 := base2 + "/api/v1/titles/" + titleID + "/track-picks"
	firstPicks := map[string]any{
		"audioTrackId":    "b6c1d9a2-4e8f-4a37-9b25-7c0d1e2f3a45.1",
		"subtitleTrackId": "e2f4a6c8-1b3d-4f59-8a7c-9d0e1f2a3b4c.0",
	}
	empty := map[string]any{"audioTrackId": nil, "subtitleTrackId": nil}
	read := func(base, credential string) reply {
		t.Helper()
		return send(t, appClient, http.MethodGet, base+"/api/v1/titles/"+titleID+"/track-picks", bearer(credential), nil)
	}
	write := func(base, credential string, body map[string]any) reply {
		t.Helper()
		return send(t, appClient, http.MethodPut, base+"/api/v1/titles/"+titleID+"/track-picks", bearer(credential), body)
	}
	wantPicks(t, "no picks yet", read(base1, first), empty)
	wantPicks(t, "another account's no picks", read(base1, other), empty)

	kept := write(base1, first, firstPicks)
	wantPicks(t, "the write's answer", kept, firstPicks)
	wantPicks(t, "the pair from another replica", read(base2, first), firstPicks)
	wantPicks(t, "the same profile on another device", read(base2, secondDevice), firstPicks)
	wantPicks(t, "another account still sees none", read(base2, other), empty)

	// Selecting another profile on the second device scopes every read and
	// write to that profile, leaving the first profile's pair intact.
	if got := selectProfileAt(t, base1, secondDevice, secondProfile); got.status != http.StatusNoContent {
		t.Fatalf("selecting the second profile: %d %s, want 204", got.status, got.body)
	}
	wantPicks(t, "the newly selected profile", read(base2, secondDevice), empty)
	secondPicks := map[string]any{
		"audioTrackId":    "other-audio-9",
		"subtitleTrackId": nil,
	}
	wantPicks(t, "the second profile's stored pair", write(base2, secondDevice, secondPicks), secondPicks)
	wantPicks(t, "the first profile after the second changed", read(base1, first), firstPicks)
	wantPicks(t, "the second profile after the first kept its pair", read(base1, secondDevice), secondPicks)

	// Unknown request fields, including another profile's id and an ownership
	// claim, are ignored.
	ignored := send(t, appClient, http.MethodPut, path, bearer(first), map[string]any{
		"profileId": secondProfile, "accountId": accountID, "audioTrackId": firstPicks["audioTrackId"],
		"subtitleTrackId": firstPicks["subtitleTrackId"], "note": map[string]any{"any": "thing"},
	})
	wantPicks(t, "the write ignoring unknown fields", ignored, firstPicks)

	for _, body := range []map[string]any{
		{"audioTrackId": "", "subtitleTrackId": nil},
		{"audioTrackId": nil, "subtitleTrackId": ""},
		{"audioTrackId": strings.Repeat("x", 257), "subtitleTrackId": nil},
		{"audioTrackId": "bad\nid", "subtitleTrackId": nil},
		{"audioTrackId": 12, "subtitleTrackId": nil},
		{"audioTrackId": []string{"not"}, "subtitleTrackId": nil},
	} {
		answer := write(base1, first, body)
		wantRefusal(t, "an invalid track pick write", answer, http.StatusBadRequest, "invalid-request", "update-app")
		wantPicks(t, "the pair after a refused write", read(base1, first), firstPicks)
	}
	badPath := send(t, appClient, http.MethodGet, base1+"/api/v1/titles/not-a-uuid/track-picks", bearer(first), nil)
	wantRefusal(t, "a malformed title id", badPath, http.StatusBadRequest, "invalid-request", "update-app")
	wantRefusal(t, "no credential on a read", send(t, appClient, http.MethodGet, path, nil, nil),
		http.StatusUnauthorized, "not-signed-in", "sign-in")
	wantRefusal(t, "no credential on a write", send(t, appClient, http.MethodPut, path, nil, firstPicks),
		http.StatusUnauthorized, "not-signed-in", "sign-in")

	// A different account's pair is its own and leaves the first account's alone.
	otherPicks := map[string]any{"audioTrackId": "other-account-audio", "subtitleTrackId": "other-account-subtitle"}
	wantPicks(t, "another account's own pair", write(base2, other, otherPicks), otherPicks)
	wantPicks(t, "the first profile after another account wrote", read(base1, first), firstPicks)
	wantPicks(t, "another account reading its own pair", read(base2, other), otherPicks)

	cleared := send(t, appClient, http.MethodPut, path2, bearer(first), empty)
	wantPicks(t, "cleared pair", cleared, empty)
	wantPicks(t, "the pair after clearing on another replica", read(base1, first), empty)
}

func wantPicks(t *testing.T, label string, answer reply, wanted map[string]any) {
	t.Helper()
	if answer.status != http.StatusOK {
		t.Fatalf("%s: status %d, want 200: %s", label, answer.status, answer.body)
	}
	got := answer.object(t)
	if len(got) != len(wanted) {
		t.Fatalf("%s: the answer has %d fields, want %d: %s", label, len(got), len(wanted), answer.body)
	}
	for field, want := range wanted {
		if got[field] != want {
			t.Errorf("%s: %s is %v, want %v: %s", label, field, got[field], want, answer.body)
		}
	}
}
