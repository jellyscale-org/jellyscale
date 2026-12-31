//go:build integration

package people_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// The limit an account has until its operator sets another, and the longest name
// a person keeps, as the contract gives them.
const (
	defaultProfileLimit = 10
	longestProfileName  = 128
)

// editRequest sends one add or rename: a JSON body, and a credential unless it is empty.
func editRequest(method, target, credential, body string) (webReply, error) {
	header := http.Header{}
	header.Set("Content-Type", "application/json")
	if credential != "" {
		header.Set("Authorization", "Bearer "+credential)
	}
	return rawSend(appClient, method, target, header, []byte(body))
}

func sendProfileEdit(t *testing.T, method, target, credential, body string) webReply {
	t.Helper()
	answer, err := editRequest(method, target, credential, body)
	if err != nil {
		t.Fatalf("%s %s: no answer: %v", method, target, err)
	}
	return answer
}

// startProfileEdit sends an add or rename in the background and returns its answer.
func startProfileEdit(method, target, credential, body string) <-chan inFlight {
	answers := make(chan inFlight, 1)
	go func() {
		answer, err := editRequest(method, target, credential, body)
		answers <- inFlight{answer: answer.reply, err: err}
	}()
	return answers
}

func nameBody(t *testing.T, name string) string {
	t.Helper()
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func addProfile(t *testing.T, base, credential, name string) webReply {
	t.Helper()
	return sendProfileEdit(t, http.MethodPost, base+"/api/v1/profiles", credential, nameBody(t, name))
}

func renameProfile(t *testing.T, base, credential, profileID, name string) webReply {
	t.Helper()
	return sendProfileEdit(t, http.MethodPut, base+"/api/v1/profiles/"+profileID+"/name", credential, nameBody(t, name))
}

// wantProfile fails unless the answer has the status given and holds exactly one
// profile: its id as a list gives it, the name as kept, and whether it is the
// profile of the device that asked.
func wantProfile(t *testing.T, label string, answer reply, status int, name string, current bool) profileEntry {
	t.Helper()
	if answer.status != status {
		t.Fatalf("%s: status %d, want %d: %s", label, answer.status, status, answer.body)
	}
	object := answer.object(t)
	id, idOK := object["id"].(string)
	kept, nameOK := object["name"].(string)
	isCurrent, currentOK := object["current"].(bool)
	_, limitedOK := object["limited"].(bool)
	_, protectedOK := object["protected"].(bool)
	_, pinRequiredOK := object["pinRequired"].(bool)
	if len(object) != 6 || !idOK || !nameOK || !currentOK || !limitedOK || !protectedOK || !pinRequiredOK || !uuidShape.MatchString(id) || id != strings.ToLower(id) {
		t.Fatalf("%s: the answer is not exactly {id: lower-case uuid, name: string, current: bool, limited: bool, protected: bool, pinRequired: bool}: %s", label, answer.body)
	}
	if kept != name || isCurrent != current {
		t.Fatalf("%s: the answer names %q with current %t, want %q and %t: %s", label, kept, isCurrent, name, current, answer.body)
	}
	return profileEntry{id: id, name: kept, current: isCurrent}
}

// wantProfileNames fails unless the list holds exactly these names, oldest first.
func wantProfileNames(t *testing.T, label string, profiles []profileEntry, names ...string) {
	t.Helper()
	listed := make([]string, 0, len(profiles))
	for _, profile := range profiles {
		listed = append(listed, profile.name)
	}
	if !slices.Equal(listed, names) {
		t.Fatalf("%s: the list holds %q, want %q", label, listed, names)
	}
}

// keepPlace gives a profile a place in a title, as watching does.
func keepPlace(t *testing.T, deploy *deployment, profileID string) {
	t.Helper()
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(),
		`INSERT INTO places (profile_id, title_id, position_ms) VALUES ($1::uuid, gen_random_uuid(), 3120000)`, profileID); err != nil {
		t.Fatalf("keeping a place for profile %s: %v", profileID, err)
	}
}

