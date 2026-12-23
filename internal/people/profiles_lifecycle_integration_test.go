//go:build integration

package people_test

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// An account with one profile keeps its existing sign-in and operations: one
// listing, the same profile on every fresh sign-in, profile preferences and
// idempotent selection.
func TestSingleProfileAccountKeepsExistingSignInAndOperations(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "solo-person", "Solo", "android-mobile")
	accountID := deploy.accountOf("solo-person")["id"]
	first := currentProfileScope(t, deploy, credential)
	if got := deploy.count(fmt.Sprintf("select count(*)::text from profiles where account_id = '%s'::uuid", accountID)); got != 1 {
		t.Fatalf("the account has %d profiles before anything else, want 1", got)
	}
	listed := listProfilesAt(t, base, credential)
	if len(listed) != 1 {
		t.Fatalf("the single-profile account lists %d profiles, want 1: %v", len(listed), listed)
	}
	wantProfileNamed(t, "the single profile", listed, first, "Solo")
	wantOnlyCurrentProfile(t, "the single profile", listed, first)

	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("me on the single-profile account: status %d, want 200: %s", got.status, got.body)
	}
	if got := send(t, appClient, http.MethodGet, base+"/api/v1/devices", bearer(credential), nil); got.status != http.StatusOK {
		t.Fatalf("the device list on the single-profile account: status %d, want 200: %s", got.status, got.body)
	}
	defaults := map[string]any{"audioMode": "original", "preferredAudioLanguage": nil, "subtitleMode": "off", "preferredSubtitleLanguage": nil}
	wantPreferences(t, "the single profile's default preferences",
		send(t, appClient, http.MethodGet, base+"/api/v1/preferences/languages", bearer(credential), nil), defaults)
	setProfilePreferences(t, base, credential, "es")
	wantProfilePreferences(t, "the single profile's stored preferences", base, credential, "spa")
	if got := selectProfileAt(t, base, credential, first); got.status != http.StatusNoContent {
		t.Fatalf("selecting the single profile: status %d, want 204: %s", got.status, got.body)
	}
	if got := selectProfileAt(t, base, credential, unknownProfileID); got.status != http.StatusBadRequest {
		t.Fatalf("selecting an unknown profile on the single-profile account: status %d, want 400: %s", got.status, got.body)
	}

	fresh := signInNamed(t, provider, base, "solo-person", "Solo", "apple-mobile")
	freshListed := listProfilesAt(t, base, fresh)
	if len(freshListed) != 1 {
		t.Fatalf("a fresh sign-in on the single-profile account lists %d profiles, want 1: %v", len(freshListed), freshListed)
	}
	wantProfileNamed(t, "the single profile on a fresh sign-in", freshListed, first, "Solo")
	wantOnlyCurrentProfile(t, "the single profile on a fresh sign-in", freshListed, first)
	wantProfilePreferences(t, "the single profile's preferences from a fresh sign-in", base, fresh, "spa")
}

// Legacy or directly inserted unsafe profile names are sanitized and bounded
// when listed, while the stored values and ordinary names in every script stay
// untouched.
func TestProfileNamesAreSanitizedAndBoundedOnReadWithoutChangingStoredNames(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "profile-name-person", "Safe", "android-mobile")
	accountID := deploy.accountOf("profile-name-person")["id"]
	first := currentProfileScope(t, deploy, credential)

	firstUnsafe := "Ada\u202eEvil\u2028Line2\t\x1b[31mRed"
	firstWanted := "AdaEvil Line2  [31mRed"
	servertest.RunSQL(t, deploy.db.Name, "UPDATE profiles SET name = $2 WHERE id = $1::uuid", first, firstUnsafe)
	type profileNameCase struct {
		id   string
		raw  string
		want string
	}
	stored := []profileNameCase{{id: first, raw: firstUnsafe, want: firstWanted}}
	for _, row := range []struct{ raw, want string }{
		{"\u202e\u200b\u0301", ""},
		{"\u0301\u0301Phone", "Phone"},
		{stacked(30) + "x", stacked(8) + "x"},
		{strings.Repeat("é", 200), strings.Repeat("é", 128)},
		{"A\u200b\u202e\u2066B", "AB"},
		{"A\u180eB\U000E0001C\U000E0068\U000E007FD", "ABCD"},
		{"A\U0001F3F4\U000E0067\U000E0062\U000E0078\U000E0078\U000E0078\U000E007FB", "A\U0001F3F4B"},
		{strings.Repeat("a", 127) + " bbb", strings.Repeat("a", 127)},
		{strings.Repeat("a", 125) + "\U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F", strings.Repeat("a", 125) + "\U0001F3F4"},
		{"\u200c\u200d", ""},
	} {
		stored = append(stored, profileNameCase{id: insertProfile(t, deploy, accountID, row.raw), raw: row.raw, want: row.want})
	}
	for _, ordinary := range ordinaryNames {
		stored = append(stored, profileNameCase{id: insertProfile(t, deploy, accountID, ordinary), raw: ordinary, want: ordinary})
	}

	listed := listProfilesAt(t, base, credential)
	if len(listed) != len(stored) {
		t.Fatalf("the account lists %d profiles, want %d", len(listed), len(stored))
	}
	for _, row := range stored {
		wantProfileNamed(t, "the sanitized profile name", listed, row.id, row.want)
	}
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	for _, row := range stored {
		var got string
		if err := conn.QueryRow(context.Background(), "SELECT name FROM profiles WHERE id = $1::uuid", row.id).Scan(&got); err != nil {
			t.Fatalf("reading the stored profile name: %v", err)
		}
		if got != row.raw {
			t.Fatalf("the stored profile name changed from %q to %q", row.raw, got)
		}
	}
}

