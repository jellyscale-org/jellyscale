//go:build integration

package people_test

import (
	"context"
	"maps"
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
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
	firstProfile := currentProfileScope(t, deploy, first)
	secondProfile := insertProfile(t, deploy, accountID, "Guest")
	const titleID = "5eb97db7-0e14-4f7e-a883-38f7173f875f"
	path := base1 + "/api/v1/titles/" + titleID + "/track-picks"
	path2 := base2 + "/api/v1/titles/" + titleID + "/track-picks"
	upperPath := base1 + "/api/v1/titles/" + strings.ToUpper(titleID) + "/track-picks"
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
	wantPicks(t, "the pair read by an uppercase title id",
		send(t, appClient, http.MethodGet, upperPath, bearer(first), nil), firstPicks)
	wantPicks(t, "the pair written by an uppercase title id",
		send(t, appClient, http.MethodPut, upperPath, bearer(first), firstPicks), firstPicks)
	conn := servertest.Connect(t, deploy.db.Name)
	var storedRows int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM profile_track_picks WHERE profile_id = $1::uuid AND title_id = $2::uuid`,
		firstProfile, titleID).Scan(&storedRows); err != nil {
		conn.Close(context.Background())
		t.Fatal(err)
	}
	conn.Close(context.Background())
	if storedRows != 1 {
		t.Fatalf("the stored rows after writing the same title by two letter cases: %d, want 1", storedRows)
	}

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
	wantRefusal(t, "a malformed title id on read", badPath, http.StatusBadRequest, "invalid-request", "update-app")
	badPut := send(t, appClient, http.MethodPut, base1+"/api/v1/titles/not-a-uuid/track-picks", bearer(first), firstPicks)
	wantRefusal(t, "a malformed title id on write", badPut, http.StatusBadRequest, "invalid-request", "update-app")
	for _, rawBody := range []string{"null", "[]", "{", `{"audioTrackId":}`} {
		answer := writeRawPicks(t, path, first, rawBody).reply
		wantRefusal(t, "a malformed or non-object track pick body "+rawBody, answer, http.StatusBadRequest, "invalid-request", "update-app")
		wantPicks(t, "the pair after a malformed body "+rawBody, read(base1, first), firstPicks)
	}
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

	partial := map[string]any{"audioTrackId": "partial-audio.1"}
	partialWanted := map[string]any{"audioTrackId": "partial-audio.1", "subtitleTrackId": nil}
	wantPicks(t, "a partial write keeps the audio and clears the omitted subtitle",
		write(base1, first, partial), partialWanted)
	wantPicks(t, "the pair after a partial write", read(base1, first), partialWanted)
	wantPicks(t, "an omitted pair clears both", write(base1, first, map[string]any{}), empty)
	conn = servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM profile_track_picks WHERE profile_id = $1::uuid AND title_id = $2::uuid`,
		firstProfile, titleID).Scan(&storedRows); err != nil {
		t.Fatal(err)
	}
	if storedRows != 0 {
		t.Errorf("clearing both fields left %d stored rows, want 0", storedRows)
	}
}

func writeRawPicks(t *testing.T, target, credential, body string) webReply {
	t.Helper()
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	header.Set("Authorization", "Bearer "+credential)
	return webSend(t, appClient, http.MethodPut, target, header, []byte(body))
}