// rowsKeptFor counts what the tables that hold a person's state keep for the profile.
func rowsKeptFor(t *testing.T, deploy *deployment, profileID string) int {
	t.Helper()
	total := 0
	for _, table := range []string{"devices", "places", "playbacks", "profile_track_picks"} {
		total += deploy.count(fmt.Sprintf("select count(*)::text from %s where profile_id = '%s'::uuid", table, profileID))
	}
	return total
}

// Any device of an account adds a person to it. The person is listed beside the
// others, starts with none of their state, and the device that added them stays on
// its own profile until it selects one, which it can do for either.
func TestAnyDeviceOfAnAccountAddsAPersonAndStaysOnItsOwnProfile(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	otherBase, _ := deploy.replica()
	phone := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	tablet := signInNamed(t, provider, base, "household", "Ada", "apple-mobile")
	neighbour := signInNamed(t, provider, base, "neighbour", "Neighbour", "android-mobile")
	first := currentProfileScope(t, deploy, phone)
	picksPath := base + "/api/v1/titles/5eb97db7-0e14-4f7e-a883-38f7173f875f/track-picks"
	setProfilePreferences(t, base, phone, "fr")
	kept := map[string]any{"audioTrackId": "audio.1", "subtitleTrackId": "subtitle.0"}
	wantPicks(t, "the first person's picks", send(t, appClient, http.MethodPut, picksPath, bearer(phone), kept), kept)
	keepPlace(t, deploy, first)

	answer := addProfile(t, otherBase, tablet, "  Kids \t")
	added := wantProfile(t, "adding a person", answer.reply, http.StatusCreated, "Kids", false)
	wantUncached(t, "adding a person", answer)
	wantNoCookies(t, "adding a person", answer)

	for label, credential := range map[string]string{"the device that added them": tablet, "the other device": phone} {
		listed := listProfilesAt(t, base, credential)
		wantProfileNames(t, label, listed, "Ada", "Kids")
		wantProfileNamed(t, label, listed, added.id, "Kids")
		wantOnlyCurrentProfile(t, label, listed, first)
	}
	if got := currentProfileScope(t, deploy, tablet); got != first {
		t.Fatalf("the device that added a person is on profile %s, want it left on %s", got, first)
	}
	wantProfileNames(t, "another account's list", listProfilesAt(t, base, neighbour), "Neighbour")
	// Names are each account's own: the neighbour may have a Kids too.
	wantProfile(t, "another account adding the same name", addProfile(t, base, neighbour, "kids").reply, http.StatusCreated, "kids", false)
	if got := rowsKeptFor(t, deploy, added.id); got != 0 {
		t.Fatalf("the new person has %d rows of state, want none", got)
	}

	// Selecting them is the device's own step, and brings none of the first person's state.
	if picked := selectProfileAt(t, base, tablet, added.id); picked.status != http.StatusNoContent {
		t.Fatalf("selecting the new person: status %d, want 204: %s", picked.status, picked.body)
	}
	wantPreferences(t, "the new person's preferences", send(t, appClient, http.MethodGet, base+"/api/v1/preferences/languages", bearer(tablet), nil),
		map[string]any{"audioMode": "original", "preferredAudioLanguage": nil, "subtitleMode": "off", "preferredSubtitleLanguage": nil})
	wantPicks(t, "the new person's picks", send(t, appClient, http.MethodGet, picksPath, bearer(tablet), nil),
		map[string]any{"audioTrackId": nil, "subtitleTrackId": nil})
	wantProfilePreferences(t, "the first person's preferences on the other device", base, phone, "fra")
	if picked := selectProfileAt(t, base, tablet, first); picked.status != http.StatusNoContent {
		t.Fatalf("selecting the first person again: status %d, want 204: %s", picked.status, picked.body)
	}
	wantProfilePreferences(t, "the first person's preferences after the tablet came back", base, tablet, "fra")
	wantPicks(t, "the first person's picks after the tablet came back", send(t, appClient, http.MethodGet, picksPath, bearer(tablet), nil), kept)
}

