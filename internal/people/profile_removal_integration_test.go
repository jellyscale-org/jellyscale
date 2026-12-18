//go:build integration

package people_test

import (
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// An account keeps at most this many people, the removed ones included, until its
// operator purges them: four times its limit, as the contract gives it.
const storedPeopleCeiling = 4 * defaultProfileLimit

// removeProfile asks for a person to be removed from the account of the
// credential's device: a request with no body, as an app sends it.
func removeProfile(t *testing.T, base, credential, profileID string) webReply {
	t.Helper()
	header := http.Header{}
	if credential != "" {
		header.Set("Authorization", "Bearer "+credential)
	}
	return webSend(t, appClient, http.MethodDelete, base+"/api/v1/profiles/"+profileID, header, nil)
}

// wantRemoved fails unless the answer is the removal's: no content, kept by no
// cache, and no cookie set.
func wantRemoved(t *testing.T, label string, answer webReply) {
	t.Helper()
	if answer.status != http.StatusNoContent || len(answer.body) != 0 {
		t.Fatalf("%s: status %d with body %q, want 204 and no body", label, answer.status, answer.body)
	}
	wantUncached(t, label, answer)
	wantNoCookies(t, label, answer)
}

// namePerson gives a person the name a sign-in without one did not.
func namePerson(t *testing.T, deploy *deployment, profileID, name string) {
	t.Helper()
	servertest.RunSQL(t, deploy.db.Name, `UPDATE profiles SET name = $2 WHERE id = $1::uuid`, profileID, name)
}

// storedPeople are the names an account keeps, oldest first: those it lists, or those removed.
func storedPeople(t *testing.T, deploy *deployment, accountID string, removed bool) []string {
	t.Helper()
	return deploy.texts(fmt.Sprintf(
		"select name from profiles where account_id = '%s'::uuid and (hidden_at is not null) = %t order by created_at, id", accountID, removed))
}

// purgePerson has the operator purge a removed person.
func purgePerson(t *testing.T, deploy *deployment, profileID string) {
	t.Helper()
	if out, code := deploy.operate("people", "purge", "--profile", profileID); code != 0 {
		t.Fatalf("people purge exited %d:\n%s", code, out)
	}
}

func wantStoredPeople(t *testing.T, label string, deploy *deployment, accountID string, removed bool, names ...string) {
	t.Helper()
	if got := storedPeople(t, deploy, accountID, removed); !slices.Equal(got, names) {
		t.Fatalf("%s: the account keeps %q (removed: %t), want %q", label, got, removed, names)
	}
}

// Any device of an account removes any of its people. They leave every list on
// every replica at once, another account's list is as it was, and what they kept
// stays kept: their name, their language, their track picks and their places.
func TestAnyDeviceOfAnAccountRemovesAPersonAndTheyLeaveEveryList(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	otherBase, _ := deploy.replica()
	phone := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	tablet := signInNamed(t, provider, base, "household", "Ada", "apple-mobile")
	neighbour := signInNamed(t, provider, base, "neighbour", "Neighbour", "android-mobile")
	accountID := deploy.accountOf("household")["id"]
	first := currentProfileScope(t, deploy, phone)
	kids := insertProfile(t, deploy, accountID, "Kids")
	insertProfile(t, deploy, accountID, "Guest")

	// The kids keep a language, a pick of tracks and a place, and the tablet is on them while they do.
	picksPath := base + "/api/v1/titles/5eb97db7-0e14-4f7e-a883-38f7173f875f/track-picks"
	if picked := selectProfileAt(t, base, tablet, kids); picked.status != http.StatusNoContent {
		t.Fatalf("selecting the kids: status %d, want 204: %s", picked.status, picked.body)
	}
	setProfilePreferences(t, base, tablet, "de")
	kept := map[string]any{"audioTrackId": "audio.1", "subtitleTrackId": "subtitle.0"}
	wantPicks(t, "the kids' picks", send(t, appClient, http.MethodPut, picksPath, bearer(tablet), kept), kept)
	keepPlace(t, deploy, kids)
	if picked := selectProfileAt(t, base, tablet, first); picked.status != http.StatusNoContent {
		t.Fatalf("selecting the first person again: status %d, want 204: %s", picked.status, picked.body)
	}
	keptBefore := rowsKeptFor(t, deploy, kids)
	if keptBefore == 0 {
		t.Fatal("the kids kept nothing before they were removed, so the check proves nothing")
	}

	wantRemoved(t, "removing the kids", removeProfile(t, otherBase, phone, kids))

	for label, credential := range map[string]string{"the phone": phone, "the tablet": tablet} {
		for _, at := range []string{base, otherBase} {
			listed := listProfilesAt(t, at, credential)
			wantProfileNames(t, label+" at "+at, listed, "Ada", "Guest")
			wantOnlyCurrentProfile(t, label+" at "+at, listed, first)
		}
	}
	wantProfileNames(t, "another account's list", listProfilesAt(t, base, neighbour), "Neighbour")
	wantStoredPeople(t, "after the removal", deploy, accountID, true, "Kids")
	if got := rowsKeptFor(t, deploy, kids); got != keptBefore {
		t.Fatalf("the removed kids keep %d rows of state, want the %d they had", got, keptBefore)
	}
	language := deploy.row(fmt.Sprintf("select audio_mode || ' ' || preferred_audio_language from profiles where id = '%s'::uuid", kids))
	if language != "preferred deu" {
		t.Fatalf("the removed kids keep the language %q, want %q", language, "preferred deu")
	}
	if removed := deploy.count("select count(*)::text from profiles where hidden_at is not null"); removed != 1 {
		t.Fatalf("%d people are removed across the deployment, want only the kids", removed)
	}
}

// A refusal to remove a person the account does not list is the one answer for
// another account's person, an unknown one, a malformed id and a person already
// removed: nothing tells whether a person exists, or was removed, and nothing
// changes.
func TestRemovingAProfileOutsideTheAccountRefusesIdenticallyAndChangesNothing(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	neighbour := signInNamed(t, provider, base, "neighbour", "Neighbour", "android-mobile")
	accountID := deploy.accountOf("household")["id"]
	neighbourAccountID := deploy.accountOf("neighbour")["id"]
	insertProfile(t, deploy, accountID, "Guest")
	gone := insertProfile(t, deploy, accountID, "Gone")
	theirs := currentProfileScope(t, deploy, neighbour)
	theirGuest := insertProfile(t, deploy, neighbourAccountID, "Their Guest")
	wantRemoved(t, "removing the person the refusals will ask for again", removeProfile(t, base, credential, gone))

	var firstBody []byte
	var firstHeaders string
	for _, row := range []struct{ label, id string }{
		{"another account's person", theirs},
		{"another account's other person", theirGuest},
		{"another account's person in capitals", strings.ToUpper(theirs)},
		{"an unknown person", unknownProfileID},
		{"a malformed id", "not-a-uuid"},
		{"an id with a quote in it", url.PathEscape("' OR 1=1--")},
		{"the word selected", "selected"},
		{"a person already removed", gone},
		{"a person already removed, in capitals", strings.ToUpper(gone)},
	} {
		answer := removeProfile(t, base, credential, row.id)
		wantRefusal(t, row.label, answer.reply, http.StatusForbidden, "not-allowed", "reload")
		wantUncached(t, row.label, answer)
		wantNoCookies(t, row.label, answer)
		wantNoProfileSecrets(t, row.label, answer.reply, theirs, theirGuest, "Neighbour", "Their Guest", "Gone", gone, accountID, neighbourAccountID)
		headers := refusalHeaders(answer.header)
		if firstBody == nil {
			firstBody, firstHeaders = append([]byte(nil), answer.body...), headers
		} else if string(answer.body) != string(firstBody) || headers != firstHeaders {
			t.Fatalf("%s: the refusal differs from the first one:\n%s\n%s\nwant:\n%s\n%s", row.label, headers, answer.body, firstHeaders, firstBody)
		}
	}
	wantProfileNames(t, "this account's list after the refusals", listProfilesAt(t, base, credential), "Ada", "Guest")
	wantProfileNames(t, "the other account's list after the refusals", listProfilesAt(t, base, neighbour), "Neighbour", "Their Guest")
	if removed := deploy.count("select count(*)::text from profiles where hidden_at is not null"); removed != 1 {
		t.Fatalf("%d people are removed across the deployment, want only the one removed before the refusals", removed)
	}
}

// The last person an account lists is not removed, whoever asks: the account
// would have no one for a device to be. Which person is asked for is settled
// first, so a person who is not listed is answered as one is anywhere else.
func TestTheLastPersonOfAnAccountCannotBeRemoved(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	accountID := deploy.accountOf("household")["id"]
	only := currentProfileScope(t, deploy, credential)

	answer := removeProfile(t, base, credential, only)
	wantRefusal(t, "removing the only person", answer.reply, http.StatusConflict, "last-person", "reload")
	wantUncached(t, "removing the only person", answer)
	wantNoCookies(t, "removing the only person", answer)
	wantRefusal(t, "removing an unknown person from a one-person account", removeProfile(t, base, credential, unknownProfileID).reply,
		http.StatusForbidden, "not-allowed", "reload")
	wantProfileNames(t, "the list after the refusals", listProfilesAt(t, base, credential), "Ada")

	// Removing everyone else leaves one, however many are kept removed beside them.
	guest := insertProfile(t, deploy, accountID, "Guest")
	visitor := insertProfile(t, deploy, accountID, "Visitor")
	wantRemoved(t, "removing the guest", removeProfile(t, base, credential, guest))
	wantRemoved(t, "removing the visitor", removeProfile(t, base, credential, visitor))
	wantRefusal(t, "removing the only person left of three", removeProfile(t, base, credential, only).reply,
		http.StatusConflict, "last-person", "reload")
	wantRefusal(t, "removing a person who was removed, with one left", removeProfile(t, base, credential, guest).reply,
		http.StatusForbidden, "not-allowed", "reload")
	wantProfileNames(t, "the list after the last refusals", listProfilesAt(t, base, credential), "Ada")
	wantStoredPeople(t, "after the last refusals", deploy, accountID, true, "Guest", "Visitor")
}

// A removed person's name stays theirs until the operator purges them: another
// person cannot be added or renamed to it, whatever its capitals or spaces, and
// the removed person is renamed no more than they are listed. The purge frees it.
func TestARemovedPersonsNameStaysTakenUntilPurgedAndTheyCannotBeRenamed(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	neighbour := signInNamed(t, provider, base, "neighbour", "Neighbour", "android-mobile")
	accountID := deploy.accountOf("household")["id"]
	first := currentProfileScope(t, deploy, credential)
	kids := insertProfile(t, deploy, accountID, "Kids")
	wantRemoved(t, "removing the kids", removeProfile(t, base, credential, kids))

	for _, name := range []string{"Kids", "KIDS", "  kids  "} {
		wantRefusal(t, "adding "+name, addProfile(t, base, credential, name).reply, http.StatusConflict, "name-taken", "reload")
		wantRefusal(t, "renaming a person to "+name, renameProfile(t, base, credential, first, name).reply, http.StatusConflict, "name-taken", "reload")
	}
	wantRefusal(t, "renaming the removed kids", renameProfile(t, base, credential, kids, "Teens").reply, http.StatusForbidden, "not-allowed", "reload")
	wantProfileNames(t, "the list after the refusals", listProfilesAt(t, base, credential), "Ada")
	wantStoredPeople(t, "after the refusals", deploy, accountID, true, "Kids")
	// The name is the account's to hold: another account has its own Kids.
	wantProfile(t, "another account adding the same name", addProfile(t, base, neighbour, "Kids").reply, http.StatusCreated, "Kids", false)

	purgePerson(t, deploy, kids)
	wantProfile(t, "adding the name after the purge", addProfile(t, base, credential, "Kids").reply, http.StatusCreated, "Kids", false)
}

// An account's limit is the people it lists, so removing one makes room for another
// at once.
func TestRemovingAPersonMakesRoomUnderTheLimit(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "full-house", "Ada", "android-mobile")
	var last profileEntry
	for index := 2; index <= defaultProfileLimit; index++ {
		name := fmt.Sprintf("Person %d", index)
		last = wantProfile(t, "adding "+name, addProfile(t, base, credential, name).reply, http.StatusCreated, name, false)
	}
	wantRefusal(t, "adding to a full account", addProfile(t, base, credential, "Latecomer").reply, http.StatusConflict, "too-many-people", "ask-operator")

	wantRemoved(t, "removing one of a full account", removeProfile(t, base, credential, last.id))
	wantProfile(t, "adding to the room the removal made", addProfile(t, base, credential, "Latecomer").reply, http.StatusCreated, "Latecomer", false)
	wantRefusal(t, "adding to the account full again", addProfile(t, base, credential, "Another").reply, http.StatusConflict, "too-many-people", "ask-operator")
	if got := len(listProfilesAt(t, base, credential)); got != defaultProfileLimit {
		t.Fatalf("the account lists %d people, want %d", got, defaultProfileLimit)
	}
}

