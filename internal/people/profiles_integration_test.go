//go:build integration

package people_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

const unknownProfileID = "00000000-0000-4000-8000-000000000097"

type profileEntry struct {
	id      string
	name    string
	current bool
}

// signInNamed signs a phone in through the fake provider with a display name
// claim, so the account (and its first profile) takes that name.
func signInNamed(t *testing.T, provider *fakeProvider, base, subject, name, app string) string {
	t.Helper()
	ph := newPhone(t, base)
	start := ph.openAs(app)
	if start.status != http.StatusFound {
		t.Fatalf("starting a named sign-in for %s: status %d, want a redirect to the provider: %s", app, start.status, start.body)
	}
	claims := idClaims(provider.URL, subject, queryParam(t, start.location, "nonce"), time.Now().Add(5*time.Minute))
	claims["name"] = name
	provider.queue(subject+"-"+app+"-"+name, claims, provider.key)
	back := send(t, ph.browser, http.MethodGet,
		base+"/api/v1/sign-in/return?code=fake-code&state="+queryParam(t, start.location, "state"), nil, nil)
	created := ph.exchange(queryParam(t, back.location, "code"))
	if created.status != http.StatusCreated {
		t.Fatalf("the named sign-in's device request for %s: status %d, want 201: %s", app, created.status, created.body)
	}
	return stringField(t, created.object(t), "credential")
}

func currentProfileScope(t *testing.T, deploy *deployment, credential string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(credential))
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	var id string
	if err := conn.QueryRow(context.Background(),
		`SELECT profile_id::text FROM devices WHERE credential_hash = $1`, sum[:]).Scan(&id); err != nil {
		t.Fatalf("the credential's device has no profile: %v", err)
	}
	return id
}

func insertProfile(t *testing.T, deploy *deployment, accountID, name string) string {
	t.Helper()
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	var id string
	if err := conn.QueryRow(context.Background(),
		`INSERT INTO profiles (account_id, name) VALUES ($1::uuid, $2) RETURNING id::text`, accountID, name).Scan(&id); err != nil {
		t.Fatalf("inserting profile %q: %v", name, err)
	}
	return id
}

func profilesIn(t *testing.T, answer reply) []profileEntry {
	t.Helper()
	if answer.status != http.StatusOK {
		t.Fatalf("profile list: status %d, want 200: %s", answer.status, answer.body)
	}
	object := answer.object(t)
	if len(object) != 1 {
		t.Fatalf("profile list holds %d top-level fields, want only profiles: %s", len(object), answer.body)
	}
	items, ok := object["profiles"].([]any)
	if !ok {
		t.Fatalf("profile list holds no profiles array: %s", answer.body)
	}
	profiles := make([]profileEntry, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("a profile entry is not an object: %v", item)
		}
		if len(entry) != 6 {
			t.Fatalf("a profile entry holds fields %v, want only id, name, current, limited, protected and pinRequired: %s", entry, answer.body)
		}
		id, idOK := entry["id"].(string)
		name, nameOK := entry["name"].(string)
		current, currentOK := entry["current"].(bool)
		_, limitedOK := entry["limited"].(bool)
		_, protectedOK := entry["protected"].(bool)
		_, pinRequiredOK := entry["pinRequired"].(bool)
		if !idOK || !nameOK || !currentOK || !limitedOK || !protectedOK || !pinRequiredOK || !uuidShape.MatchString(id) {
			t.Fatalf("a profile entry is not {id: uuid, name: string, current: bool, limited: bool, protected: bool, pinRequired: bool}: %v", entry)
		}
		profiles = append(profiles, profileEntry{id: id, name: name, current: current})
	}
	return profiles
}

func listProfilesAt(t *testing.T, base, credential string) []profileEntry {
	t.Helper()
	return profilesIn(t, send(t, appClient, http.MethodGet, base+"/api/v1/profiles", bearer(credential), nil))
}