// Any device of an account renames any of its people: the name is kept as the list
// shows it, a name may change only its capitals, and a full account renames as
// freely as any other.
func TestAnyDeviceOfAnAccountRenamesAPerson(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	otherBase, _ := deploy.replica()
	phone := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	tablet := signInNamed(t, provider, base, "household", "Ada", "apple-mobile")
	accountID := deploy.accountOf("household")["id"]
	first := currentProfileScope(t, deploy, phone)
	guest := insertProfile(t, deploy, accountID, "Guest")

	// The device's own profile answers as current; another profile does not.
	own := renameProfile(t, otherBase, phone, first, " Ada Lovelace ")
	wantProfile(t, "renaming the device's own profile", own.reply, http.StatusOK, "Ada Lovelace", true)
	wantUncached(t, "renaming the device's own profile", own)
	wantNoCookies(t, "renaming the device's own profile", own)
	wantProfile(t, "renaming another profile", renameProfile(t, otherBase, tablet, guest, "Visitor").reply, http.StatusOK, "Visitor", false)
	wantProfileNames(t, "the list after both renames", listProfilesAt(t, base, phone), "Ada Lovelace", "Visitor")
	wantOnlyCurrentProfile(t, "the list after both renames", listProfilesAt(t, base, tablet), first)

	// Its own name in other capitals is no clash, by the id in either case, and the
	// answer gives the id as a list does.
	wantProfile(t, "the new capitals", renameProfile(t, base, phone, guest, "VISITOR").reply, http.StatusOK, "VISITOR", false)
	back := renameProfile(t, base, phone, strings.ToUpper(guest), "visitor")
	if got := wantProfile(t, "the capitals changed back by an id in capitals", back.reply, http.StatusOK, "visitor", false); got.id != guest {
		t.Fatalf("renaming by %s answers profile %s, want %s", strings.ToUpper(guest), got.id, guest)
	}
	wantProfile(t, "the same name again", renameProfile(t, base, phone, guest, "visitor").reply, http.StatusOK, "visitor", false)

	// A name over the limit is cut as every account name is, and the answer gives what was kept.
	long := strings.Repeat("\U000000e9", longestProfileName)
	wantProfile(t, "a name over the limit", renameProfile(t, base, phone, guest, long+"zzz").reply, http.StatusOK, long, false)
	wantProfileNames(t, "the list after the long name", listProfilesAt(t, base, phone), "Ada Lovelace", long)

	// An account at its limit, or past it after the operator lowered it, still renames.
	for index := 2; index < defaultProfileLimit; index++ {
		insertProfile(t, deploy, accountID, fmt.Sprintf("Person %d", index))
	}
	wantProfile(t, "renaming at the limit", renameProfile(t, base, phone, guest, "Visitor").reply, http.StatusOK, "Visitor", false)
	insertProfile(t, deploy, accountID, "One too many")
	wantProfile(t, "renaming past the limit", renameProfile(t, base, phone, guest, "Guest").reply, http.StatusOK, "Guest", false)
}

// An account holds as many people as its limit says, the first included, and
// the addition past it is refused whatever the name.
func TestAddingAPersonStopsAtTheLimitOfPeople(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "full-house", "Ada", "android-mobile")
	neighbour := signInNamed(t, provider, base, "neighbour", "Neighbour", "android-mobile")

	for index := 2; index <= defaultProfileLimit; index++ {
		name := fmt.Sprintf("Person %d", index)
		wantProfile(t, "adding "+name, addProfile(t, base, credential, name).reply, http.StatusCreated, name, false)
	}
	for _, name := range []string{"Person 11", "person 2"} {
		answer := addProfile(t, base, credential, name)
		wantRefusal(t, "adding "+name+" to a full account", answer.reply, http.StatusConflict, "too-many-people", "ask-operator")
		wantUncached(t, "adding "+name+" to a full account", answer)
	}
	if got := len(listProfilesAt(t, base, credential)); got != defaultProfileLimit {
		t.Fatalf("the full account lists %d people, want %d", got, defaultProfileLimit)
	}
	// An account past the limit, as one is once the operator lowers it, adds no one either.
	insertProfile(t, deploy, deploy.accountOf("full-house")["id"], "One too many")
	answer := addProfile(t, base, credential, "Latecomer")
	wantRefusal(t, "adding to an account past the limit", answer.reply, http.StatusConflict, "too-many-people", "ask-operator")
	// The limit is each account's own: a full account leaves the neighbour's room alone.
	wantProfile(t, "another account adding to its own room", addProfile(t, base, neighbour, "Person 2").reply, http.StatusCreated, "Person 2", false)
}