// A TV approved by a phone starts on the approving device's currently selected
// profile of the same account, lists and selects profiles on its own, and
// leaves the approving device's selection alone.
func TestApprovedTVStartsWithTheApproversSelectedProfileAndSelectsIndependently(t *testing.T) {
	web := newWebServer(t)
	phone := signInNamed(t, web.issuer.fakeProvider, web.base, "tv-profile-person", "Phone Owner", "android-mobile")
	accountID := web.deploy.accountOf("tv-profile-person")["id"]
	first := currentProfileScope(t, web.deploy, phone)
	second := insertProfile(t, web.deploy, accountID, "TV Guest")
	if got := selectProfileAt(t, web.base, phone, second); got.status != http.StatusNoContent {
		t.Fatalf("the approving phone selecting the second profile: status %d, want 204: %s", got.status, got.body)
	}
	tv := newTV(t, web.base)
	tv.start("Living Room")
	tvCredential := web.approvedByPhone(tv, phone)

	tvListed := listProfilesAt(t, web.base, tvCredential)
	if len(tvListed) != 2 {
		t.Fatalf("the approved TV lists %d profiles, want 2: %v", len(tvListed), tvListed)
	}
	wantProfileNamed(t, "the TV's first listed profile", tvListed, first, "Phone Owner")
	wantProfileNamed(t, "the TV's second listed profile", tvListed, second, "TV Guest")
	wantOnlyCurrentProfile(t, "the TV's starting profile", tvListed, second)

	if got := selectProfileAt(t, web.base, tvCredential, first); got.status != http.StatusNoContent {
		t.Fatalf("the TV selecting the first profile: status %d, want 204: %s", got.status, got.body)
	}
	wantOnlyCurrentProfile(t, "the TV's own selection", listProfilesAt(t, web.base, tvCredential), first)
	wantOnlyCurrentProfile(t, "the approving phone after the TV selected", listProfilesAt(t, web.base, phone), second)
	if got := selectProfileAt(t, web.base, tvCredential, second); got.status != http.StatusNoContent {
		t.Fatalf("the TV selecting the second profile back: status %d, want 204: %s", got.status, got.body)
	}
	wantOnlyCurrentProfile(t, "the TV after selecting its starting profile back", listProfilesAt(t, web.base, tvCredential), second)
	wantOnlyCurrentProfile(t, "the approving phone after the TV selected back", listProfilesAt(t, web.base, phone), second)
}

// A profile UUID is accepted in any letter case and resolves to the same
// profile, changing only the selecting device's selection and leaving other
// devices of the account and other accounts unchanged.
func TestSelectingOwnProfileInUppercaseSucceedsAndLeavesOtherDevicesAndAccountsUnchanged(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base1, _ := deploy.serve()
	base2, _ := deploy.replica()
	credentialA := signInNamed(t, provider, base1, "uppercase-account-a", "Account A", "android-mobile")
	credentialA2 := signInNamed(t, provider, base1, "uppercase-account-a", "Account A", "apple-mobile")
	credentialB := signInNamed(t, provider, base1, "uppercase-account-b", "Account B", "android-mobile")
	accountA := deploy.accountOf("uppercase-account-a")["id"]
	firstA := currentProfileScope(t, deploy, credentialA)
	firstB := currentProfileScope(t, deploy, credentialB)
	const secondA = "a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d"
	conn := servertest.Connect(t, deploy.db.Name)
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO profiles (id, account_id, name) VALUES ($1::uuid, $2::uuid, $3)`, secondA, accountA, "Upper Guest"); err != nil {
		conn.Close(context.Background())
		t.Fatalf("inserting the second profile: %v", err)
	}
	conn.Close(context.Background())
	uppercaseA := strings.ToUpper(secondA)
	if uppercaseA == secondA {
		t.Fatal("the fixture's profile id has no lower-case letters")
	}
	chosen := selectProfileAt(t, base1, credentialA, uppercaseA)
	if chosen.status != http.StatusNoContent {
		t.Fatalf("selecting the own profile in uppercase: status %d, want 204: %s", chosen.status, chosen.body)
	}
	listedA := listProfilesAt(t, base2, credentialA)
	if len(listedA) != 2 {
		t.Fatalf("the uppercase selection's account lists %d profiles, want 2: %v", len(listedA), listedA)
	}
	wantProfileNamed(t, "the uppercase selection target", listedA, secondA, "Upper Guest")
	wantOnlyCurrentProfile(t, "the selecting device after its uppercase selection", listedA, secondA)
	wantOnlyCurrentProfile(t, "another device of the same account", listProfilesAt(t, base2, credentialA2), firstA)
	listedB := listProfilesAt(t, base2, credentialB)
	wantOnlyCurrentProfile(t, "the other account", listedB, firstB)
	for _, profile := range listedB {
		if profile.id == secondA {
			t.Fatalf("the other account lists this account's profile %s", profile.id)
		}
	}
}