func wantOnlyCurrentProfile(t *testing.T, label string, profiles []profileEntry, id string) {
	t.Helper()
	var current []profileEntry
	for _, profile := range profiles {
		if profile.current {
			current = append(current, profile)
		}
	}
	if len(current) != 1 || current[0].id != id {
		t.Fatalf("%s: current profiles are %v, want only %s", label, current, id)
	}
}

func wantProfileNamed(t *testing.T, label string, profiles []profileEntry, id, name string) {
	t.Helper()
	for _, profile := range profiles {
		if profile.id == id {
			if profile.name != name {
				t.Fatalf("%s: profile %s is named %q, want %q", label, id, profile.name, name)
			}
			return
		}
	}
	t.Fatalf("%s: profile %s is not listed: %v", label, id, profiles)
}

func selectProfileAt(t *testing.T, base, credential, profileID string) reply {
	t.Helper()
	return send(t, appClient, http.MethodPut, base+"/api/v1/profiles/selected", bearer(credential),
		map[string]any{"profileId": profileID})
}

func sendProfileSelectionBody(t *testing.T, base, credential, body string) webReply {
	t.Helper()
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	if credential != "" {
		header.Set("Authorization", "Bearer "+credential)
	}
	return webSend(t, appClient, http.MethodPut, base+"/api/v1/profiles/selected", header, []byte(body))
}