// A name another person of the account has, in any capitals and with spaces around
// it, is refused for an addition and for a rename, and nothing changes.
func TestAPersonCannotTakeANameAnotherPersonOfTheAccountHas(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	accountID := deploy.accountOf("household")["id"]
	guest := insertProfile(t, deploy, accountID, "Guest")
	insertProfile(t, deploy, accountID, "Zo\U000000eb")

	for _, name := range []string{"Ada", "ADA", "  ada  ", "ZO\U000000cb", "guest"} {
		answer := addProfile(t, base, credential, name)
		wantRefusal(t, "adding "+name, answer.reply, http.StatusConflict, "name-taken", "reload")
		wantUncached(t, "adding "+name, answer)
	}
	// The guest's own name is no clash for the guest, so it is left out here.
	for _, name := range []string{"Ada", "ADA", "  ada  ", "ZO\U000000cb"} {
		answer := renameProfile(t, base, credential, guest, name)
		wantRefusal(t, "renaming a person to "+name, answer.reply, http.StatusConflict, "name-taken", "reload")
		wantUncached(t, "renaming a person to "+name, answer)
	}
	wantProfileNames(t, "the list after the refusals", listProfilesAt(t, base, credential), "Ada", "Guest", "Zo\U000000eb")
}

// A request with no usable name is refused whole: a body without a name is a
// request the app got wrong, and a name that is nothing once cleaned is a name
// the person must change. Nothing is added or renamed.
func TestAddingOrRenamingAPersonWithoutAUsableNameIsRefused(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	accountID := deploy.accountOf("household")["id"]
	guest := insertProfile(t, deploy, accountID, "Guest")

	bodies := []struct{ label, body string }{
		{"no body", ``},
		{"a body that is not JSON", `{"name":`},
		{"an object without a name", `{}`},
		{"a null name", `{"name":null}`},
		{"a number for the name", `{"name":5}`},
		{"a list for the name", `{"name":["Kids"]}`},
	}
	names := []struct{ label, name string }{
		{"an empty name", ""},
		{"spaces only", "   "},
		{"tabs and newlines only", "\t\n\r"},
		{"control characters only", "\x00\x07\x1b"},
		{"invisible characters only", "\U0000200b\U00002060\U0000feff\U000000ad"},
		{"spaces of other scripts only", "\U000000a0\U00003000"},
	}
	for _, operation := range []struct{ label, method, path string }{
		{"adding", http.MethodPost, "/api/v1/profiles"},
		{"renaming", http.MethodPut, "/api/v1/profiles/" + guest + "/name"},
	} {
		for _, row := range bodies {
			answer := sendProfileEdit(t, operation.method, base+operation.path, credential, row.body)
			wantRefusal(t, operation.label+" with "+row.label, answer.reply, http.StatusBadRequest, "invalid-request", "update-app")
			wantUncached(t, operation.label+" with "+row.label, answer)
		}
		for _, row := range names {
			answer := sendProfileEdit(t, operation.method, base+operation.path, credential, nameBody(t, row.name))
			wantRefusal(t, operation.label+" with "+row.label, answer.reply, http.StatusBadRequest, "name-not-valid", "update-app")
			wantUncached(t, operation.label+" with "+row.label, answer)
		}
	}
	wantProfileNames(t, "the list after the refusals", listProfilesAt(t, base, credential), "Ada", "Guest")
}