// A web session reads and writes its own profile's kept picks with its cookie,
// page key and origin; another device of the same account sees them, while
// missing keys and foreign origins change nothing.
func TestTrackPicksWebSessionRequiresOriginAndPageKey(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab, _ := web.signIn(visitor, "track-picks-web-person", "Web Picks")
	const titleID = "5EB97DB7-0E14-4F7E-A883-38F7173F875F"
	canonical := strings.ToLower(titleID)
	trackPicksPath := func(id string) string { return web.base + "/api/v1/titles/" + id + "/track-picks" }
	empty := map[string]any{"audioTrackId": nil, "subtitleTrackId": nil}
	picks := map[string]any{"audioTrackId": "web-audio.1", "subtitleTrackId": "web-subtitle.0"}

	read := webSend(t, visitor.client, http.MethodGet, trackPicksPath(titleID), visitor.sameOrigin(http.MethodGet, tab.key), nil)
	if read.status != http.StatusOK {
		t.Fatalf("the web session's first read: %d %s, want 200", read.status, read.body)
	}
	wantPicks(t, "the web session's no picks", read.reply, empty)
	wantUncached(t, "the web session's track picks read", read)

	header := visitor.sameOrigin(http.MethodPut, tab.key)
	header.Set("Content-Type", "application/json")
	written := webSend(t, visitor.client, http.MethodPut, trackPicksPath(titleID), header,
		[]byte(`{"audioTrackId":"web-audio.1","subtitleTrackId":"web-subtitle.0"}`))
	if written.status != http.StatusOK {
		t.Fatalf("the web session's write: %d %s, want 200", written.status, written.body)
	}
	wantPicks(t, "the web session's write", written.reply, picks)
	wantUncached(t, "the web session's track picks write", written)

	phone := web.phone("track-picks-web-person")
	phoneHeader := http.Header{}
	phoneHeader.Set("Authorization", "Bearer "+phone)
	phoneRead := webSend(t, appClient, http.MethodGet, trackPicksPath(canonical), phoneHeader, nil)
	if phoneRead.status != http.StatusOK {
		t.Fatalf("the same account's phone reading the web picks: %d %s, want 200", phoneRead.status, phoneRead.body)
	}
	wantPicks(t, "the same account's phone reading the web picks by lower-case title id", phoneRead.reply, picks)
	wantUncached(t, "the bearer track picks read", phoneRead)

	foreign := http.Header{}
	foreign.Set("Sec-Fetch-Site", "cross-site")
	foreign.Set("Origin", "https://elsewhere.test")
	foreign.Set(pageKeyHeader, tab.key)
	foreign.Set("Content-Type", "application/json")
	refused := webSend(t, visitor.client, http.MethodPut, trackPicksPath(canonical), foreign,
		[]byte(`{"audioTrackId":"changed"}`))
	wantRefusal(t, "a cross-origin track picks write", refused.reply, http.StatusForbidden, "wrong-origin", "ask-operator")
	wantUncached(t, "the cross-origin track picks refusal", refused)

	for _, row := range []struct {
		label  string
		header http.Header
	}{
		{"the web read without its page key", visitor.sameOrigin(http.MethodGet, "")},
		{"the web read with another page key", visitor.sameOrigin(http.MethodGet, randomToken(t, 32))},
	} {
		answer := webSend(t, visitor.client, http.MethodGet, trackPicksPath(canonical), row.header, nil)
		wantRefusal(t, row.label, answer.reply, http.StatusUnauthorized, "not-signed-in", "sign-in")
		wantUncached(t, row.label, answer)
	}

	wantPicks(t, "the same account's phone after refused web requests",
		send(t, appClient, http.MethodGet, trackPicksPath(canonical), bearer(phone), nil), picks)
}

func wantPicks(t *testing.T, label string, answer reply, wanted map[string]any) {
	t.Helper()
	if answer.status != http.StatusOK {
		t.Fatalf("%s: status %d, want 200: %s", label, answer.status, answer.body)
	}
	got := answer.object(t)
	// An expected answer that says nothing of Off keeps it off.
	if _, said := wanted["subtitlesOff"]; !said {
		wanted = maps.Clone(wanted)
		wanted["subtitlesOff"] = false
	}
	if len(got) != len(wanted) {
		t.Fatalf("%s: the answer has %d fields, want %d: %s", label, len(got), len(wanted), answer.body)
	}
	for field, want := range wanted {
		if got[field] != want {
			t.Errorf("%s: %s is %v, want %v: %s", label, field, got[field], want, answer.body)
		}
	}
}