// refusalHeaders is the answer's headers except Date, sorted, for proving two
// refusals are indistinguishable.
func refusalHeaders(header http.Header) string {
	names := make([]string, 0, len(header))
	for name := range header {
		if !strings.EqualFold(name, "Date") {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	var text strings.Builder
	for _, name := range names {
		fmt.Fprintf(&text, "%s: %q\n", name, header.Values(name))
	}
	return text.String()
}

func setProfilePreferences(t *testing.T, base, credential, language string) {
	t.Helper()
	answer := send(t, appClient, http.MethodPut, base+"/api/v1/preferences/languages", bearer(credential), map[string]any{
		"audioMode": "preferred", "preferredAudioLanguage": language, "subtitleMode": "off",
	})
	if answer.status != http.StatusOK {
		t.Fatalf("setting preferences to %s: status %d, want 200: %s", language, answer.status, answer.body)
	}
}

func wantProfilePreferences(t *testing.T, label, base, credential, language string) {
	t.Helper()
	answer := send(t, appClient, http.MethodGet, base+"/api/v1/preferences/languages", bearer(credential), nil)
	wantPreferences(t, label, answer, map[string]any{
		"audioMode": "preferred", "preferredAudioLanguage": language,
		"subtitleMode": "off", "preferredSubtitleLanguage": nil,
	})
}

func wantNoProfileSecrets(t *testing.T, label string, answer reply, secrets ...string) {
	t.Helper()
	for _, secret := range secrets {
		if secret != "" && bytes.Contains(answer.body, []byte(secret)) {
			t.Fatalf("%s: the answer reveals %q: %s", label, secret, answer.body)
		}
	}
}

// An account with two profiles lists both by opaque id and display name only,
// selects either freely, and every replica and existing profile-scoped operation
// resolves the selection. A fresh device picks without re-authentication or
// provider contact, and devices keep their own selections.
func TestProfilesAreListedSelectedAcrossReplicasAndFreshSessions(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base1, _ := deploy.serve()
	base2, _ := deploy.replica()
	firstCredential := signInNamed(t, provider, base1, "profile-person", "Ada", "android-mobile")
	otherCredential := signInNamed(t, provider, base1, "other-profile-person", "Other Person", "android-mobile")
	accountID := deploy.accountOf("profile-person")["id"]
	otherAccountID := deploy.accountOf("other-profile-person")["id"]
	firstProfile := currentProfileScope(t, deploy, firstCredential)
	secondProfile := insertProfile(t, deploy, accountID, "Guest")
	otherProfile := insertProfile(t, deploy, otherAccountID, "Other Guest")

	listed := listProfilesAt(t, base1, firstCredential)
	if len(listed) != 2 {
		t.Fatalf("the profile list holds %d profiles, want 2: %v", len(listed), listed)
	}
	wantProfileNamed(t, "the first profile", listed, firstProfile, "Ada")
	wantProfileNamed(t, "the second profile", listed, secondProfile, "Guest")
	wantOnlyCurrentProfile(t, "the selected profile", listed, firstProfile)
	listBody := send(t, appClient, http.MethodGet, base1+"/api/v1/profiles", bearer(firstCredential), nil)
	for _, forbidden := range []string{"audioMode", "preferredAudioLanguage", "subtitleMode", "position", "history", "place"} {
		if strings.Contains(string(listBody.body), forbidden) {
			t.Fatalf("the profile list exposes %q", forbidden)
		}
	}
	otherListed := listProfilesAt(t, base1, otherCredential)
	if len(otherListed) != 2 {
		t.Fatalf("the other account has %d listed profiles, want 2: %v", len(otherListed), otherListed)
	}
	for _, profile := range otherListed {
		if profile.id == firstProfile || profile.id == secondProfile {
			t.Fatalf("the other account lists this account's profile %s", profile.id)
		}
	}
	for _, profile := range listed {
		if profile.id == otherProfile {
			t.Fatalf("this account lists another account's profile %s", profile.id)
		}
	}
	wantNoProfileSecrets(t, "the profile list", send(t, appClient, http.MethodGet, base1+"/api/v1/profiles", bearer(firstCredential), nil),
		otherProfile, "Other Guest")
	// Existing single-profile sign-in and existing operation answer stay unchanged,
	// but for the account's own name, which no profile alters.
	meAnswer := me(t, base1, otherCredential)
	if meAnswer.status != http.StatusOK {
		t.Fatalf("me for the single-profile account: status %d, want 200: %s", meAnswer.status, meAnswer.body)
	}
	if object := meAnswer.object(t); len(object) != 2 || object["isOperator"] != false || object["accountName"] != "Other Person" {
		t.Fatalf("me's answer changed: %s", meAnswer.body)
	}

	setProfilePreferences(t, base1, firstCredential, "fr")
	listed = listProfilesAt(t, base2, firstCredential)
	wantProfileNamed(t, "the first profile on the other replica", listed, firstProfile, "Ada")
	wantNoProfileSecrets(t, "the profile list after preferences were stored",
		send(t, appClient, http.MethodGet, base2+"/api/v1/profiles", bearer(firstCredential), nil),
		"audioMode", "preferredAudioLanguage", "fra")
	callsBefore := provider.tokenCalls()
	chosen := send(t, appClient, http.MethodPut, base1+"/api/v1/profiles/selected", bearer(firstCredential), map[string]any{
		"profileId": secondProfile, "unknown": "ignored", "accountId": otherAccountID,
	})
	if chosen.status != http.StatusNoContent {
		t.Fatalf("selecting the second profile: status %d, want 204: %s", chosen.status, chosen.body)
	}
	if calls := provider.tokenCalls(); calls != callsBefore {
		t.Fatalf("selecting a profile contacted the provider %d times, want none", calls-callsBefore)
	}
	listedOnOther := listProfilesAt(t, base2, firstCredential)
	wantOnlyCurrentProfile(t, "the second profile selected on the other replica", listedOnOther, secondProfile)
	// The selected profile's state is the one existing operations resolve on that replica.
	defaults := map[string]any{"audioMode": "original", "preferredAudioLanguage": nil, "subtitleMode": "off", "preferredSubtitleLanguage": nil}
	wantPreferences(t, "the second profile's defaults on another replica",
		send(t, appClient, http.MethodGet, base2+"/api/v1/preferences/languages", bearer(firstCredential), nil), defaults)
	setProfilePreferences(t, base2, firstCredential, "de")

	// Either profile can be picked and changes take effect on every replica.
	selectedBack := send(t, appClient, http.MethodPut, base2+"/api/v1/profiles/selected", bearer(firstCredential),
		map[string]any{"profileId": firstProfile})
	if selectedBack.status != http.StatusNoContent {
		t.Fatalf("selecting the first profile back: status %d, want 204: %s", selectedBack.status, selectedBack.body)
	}
	wantOnlyCurrentProfile(t, "the first profile selected back", listProfilesAt(t, base1, firstCredential), firstProfile)
	wantProfilePreferences(t, "the first profile's preferences after selecting it back", base1, firstCredential, "fra")
	// The idempotent pick of the current profile is accepted too.
	if again := selectProfileAt(t, base1, firstCredential, firstProfile); again.status != http.StatusNoContent {
		t.Fatalf("selecting the current profile again: status %d, want 204: %s", again.status, again.body)
	}

	// A fresh sign-in on a new device starts on the account's first profile and
	// can pick another freely without re-authentication or provider contact.
	freshCalls := provider.tokenCalls()
	freshCredential := signInNamed(t, provider, base1, "profile-person", "Ada", "apple-mobile")
	if calls := provider.tokenCalls(); calls != freshCalls+1 {
		t.Fatalf("a fresh sign-in made %d provider token calls, want 1", calls-freshCalls)
	}
	freshListed := listProfilesAt(t, base1, freshCredential)
	wantOnlyCurrentProfile(t, "a fresh device's default profile", freshListed, firstProfile)
	callsBefore = provider.tokenCalls()
	if picked := selectProfileAt(t, base1, freshCredential, secondProfile); picked.status != http.StatusNoContent {
		t.Fatalf("a fresh device selecting the second profile: status %d, want 204: %s", picked.status, picked.body)
	}
	if calls := provider.tokenCalls(); calls != callsBefore {
		t.Fatalf("a fresh device's selection contacted the provider %d times, want none", calls-callsBefore)
	}
	wantOnlyCurrentProfile(t, "the fresh device's selected profile on another replica", listProfilesAt(t, base2, freshCredential), secondProfile)
	wantOnlyCurrentProfile(t, "the first device's selection stays its own", listProfilesAt(t, base2, firstCredential), firstProfile)
}

// An unknown profile, another account's profile and every malformed selection
// get one identical refusal, reveal no profile, and change no account's or
// device's selection. Unknown fields are ignored; duplicate declared fields are
// refused.
func TestSelectingOutsideTheCredentialAccountRefusesIdenticallyAndChangesNothing(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base1, _ := deploy.serve()
	base2, _ := deploy.replica()
	credentialA := signInNamed(t, provider, base1, "account-a", "Account A", "android-mobile")
	credentialA2 := signInNamed(t, provider, base1, "account-a", "Account A", "apple-mobile")
	credentialB := signInNamed(t, provider, base1, "account-b", "Account B", "android-mobile")
	accountA := deploy.accountOf("account-a")["id"]
	accountB := deploy.accountOf("account-b")["id"]
	a1 := currentProfileScope(t, deploy, credentialA)
	a2 := insertProfile(t, deploy, accountA, "A Second")
	b1 := currentProfileScope(t, deploy, credentialB)
	b2 := insertProfile(t, deploy, accountB, "B Second")
	if got := selectProfileAt(t, base1, credentialA, a2); got.status != http.StatusNoContent {
		t.Fatalf("baseline selection of a2: status %d, want 204: %s", got.status, got.body)
	}
	if got := selectProfileAt(t, base1, credentialB, b2); got.status != http.StatusNoContent {
		t.Fatalf("baseline selection of b2: status %d, want 204: %s", got.status, got.body)
	}
	if got := selectProfileAt(t, base1, credentialA2, a1); got.status != http.StatusNoContent {
		t.Fatalf("baseline selection of a1 on the second device: status %d, want 204: %s", got.status, got.body)
	}

	// A person of this account who was removed is refused as a person who was never there.
	a3 := insertProfile(t, deploy, accountA, "A Removed")
	wantRemoved(t, "removing a person so that selecting them can be refused", removeProfile(t, base1, credentialA, a3))

	uppercaseB2 := strings.ToUpper(b2)
	cases := []struct {
		name string
		body string
	}{
		{"another account's profile", fmt.Sprintf(`{"profileId":%q}`, b2)},
		{"another account's profile in capitals", fmt.Sprintf(`{"profileId":%q}`, uppercaseB2)},
		{"unknown profile", fmt.Sprintf(`{"profileId":%q}`, unknownProfileID)},
		{"unknown profile with an account ownership claim", fmt.Sprintf(`{"profileId":%q,"accountId":%q}`, unknownProfileID, accountA)},
		{"another account's profile with an ownership claim", fmt.Sprintf(`{"profileId":%q,"accountId":%q}`, b2, accountB)},
		{"a removed person of this account", fmt.Sprintf(`{"profileId":%q}`, a3)},
		{"a removed person of this account in capitals", fmt.Sprintf(`{"profileId":%q}`, strings.ToUpper(a3))},
		{"malformed id", `{"profileId":"not-a-uuid"}`},
		{"empty id", `{"profileId":""}`},
		{"null id", `{"profileId":null}`},
		{"missing id", `{}`},
		{"number id", `{"profileId":123}`},
		{"array id", fmt.Sprintf(`{"profileId":[%q]}`, a1)},
		{"object id", fmt.Sprintf(`{"profileId":{"id":%q}}`, a1)},
		{"malformed json", `{"profileId":`},
		{"trailing json", fmt.Sprintf(`{"profileId":%q} {}`, a1)},
		{"duplicate profileId", fmt.Sprintf(`{"profileId":%q,"profileId":%q}`, a2, b2)},
		{"duplicate with different capitals", fmt.Sprintf(`{"profileId":%q,"ProfileId":%q}`, a2, b2)},
		{"sql injection id", `{"profileId":"' OR 1=1--"}`},
	}
	var firstRefusal []byte
	var firstHeaders string
	for _, row := range cases {
		answer := sendProfileSelectionBody(t, base2, credentialA, row.body)
		wantRefusal(t, row.name, answer.reply, http.StatusBadRequest, "invalid-request", "update-app")
		wantUncached(t, row.name, answer)
		wantNoCookies(t, row.name, answer)
		headers := refusalHeaders(answer.header)
		if firstRefusal == nil {
			firstRefusal = append([]byte(nil), answer.body...)
			firstHeaders = headers
		} else {
			if !bytes.Equal(firstRefusal, answer.body) {
				t.Fatalf("%s: refusal %s differs from the first refusal %s", row.name, answer.body, firstRefusal)
			}
			if headers != firstHeaders {
				t.Fatalf("%s: refusal headers differ from the first refusal:\n%s\nwant:\n%s", row.name, headers, firstHeaders)
			}
		}
		wantNoProfileSecrets(t, row.name, answer.reply, a1, a2, a3, b1, b2, "Account A", "A Second", "A Removed", "Account B", "B Second")
	}
	wantOnlyCurrentProfile(t, "the selecting device after every refusal", listProfilesAt(t, base1, credentialA), a2)
	wantOnlyCurrentProfile(t, "another device of the selecting account after every refusal", listProfilesAt(t, base1, credentialA2), a1)
	wantOnlyCurrentProfile(t, "the other account after every refusal", listProfilesAt(t, base1, credentialB), b2)

	// Unknown request fields and field-name capitals are ignored; the value
	// itself is still validated against the credential account.
	accepted := sendProfileSelectionBody(t, base2, credentialA,
		fmt.Sprintf(`{"ProfileId":%q,"accountId":%q,"note":{"any":"thing"}}`, a1, accountB))
	if accepted.status != http.StatusNoContent {
		t.Fatalf("selection with unknown fields: status %d, want 204: %s", accepted.status, accepted.body)
	}
	wantOnlyCurrentProfile(t, "the case-insensitive field selection", listProfilesAt(t, base1, credentialA), a1)
	// A duplicate profileId is never taken even when its last value is this
	// account's own profile.
	duplicateOwn := sendProfileSelectionBody(t, base2, credentialA,
		fmt.Sprintf(`{"profileId":%q,"profileId":%q}`, b2, a1))
	wantRefusal(t, "a duplicate field whose last value is this account's profile", duplicateOwn.reply,
		http.StatusBadRequest, "invalid-request", "update-app")
	wantOnlyCurrentProfile(t, "the selection after a duplicate field", listProfilesAt(t, base1, credentialA), a1)
	wantOnlyCurrentProfile(t, "the other account after a duplicate field", listProfilesAt(t, base1, credentialB), b2)
}

// No unauthenticated, wrongly authenticated or malformed-anonymous request
// returns profiles or reveals an identifier or label.
func TestProfileRequestsWithoutCredentialsRevealNothing(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "private-person", "Private Name", "android-mobile")
	accountID := deploy.accountOf("private-person")["id"]
	first := currentProfileScope(t, deploy, credential)
	second := insertProfile(t, deploy, accountID, "Private Second")
	secrets := []string{first, second, "Private Name", "Private Second"}

	header := http.Header{}
	header.Add("Authorization", "Bearer "+credential)
	header.Add("Authorization", "Bearer "+credential)
	duplicateAuth := webSend(t, appClient, http.MethodGet, base+"/api/v1/profiles", header, nil).reply
	wantRefusal(t, "the list with two Authorization headers", duplicateAuth, http.StatusUnauthorized, "not-signed-in", "sign-in")
	wantNoProfileSecrets(t, "the list with two Authorization headers", duplicateAuth, secrets...)

	cases := []struct {
		name   string
		method string
		target string
		header map[string]string
		body   string
		status int
		reason string
		action string
	}{
		{"the list without a credential", http.MethodGet, "/api/v1/profiles", nil, "", http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"the list with a short bearer", http.MethodGet, "/api/v1/profiles", map[string]string{"Authorization": "Bearer short"}, "", http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"the list with a made-up bearer", http.MethodGet, "/api/v1/profiles", bearer(randomToken(t, 32)), "", http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"the list with a credential in the link", http.MethodGet, "/api/v1/profiles?credential=" + credential, nil, "", http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"the list with a credential in a cookie", http.MethodGet, "/api/v1/profiles", map[string]string{"Cookie": "credential=" + credential}, "", http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"the select without a credential", http.MethodPut, "/api/v1/profiles/selected", nil, fmt.Sprintf(`{"profileId":%q}`, second), http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"the select with a made-up bearer and malformed body", http.MethodPut, "/api/v1/profiles/selected", bearer(randomToken(t, 32)), `{"profileId":`, http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"the add without a credential", http.MethodPost, "/api/v1/profiles", nil, `{"name":"Nobody"}`, http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"the rename without a credential", http.MethodPut, "/api/v1/profiles/" + second + "/name", nil, `{"name":"Nobody"}`, http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"the remove without a credential", http.MethodDelete, "/api/v1/profiles/" + second, nil, "", http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"the list with the wrong method", http.MethodDelete, "/api/v1/profiles", nil, "", http.StatusNotFound, "not-offered", "ask-operator"},
		{"the select with the wrong method", http.MethodGet, "/api/v1/profiles/selected", nil, "", http.StatusNotFound, "not-offered", "ask-operator"},
	}
	for _, row := range cases {
		request, err := http.NewRequest(row.method, base+row.target, strings.NewReader(row.body))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Content-Type", "application/json")
		for name, value := range row.header {
			request.Header.Set(name, value)
		}
		response, err := appClient.Do(request)
		if err != nil {
			t.Fatalf("%s: no answer: %v", row.name, err)
		}
		data := new(bytes.Buffer)
		_, readErr := data.ReadFrom(response.Body)
		response.Body.Close()
		if readErr != nil {
			t.Fatalf("%s: reading the answer: %v", row.name, readErr)
		}
		answer := reply{status: response.StatusCode, body: data.Bytes()}
		wantRefusal(t, row.name, answer, row.status, row.reason, row.action)
		wantNoProfileSecrets(t, row.name, answer, secrets...)
		if object := answer.object(t); len(object) != 3 {
			t.Fatalf("%s: the refusal has fields %v, want only service, reason and action", row.name, object)
		}
	}
	wantOnlyCurrentProfile(t, "the selection after the unauthenticated requests", listProfilesAt(t, base, credential), first)
	if got := selectProfileAt(t, base, credential, second); got.status != http.StatusNoContent {
		t.Fatalf("the still-signed-in device selecting its profile: status %d, want 204: %s", got.status, got.body)
	}
	wantOnlyCurrentProfile(t, "the selection after the unauthenticated requests", listProfilesAt(t, base, credential), second)
}

// A web session uses the same account-scoped listing and per-session selection,
// requires its page key and origin, and leaves a phone device of the same account
// on its own selection.
func TestWebSessionListsAndSelectsOwnAccountProfiles(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab, _ := web.signIn(visitor, "web-profile-person", "Chrome on Linux")
	accountID := web.deploy.accountOf("web-profile-person")["id"]
	conn := servertest.Connect(t, web.deploy.db.Name)
	var firstProfile string
	if err := conn.QueryRow(context.Background(),
		`SELECT id::text FROM profiles WHERE account_id = $1::uuid ORDER BY created_at, id LIMIT 1`, accountID).Scan(&firstProfile); err != nil {
		conn.Close(context.Background())
		t.Fatalf("the web account's first profile: %v", err)
	}
	if _, err := conn.Exec(context.Background(), `UPDATE profiles SET name = $2 WHERE id = $1::uuid`, firstProfile, "Web Owner"); err != nil {
		conn.Close(context.Background())
		t.Fatalf("naming the first profile: %v", err)
	}
	conn.Close(context.Background())
	secondProfile := insertProfile(t, web.deploy, accountID, "Web Guest")
	phoneCredential := web.phone("web-profile-person")

	response := webSend(t, visitor.client, http.MethodGet, web.base+"/api/v1/profiles",
		visitor.sameOrigin(http.MethodGet, tab.key), nil)
	listed := profilesIn(t, response.reply)
	if len(listed) != 2 {
		t.Fatalf("the web profile list holds %d profiles, want 2: %v", len(listed), listed)
	}
	wantProfileNamed(t, "the web first profile", listed, firstProfile, "Web Owner")
	wantProfileNamed(t, "the web second profile", listed, secondProfile, "Web Guest")
	wantOnlyCurrentProfile(t, "the web session's selected profile", listed, firstProfile)

	header := visitor.sameOrigin(http.MethodPut, tab.key)
	header.Set("Content-Type", "application/json")
	selected := webSend(t, visitor.client, http.MethodPut, web.base+"/api/v1/profiles/selected", header,
		[]byte(fmt.Sprintf(`{"profileId":%q}`, secondProfile)))
	if selected.status != http.StatusNoContent {
		t.Fatalf("the web session selecting the second profile: status %d, want 204: %s", selected.status, selected.body)
	}
	wantOnlyCurrentProfile(t, "the web session after selecting the second profile",
		profilesIn(t, tab.request(http.MethodGet, "/api/v1/profiles").reply), secondProfile)
	wantOnlyCurrentProfile(t, "the phone device of the same account after the web session selected",
		listProfilesAt(t, web.base, phoneCredential), firstProfile)

	for _, row := range []struct {
		name   string
		header http.Header
		status int
		reason string
		action string
	}{
		{"a web list without its page key", visitor.sameOrigin(http.MethodGet, ""), http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"a web list with another page key", visitor.sameOrigin(http.MethodGet, randomToken(t, 32)), http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"a web select without its page key", visitor.sameOrigin(http.MethodPut, ""), http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"a web select from another origin", func() http.Header {
			h := http.Header{}
			h.Set("Sec-Fetch-Site", "cross-site")
			h.Set("Origin", "https://elsewhere.test")
			h.Set(pageKeyHeader, tab.key)
			h.Set("Content-Type", "application/json")
			return h
		}(), http.StatusForbidden, "wrong-origin", "ask-operator"},
	} {
		body := []byte(nil)
		if row.name == "a web select without its page key" || row.name == "a web select from another origin" {
			row.header.Set("Content-Type", "application/json")
			body = []byte(fmt.Sprintf(`{"profileId":%q}`, firstProfile))
		}
		method, target := http.MethodGet, "/api/v1/profiles"
		if strings.Contains(row.name, "select") {
			method, target = http.MethodPut, "/api/v1/profiles/selected"
		}
		answer := webSend(t, visitor.client, method, web.base+target, row.header, body).reply
		wantRefusal(t, row.name, answer, row.status, row.reason, row.action)
		wantNoProfileSecrets(t, row.name, answer, firstProfile, secondProfile, "Web Owner", "Web Guest")
	}
	wantOnlyCurrentProfile(t, "the web session after the refused requests",
		profilesIn(t, tab.request(http.MethodGet, "/api/v1/profiles").reply), secondProfile)
	if again := selectProfileAt(t, web.base, "", secondProfile); again.status != http.StatusUnauthorized {
		t.Fatalf("selecting with only a bearer requirement and no credential: status %d, want 401: %s", again.status, again.body)
	}
}

// Two concurrent picks of valid profiles are both validated and serialized: both
// succeed and the later commit is the selection. The first request is held
// before its account lock while the second finishes, so the final writer is
// deterministic.
func TestConcurrentProfileSelectionsBothValidateAndTheLastCommitWins(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	heldBase, proxy := deploy.serveThroughProxy()
	credential := signInNamed(t, provider, base, "concurrent-person", "Concurrent", "android-mobile")
	accountID := deploy.accountOf("concurrent-person")["id"]
	firstProfile := currentProfileScope(t, deploy, credential)
	secondProfile := insertProfile(t, deploy, accountID, "Second")
	if got := selectProfileAt(t, base, credential, firstProfile); got.status != http.StatusNoContent {
		t.Fatalf("baseline selection: status %d, want 204: %s", got.status, got.body)
	}

	started := make(chan struct{})
	releaseLock := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseLock) })
	t.Cleanup(release)
	proxy.OnStatement(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("FROM accounts WHERE id = $1 FOR UPDATE")) },
		func() {
			close(started)
			<-releaseLock
		},
		func() {},
	)
	answers := make(chan inFlight, 1)
	go func() {
		request, err := http.NewRequest(http.MethodPut, heldBase+"/api/v1/profiles/selected",
			strings.NewReader(fmt.Sprintf(`{"profileId":%q}`, firstProfile)))
		if err != nil {
			answers <- inFlight{err: err}
			return
		}
		request.Header.Set("Authorization", "Bearer "+credential)
		request.Header.Set("Content-Type", "application/json")
		response, err := appClient.Do(request)
		if err != nil {
			answers <- inFlight{err: err}
			return
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		answers <- inFlight{answer: reply{status: response.StatusCode, body: body}, err: err}
	}()
	select {
	case <-started:
	case <-time.After(time.Minute):
		t.Fatal("the first selection did not reach the account lock")
	}
	second := selectProfileAt(t, heldBase, credential, secondProfile)
	if second.status != http.StatusNoContent {
		t.Fatalf("the second concurrent selection: status %d, want 204: %s", second.status, second.body)
	}
	release()
	first := <-answers
	if first.err != nil {
		t.Fatalf("the held first selection: no answer: %v", first.err)
	}
	if first.answer.status != http.StatusNoContent {
		t.Fatalf("the held first selection: status %d, want 204: %s", first.answer.status, first.answer.body)
	}
	// The first request reached the lock last, so its commit is the selection.
	wantOnlyCurrentProfile(t, "the concurrent selections' final state", listProfilesAt(t, base, credential), firstProfile)
}