// A rename of a profile that is unknown, malformed, or another account's gets one
// answer, whichever it is and whatever the name: nothing tells whether a profile
// exists on another account, and nothing of it changes.
func TestRenamingAProfileOutsideTheAccountRefusesIdenticallyAndChangesNothing(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	credential := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	neighbour := signInNamed(t, provider, base, "neighbour", "Neighbour", "android-mobile")
	accountID := deploy.accountOf("household")["id"]
	neighbourAccountID := deploy.accountOf("neighbour")["id"]
	guest := insertProfile(t, deploy, accountID, "Guest")
	theirs := currentProfileScope(t, deploy, neighbour)
	theirGuest := insertProfile(t, deploy, neighbourAccountID, "Their Guest")
	gone := insertProfile(t, deploy, accountID, "Gone")
	wantRemoved(t, "removing a person so that renaming them can be refused", removeProfile(t, base, credential, gone))

	var firstBody []byte
	var firstHeaders string
	for _, row := range []struct{ label, id, name string }{
		{"another account's profile", theirs, "Renamed"},
		{"another account's other profile", theirGuest, "Renamed"},
		{"another account's profile in capitals", strings.ToUpper(theirs), "Renamed"},
		{"another account's profile to the name it has", theirs, "Neighbour"},
		{"another account's profile to a name of this account", theirs, "Ada"},
		{"a removed person of this account", gone, "Renamed"},
		{"a removed person of this account in capitals", strings.ToUpper(gone), "Renamed"},
		{"a removed person of this account to a name of this account", gone, "Ada"},
		{"an unknown profile", unknownProfileID, "Renamed"},
		{"an unknown profile to a name of this account", unknownProfileID, "Ada"},
		{"a malformed id", "not-a-uuid", "Renamed"},
		{"an id with a quote in it", url.PathEscape("' OR 1=1--"), "Renamed"},
	} {
		answer := renameProfile(t, base, credential, row.id, row.name)
		wantRefusal(t, row.label, answer.reply, http.StatusForbidden, "not-allowed", "reload")
		wantUncached(t, row.label, answer)
		wantNoCookies(t, row.label, answer)
		wantNoProfileSecrets(t, row.label, answer.reply, theirs, theirGuest, "Neighbour", "Their Guest", gone, "Gone", accountID, neighbourAccountID)
		headers := refusalHeaders(answer.header)
		if firstBody == nil {
			firstBody, firstHeaders = append([]byte(nil), answer.body...), headers
		} else if string(answer.body) != string(firstBody) || headers != firstHeaders {
			t.Fatalf("%s: the refusal differs from the first one:\n%s\n%s\nwant:\n%s\n%s", row.label, headers, answer.body, firstHeaders, firstBody)
		}
	}
	// A name no profile could have is refused the same way for a profile of this account
	// and of another: the answer to a bad name tells nothing about the profile.
	for _, id := range []string{guest, theirs, unknownProfileID} {
		wantRefusal(t, "a bad name for "+id, renameProfile(t, base, credential, id, "  ").reply, http.StatusBadRequest, "name-not-valid", "update-app")
	}
	wantProfileNames(t, "this account's list after the refusals", listProfilesAt(t, base, credential), "Ada", "Guest")
	wantProfileNames(t, "the other account's list after the refusals", listProfilesAt(t, base, neighbour), "Neighbour", "Their Guest")
}

// A device that is not signed in adds and renames nothing: no credential, a made-up
// one, or one whose device signed out.
func TestAddingOrRenamingAPersonNeedsASignedInDevice(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	phone := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	tablet := signInNamed(t, provider, base, "household", "Ada", "apple-mobile")
	accountID := deploy.accountOf("household")["id"]
	guest := insertProfile(t, deploy, accountID, "Guest")
	if out := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(phone), nil); out.status != http.StatusNoContent {
		t.Fatalf("signing the phone out: status %d, want 204: %s", out.status, out.body)
	}

	for _, row := range []struct{ label, credential string }{
		{"no credential", ""},
		{"a made-up credential", randomToken(t, 32)},
		{"the credential of a device that signed out", phone},
	} {
		wantRefusal(t, "adding with "+row.label, addProfile(t, base, row.credential, "Kids").reply, http.StatusUnauthorized, "not-signed-in", "sign-in")
		wantRefusal(t, "renaming with "+row.label, renameProfile(t, base, row.credential, guest, "Visitor").reply, http.StatusUnauthorized, "not-signed-in", "sign-in")
	}
	wantProfileNames(t, "the list after the refusals", listProfilesAt(t, base, tablet), "Ada", "Guest")
}

