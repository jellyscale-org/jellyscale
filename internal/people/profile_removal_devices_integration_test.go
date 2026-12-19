//go:build integration

package people_test

import (
	"fmt"
	"net/http"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// webDeviceProfile is the profile the database holds for the account's web sign-in.
func webDeviceProfile(t *testing.T, deploy *deployment, accountID string) string {
	t.Helper()
	return deploy.row(fmt.Sprintf("select profile_id::text from devices where account_id = '%s'::uuid and app = 'web'", accountID))
}

// wantDevicesOn fails unless each device is on the person given, as the database
// holds it and as the device's own list shows it.
func wantDevicesOn(t *testing.T, label string, deploy *deployment, base string, on map[string]string) {
	t.Helper()
	for credential, person := range on {
		if got := currentProfileScope(t, deploy, credential); got != person {
			t.Fatalf("%s: a device is on profile %s in the database, want %s", label, got, person)
		}
		wantOnlyCurrentProfile(t, label, listProfilesAt(t, base, credential), person)
	}
}

// Devices on a person who is removed fall back to the earliest person the account
// still lists, in the removal itself, whichever device removes them and whichever
// person that is. Devices on anyone else, and another account's, stay where they are.
func TestDevicesOnARemovedPersonFallBackToTheEarliestRemainingPerson(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	phone := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	tablet := signInNamed(t, provider, base, "household", "Ada", "apple-mobile")
	laptop := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	neighbour := signInNamed(t, provider, base, "neighbour", "Neighbour", "android-mobile")
	accountID := deploy.accountOf("household")["id"]
	first := currentProfileScope(t, deploy, phone)
	second := insertProfile(t, deploy, accountID, "Second")
	third := insertProfile(t, deploy, accountID, "Third")
	fourth := insertProfile(t, deploy, accountID, "Fourth")
	theirs := currentProfileScope(t, deploy, neighbour)
	for credential, person := range map[string]string{tablet: third, laptop: fourth} {
		if picked := selectProfileAt(t, base, credential, person); picked.status != http.StatusNoContent {
			t.Fatalf("selecting profile %s: status %d, want 204: %s", person, picked.status, picked.body)
		}
	}

	wantRemoved(t, "removing the third person", removeProfile(t, base, phone, third))
	wantDevicesOn(t, "after the third person was removed", deploy, base,
		map[string]string{phone: first, tablet: first, laptop: fourth, neighbour: theirs})

	// The device that removes the first person may be on them, and the earliest left is the second.
	wantRemoved(t, "the phone removing its own person", removeProfile(t, base, phone, first))
	wantDevicesOn(t, "after the first person was removed", deploy, base,
		map[string]string{phone: second, tablet: second, laptop: fourth, neighbour: theirs})

	wantRemoved(t, "the tablet removing the fourth person", removeProfile(t, base, tablet, fourth))
	wantDevicesOn(t, "after the fourth person was removed", deploy, base,
		map[string]string{phone: second, tablet: second, laptop: second, neighbour: theirs})
}

// A device the database still has on a removed person acts as the earliest person
// the account lists, as one does when a replica of an earlier release selected them
// or the release was rolled back: its list shows that person as current, its
// preferences are theirs, what it writes lands on them, renaming them answers that
// they are the one it acts as, and it cannot select the removed person again.
func TestADeviceStillOnARemovedPersonActsAsTheEarliestRemainingPerson(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	phone := signInNamed(t, provider, base, "household", "Ada", "android-mobile")
	tablet := signInNamed(t, provider, base, "household", "Ada", "apple-mobile")
	accountID := deploy.accountOf("household")["id"]
	first := currentProfileScope(t, deploy, phone)
	guest := insertProfile(t, deploy, accountID, "Guest")
	setProfilePreferences(t, base, phone, "fr")
	if picked := selectProfileAt(t, base, tablet, guest); picked.status != http.StatusNoContent {
		t.Fatalf("selecting the guest: status %d, want 204: %s", picked.status, picked.body)
	}
	setProfilePreferences(t, base, tablet, "de")
	servertest.RunSQL(t, deploy.db.Name, `UPDATE profiles SET hidden_at = now() WHERE id = $1::uuid`, guest)
	if got := currentProfileScope(t, deploy, tablet); got != guest {
		t.Fatalf("the tablet is on profile %s in the database, want it left on the removed guest %s", got, guest)
	}

	listed := listProfilesAt(t, base, tablet)
	wantProfileNames(t, "the tablet's list", listed, "Ada")
	wantOnlyCurrentProfile(t, "the tablet's list", listed, first)
	wantProfilePreferences(t, "the tablet's preferences", base, tablet, "fra")
	setProfilePreferences(t, base, tablet, "es")
	wantProfilePreferences(t, "the phone's preferences after the tablet wrote", base, phone, "spa")
	if got := deploy.row(fmt.Sprintf("select preferred_audio_language from profiles where id = '%s'::uuid", guest)); got != "deu" {
		t.Fatalf("the removed guest's language is %q after the tablet wrote, want it left as %q", got, "deu")
	}
	wantRefusal(t, "selecting the removed guest", selectProfileAt(t, base, tablet, guest), http.StatusBadRequest, "invalid-request", "update-app")
	wantProfile(t, "the tablet renaming the person it acts as", renameProfile(t, base, tablet, first, "Parents").reply, http.StatusOK, "Parents", true)
}

// A web session the database still has on a removed person acts as the earliest
// person the account lists, as a native device does.
func TestAWebSessionStillOnARemovedPersonActsAsTheEarliestRemainingPerson(t *testing.T) {
	web := newWebServer(t)
	visitor := web.browser()
	tab, _ := web.signIn(visitor, "web-household", "Chrome on Linux")
	phone := web.phone("web-household")
	accountID := web.deploy.accountOf("web-household")["id"]
	first := currentProfileScope(t, web.deploy, phone)
	namePerson(t, web.deploy, first, "Ada")
	guest := insertProfile(t, web.deploy, accountID, "Guest")
	header := visitor.sameOrigin(http.MethodPut, tab.key)
	header.Set("Content-Type", "application/json")
	selected := webSend(t, visitor.client, http.MethodPut, web.base+"/api/v1/profiles/selected", header, []byte(fmt.Sprintf(`{"profileId":%q}`, guest)))
	if selected.status != http.StatusNoContent {
		t.Fatalf("the web session selecting the guest: status %d, want 204: %s", selected.status, selected.body)
	}
	servertest.RunSQL(t, web.deploy.db.Name,
		`UPDATE profiles SET audio_mode = 'preferred', preferred_audio_language = 'deu', hidden_at = now() WHERE id = $1::uuid`, guest)
	if got := webDeviceProfile(t, web.deploy, accountID); got != guest {
		t.Fatalf("the web session is on profile %s in the database, want it left on the removed guest %s", got, guest)
	}

	listed := profilesIn(t, tab.request(http.MethodGet, "/api/v1/profiles").reply)
	wantProfileNames(t, "the web session's list", listed, "Ada")
	wantOnlyCurrentProfile(t, "the web session's list", listed, first)
	wantPreferences(t, "the web session's preferences", tab.request(http.MethodGet, "/api/v1/preferences/languages").reply,
		map[string]any{"audioMode": "original", "preferredAudioLanguage": nil, "subtitleMode": "off", "preferredSubtitleLanguage": nil})
}

// A device that signs in after the first person was removed starts on the earliest
// person left, as a phone and as a browser do.
func TestANewSignInStartsOnTheEarliestRemainingPerson(t *testing.T) {
	web := newWebServer(t)
	provider := web.issuer.fakeProvider
	phone := signInNamed(t, provider, web.base, "household", "Ada", "android-mobile")
	accountID := web.deploy.accountOf("household")["id"]
	first := currentProfileScope(t, web.deploy, phone)
	second := insertProfile(t, web.deploy, accountID, "Second")
	insertProfile(t, web.deploy, accountID, "Third")
	wantRemoved(t, "removing the first person", removeProfile(t, web.base, phone, first))

	fresh := signInNamed(t, provider, web.base, "household", "Ada", "apple-mobile")
	wantDevicesOn(t, "a phone that signed in after the removal", web.deploy, web.base, map[string]string{fresh: second})
	wantProfileNames(t, "the phone's list", listProfilesAt(t, web.base, fresh), "Second", "Third")

	visitor := web.browser()
	tab, _ := web.signIn(visitor, "household", "Chrome on Linux")
	if got := webDeviceProfile(t, web.deploy, accountID); got != second {
		t.Fatalf("a browser that signed in after the removal is on profile %s in the database, want %s", got, second)
	}
	wantOnlyCurrentProfile(t, "the browser's list", profilesIn(t, tab.request(http.MethodGet, "/api/v1/profiles").reply), second)
}

// A TV a phone approved starts on the earliest person left when the person the
// phone was on is removed before the TV finishes its sign-in.
func TestATVApprovedBeforeItsPersonWasRemovedStartsOnTheEarliestRemainingPerson(t *testing.T) {
	web := newWebServer(t)
	phone := signInNamed(t, web.issuer.fakeProvider, web.base, "tv-household", "Ada", "android-mobile")
	accountID := web.deploy.accountOf("tv-household")["id"]
	first := currentProfileScope(t, web.deploy, phone)
	insertProfile(t, web.deploy, accountID, "Second")
	third := insertProfile(t, web.deploy, accountID, "Third")
	if picked := selectProfileAt(t, web.base, phone, third); picked.status != http.StatusNoContent {
		t.Fatalf("the phone selecting the third person: status %d, want 204: %s", picked.status, picked.body)
	}
	tv := newTV(t, web.base)
	tv.start("Living Room")
	if found := findTV(t, web.base, phone, tv.code); found.status != http.StatusOK {
		t.Fatalf("a phone finding a waiting code: status %d, want 200: %s", found.status, found.body)
	}
	if done := approveTV(t, web.base, phone, tv.code); done.status != http.StatusNoContent {
		t.Fatalf("a phone approving a waiting code: status %d, want 204: %s", done.status, done.body)
	}
	wantRemoved(t, "removing the person the TV was approved for", removeProfile(t, web.base, phone, third))

	tvCredential := tv.signedIn("a TV approved for a person who was removed")
	wantDevicesOn(t, "the TV that finished after the removal", web.deploy, web.base, map[string]string{tvCredential: first, phone: first})
	wantProfileNames(t, "the TV's list", listProfilesAt(t, web.base, tvCredential), "Ada", "Second")
}