// Removed people are kept, so an account keeps at most four times its limit of
// people in all, and adding stops there until the operator purges, however few
// people it lists. Neither renaming nor removing adds a person.
func TestAnAccountKeepsAtMostFourTimesItsLimitOfPeopleRemovedOnesIncluded(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "small-house", "Ada", "android-mobile")
	accountID := deploy.accountOf("small-house")["id"]
	servertest.RunSQL(t, deploy.db.Name,
		`INSERT INTO profiles (account_id, name, hidden_at) SELECT $1::uuid, 'Gone ' || n, now() FROM generate_series(1, $2::int) AS n`,
		accountID, storedPeopleCeiling-2)

	kept := wantProfile(t, "adding the last person the ceiling allows", addProfile(t, base, credential, "Kept").reply, http.StatusCreated, "Kept", false)
	answer := addProfile(t, base, credential, "One too many")
	wantRefusal(t, "adding past the ceiling with two people listed", answer.reply, http.StatusConflict, "too-many-people", "ask-operator")
	wantUncached(t, "adding past the ceiling", answer)
	wantProfileNames(t, "the list after the refusal", listProfilesAt(t, base, credential), "Ada", "Kept")
	wantProfile(t, "renaming at the ceiling", renameProfile(t, base, credential, kept.id, "Renamed").reply, http.StatusOK, "Renamed", false)
	wantRemoved(t, "removing at the ceiling", removeProfile(t, base, credential, kept.id))
	wantRefusal(t, "adding at the ceiling after a removal", addProfile(t, base, credential, "Again").reply, http.StatusConflict, "too-many-people", "ask-operator")

	purgePerson(t, deploy, deploy.row(`select id::text from profiles where name = 'Gone 1'`))
	wantProfile(t, "adding to the room the purge made", addProfile(t, base, credential, "Again").reply, http.StatusCreated, "Again", false)
}