// A web session adds and renames the people of its own account on the page key and
// origin every web request needs, and leaves its own profile and every other
// device's as they were.
func TestAWebSessionAddsAndRenamesPeopleOnItsOwnAccount(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab, _ := web.signIn(visitor, "web-household", "Chrome on Linux")
	phone := web.phone("web-household")
	first := currentProfileScope(t, web.deploy, phone)
	editing := func(method, key string) http.Header {
		header := visitor.sameOrigin(method, key)
		header.Set("Content-Type", "application/json")
		return header
	}

	added := webSend(t, visitor.client, http.MethodPost, web.base+"/api/v1/profiles", editing(http.MethodPost, tab.key), []byte(nameBody(t, "Web Kids")))
	kids := wantProfile(t, "the web session adding a person", added.reply, http.StatusCreated, "Web Kids", false)
	wantUncached(t, "the web session adding a person", added)
	renamed := webSend(t, visitor.client, http.MethodPut, web.base+"/api/v1/profiles/"+kids.id+"/name", editing(http.MethodPut, tab.key), []byte(nameBody(t, "Web Teens")))
	wantProfile(t, "the web session renaming them", renamed.reply, http.StatusOK, "Web Teens", false)
	wantUncached(t, "the web session renaming them", renamed)
	wantProfileNamed(t, "the phone's list", listProfilesAt(t, web.base, phone), kids.id, "Web Teens")
	wantOnlyCurrentProfile(t, "the phone's list", listProfilesAt(t, web.base, phone), first)
	wantOnlyCurrentProfile(t, "the web session's list", profilesIn(t, tab.request(http.MethodGet, "/api/v1/profiles").reply), first)

	foreign := editing(http.MethodPost, tab.key)
	foreign.Set("Sec-Fetch-Site", "cross-site")
	foreign.Set("Origin", "https://elsewhere.test")
	for _, row := range []struct {
		label, method, path string
		header              http.Header
		status              int
		reason, action      string
	}{
		{"adding from another origin", http.MethodPost, "/api/v1/profiles", foreign, http.StatusForbidden, "wrong-origin", "ask-operator"},
		{"renaming from another origin", http.MethodPut, "/api/v1/profiles/" + kids.id + "/name", foreign, http.StatusForbidden, "wrong-origin", "ask-operator"},
		{"adding without the page key", http.MethodPost, "/api/v1/profiles", editing(http.MethodPost, ""), http.StatusUnauthorized, "not-signed-in", "sign-in"},
		{"renaming with another page key", http.MethodPut, "/api/v1/profiles/" + kids.id + "/name", editing(http.MethodPut, randomToken(t, 32)), http.StatusUnauthorized, "not-signed-in", "sign-in"},
	} {
		answer := webSend(t, visitor.client, row.method, web.base+row.path, row.header, []byte(nameBody(t, "Elsewhere")))
		wantRefusal(t, row.label, answer.reply, row.status, row.reason, row.action)
		wantUncached(t, row.label, answer)
	}
	listed := profilesIn(t, tab.request(http.MethodGet, "/api/v1/profiles").reply)
	if len(listed) != 2 {
		t.Fatalf("the web session lists %d people after the refused requests, want 2: %v", len(listed), listed)
	}
	wantProfileNamed(t, "the web session's list after the refused requests", listed, kids.id, "Web Teens")
}

// The limit an operator sets is the most people an account may have, the first
// included, and it never stops a rename. The server here is the real binary, so
// the setting is read from the configuration and reaches the account's checks.
func TestTheOperatorsLimitIsTheMostPeopleAnAccountMayHave(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	deploy.lines = append(deploy.lines, "people.profileLimit = 2")
	deploy.config = servertest.ConfigFile(t, deploy.lines)
	_, base := deploy.public.Serve(t, deploy.env, deploy.config)
	credential := signInNamed(t, provider, base, "small-house", "Ada", "android-mobile")

	second := wantProfile(t, "adding the second person", addProfile(t, base, credential, "Second").reply, http.StatusCreated, "Second", false)
	third := addProfile(t, base, credential, "Third")
	wantRefusal(t, "adding a third person", third.reply, http.StatusConflict, "too-many-people", "ask-operator")
	wantProfile(t, "renaming at the limit", renameProfile(t, base, credential, second.id, "Renamed").reply, http.StatusOK, "Renamed", false)
	wantProfileNames(t, "the list after the refusal", listProfilesAt(t, base, credential), "Ada", "Renamed")
}