// A web session removes the people of its own account on the page key and origin
// every web request needs, and a device that is not signed in removes no one.
func TestAWebSessionRemovesAPersonOfItsOwnAccountAndAStrangerRemovesNoOne(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab, _ := web.signIn(visitor, "web-household", "Chrome on Linux")
	phone := web.phone("web-household")
	first := currentProfileScope(t, web.deploy, phone)
	namePerson(t, web.deploy, first, "Ada")
	accountID := web.deploy.accountOf("web-household")["id"]
	kids := insertProfile(t, web.deploy, accountID, "Kids")
	insertProfile(t, web.deploy, accountID, "Guest")
	removing := func(key string) http.Header { return visitor.sameOrigin(http.MethodDelete, key) }
	foreign := removing(tab.key)
	foreign.Set("Sec-Fetch-Site", "cross-site")
	foreign.Set("Origin", "https://elsewhere.test")

	for _, row := range []struct {
		label          string
		header         http.Header
		status         int
		reason, action string
	}{
		{"removing from another origin", foreign, http.StatusForbidden, "wrong-origin", "ask-operator"},
		{"removing without the page key", removing(""), http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"removing with another page key", removing(randomToken(t, 32)), http.StatusUnauthorized, "not-signed-in", "sign-in"},
	} {
		answer := webSend(t, visitor.client, http.MethodDelete, web.base+"/api/v1/profiles/"+kids, row.header, nil)
		wantRefusal(t, row.label, answer.reply, row.status, row.reason, row.action)
		wantUncached(t, row.label, answer)
	}
	wantProfileNames(t, "the phone's list after the refused requests", listProfilesAt(t, web.base, phone), "Ada", "Kids", "Guest")

	wantRemoved(t, "the web session removing the kids", tab.request(http.MethodDelete, "/api/v1/profiles/"+kids))
	listed := profilesIn(t, tab.request(http.MethodGet, "/api/v1/profiles").reply)
	wantProfileNames(t, "the web session's list", listed, "Ada", "Guest")
	wantOnlyCurrentProfile(t, "the web session's list", listed, first)
	wantProfileNames(t, "the phone's list", listProfilesAt(t, web.base, phone), "Ada", "Guest")

	// A device that signed out, a credential nobody has, and no credential at all.
	tablet := web.phone("web-household")
	if out := send(t, appClient, http.MethodPost, web.base+"/api/v1/sign-out", bearer(tablet), nil); out.status != http.StatusNoContent {
		t.Fatalf("signing the tablet out: status %d, want 204: %s", out.status, out.body)
	}
	for _, row := range []struct{ label, credential string }{
		{"no credential", ""},
		{"a made-up credential", randomToken(t, 32)},
		{"the credential of a device that signed out", tablet},
	} {
		answer := removeProfile(t, web.base, row.credential, first)
		wantRefusal(t, "removing with "+row.label, answer.reply, http.StatusUnauthorized, "not-signed-in", "sign-in")
		wantUncached(t, "removing with "+row.label, answer)
	}
	wantProfileNames(t, "the phone's list after the refusals", listProfilesAt(t, web.base, phone), "Ada", "Guest")
}
