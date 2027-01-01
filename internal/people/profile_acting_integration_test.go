//go:build integration

package people_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"jellyscale/internal/dbtest"
	"jellyscale/internal/people"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// A request reads who its device is, and acts a moment later. A removal, a purge
// or a selection can come between the two, so what a request keeps, reads or
// lists as the device's own is for the person its device is on when it acts, not
// the one it read.

const (
	// keptTitle is a title both people of a check keep a track pick for.
	keptTitle = "5eb97db7-0e14-4f7e-a883-38f7173f875f"
	// freshTitle is one neither keeps a pick for.
	freshTitle = "6c1f2f0e-8f55-4c3e-9c43-1b9f3d4f7a10"
)

// peopleService is the people service on the deployment's database, for a check
// that reads who a device is and acts on it later, as one request does.
func (deploy *deployment) peopleService() *people.Service {
	deploy.t.Helper()
	address, err := url.Parse(testenv.DatabaseURL(deploy.t))
	if err != nil {
		deploy.t.Fatal(err)
	}
	address.Path = "/" + deploy.db.Name
	pool, err := dbtest.OpenDSN(context.Background(), address.String())
	if err != nil {
		deploy.t.Fatalf("opening the deployment's database: %v", err)
	}
	deploy.t.Cleanup(pool.Close)
	service, err := people.New(pool, people.Settings{SealKey: make([]byte, 32)})
	if err != nil {
		deploy.t.Fatal(err)
	}
	return service
}

// languageKept is the audio language a person keeps, "-" when they keep none,
// and "" when they are not stored.
func languageKept(deploy *deployment, profileID string) string {
	deploy.t.Helper()
	return strings.Join(deploy.texts(fmt.Sprintf(
		"select coalesce(preferred_audio_language, '-') from profiles where id = '%s'::uuid", profileID)), ",")
}

// pickKept is the audio track a person kept for a title, "-" when they kept none
// for the audio, and "" when they kept no pick.
func pickKept(deploy *deployment, profileID, titleID string) string {
	deploy.t.Helper()
	return strings.Join(deploy.texts(fmt.Sprintf(
		"select coalesce(audio_track_id, '-') from profile_track_picks where profile_id = '%s'::uuid and title_id = '%s'::uuid",
		profileID, titleID)), ",")
}

func orNone(text *string) string {
	if text == nil {
		return ""
	}
	return *text
}

// The languages, the track picks and the list of people of a request that read its
// viewer before the person was removed, purged or replaced by a selection are for
// the person the device is on after it: never failing for a person who is gone,
// never touching one the device has left, and marking one person as the device's own.
func TestARequestReadAsOnePersonActsAsThePersonItsDeviceIsOnWhenItRuns(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	service := deploy.peopleService()
	ctx := context.Background()
	languages := map[string]string{"Ada": "eng", "Guest": "deu"}

	for _, change := range []struct {
		name           string
		readAs, actsAs string // Ada, the first person, or Guest, the second.
		leftIsGone     bool
		happen         func(credential, guest string)
	}{
		{"removed", "Guest", "Ada", false, func(credential, guest string) {
			wantRemoved(t, "removing the person the device is on", removeProfile(t, base, credential, guest))
		}},
		{"purged", "Guest", "Ada", true, func(credential, guest string) {
			wantRemoved(t, "removing the person the device is on", removeProfile(t, base, credential, guest))
			purgePerson(t, deploy, guest)
		}},
		{"selected", "Ada", "Guest", false, func(credential, guest string) {
			if picked := selectProfileAt(t, base, credential, guest); picked.status != http.StatusNoContent {
				t.Fatalf("selecting the second person: status %d, want 204: %s", picked.status, picked.body)
			}
		}},
	} {
		subject := "acts-as-" + change.name
		credential := signInNamed(t, provider, base, subject, "Ada", "android-mobile")
		accountID := deploy.accountOf(subject)["id"]
		ids := map[string]string{"Ada": currentProfileScope(t, deploy, credential)}
		ids["Guest"] = insertProfile(t, deploy, accountID, "Guest")
		for name, id := range ids {
			servertest.RunSQL(t, deploy.db.Name,
				`UPDATE profiles SET audio_mode = 'preferred', preferred_audio_language = $2 WHERE id = $1::uuid`, id, languages[name])
			servertest.RunSQL(t, deploy.db.Name,
				`INSERT INTO profile_track_picks (profile_id, title_id, audio_track_id) VALUES ($1::uuid, $2::uuid, $3)`, id, keptTitle, name+"-audio")
		}
		if change.readAs == "Guest" {
			if picked := selectProfileAt(t, base, credential, ids["Guest"]); picked.status != http.StatusNoContent {
				t.Fatalf("%s: selecting the second person: status %d, want 204: %s", change.name, picked.status, picked.body)
			}
		}
		viewer, err := service.ViewerOf(ctx, credential)
		if err != nil || viewer.ProfileID != ids[change.readAs] {
			t.Fatalf("%s: the device was read as %q (error %v), want %s", change.name, viewer.ProfileID, err, ids[change.readAs])
		}
		change.happen(credential, ids["Guest"])
		now, left := ids[change.actsAs], ids[change.readAs]

		listed, err := service.Profiles(ctx, viewer)
		if err != nil {
			t.Errorf("%s: listing the people: %v", change.name, err)
		}
		var own []string
		for _, person := range listed {
			if person.Current {
				own = append(own, person.ID)
			}
		}
		if len(own) != 1 || own[0] != now {
			t.Errorf("%s: the people listed as the device's own are %v, want only the person it is on, %s", change.name, own, now)
		}

		read, err := service.LanguagePreferences(ctx, viewer)
		if err != nil || orNone(read.PreferredAudioLanguage) != languages[change.actsAs] {
			t.Errorf("%s: the languages read are %q (error %v), want those of the person the device is on, %q",
				change.name, orNone(read.PreferredAudioLanguage), err, languages[change.actsAs])
		}
		picks, err := service.TrackPicks(ctx, viewer, keptTitle)
		if err != nil || orNone(picks.AudioTrackID) != change.actsAs+"-audio" {
			t.Errorf("%s: the pick read is %q (error %v), want that of the person the device is on, %q",
				change.name, orNone(picks.AudioTrackID), err, change.actsAs+"-audio")
		}

		wantLeftLanguage, wantLeftPick := languages[change.readAs], change.readAs+"-audio"
		if change.leftIsGone {
			wantLeftLanguage, wantLeftPick = "", ""
		}
		french, audio := "fra", "new-audio"
		if _, err := service.SetLanguagePreferences(ctx, viewer, people.LanguagePreferences{
			AudioMode: people.AudioPreferred, PreferredAudioLanguage: &french, SubtitleMode: people.SubtitlesOff}); err != nil {
			t.Errorf("%s: keeping the languages: %v", change.name, err)
		}
		if got := languageKept(deploy, now); got != "fra" {
			t.Errorf("%s: the person the device is on keeps the language %q, want fra", change.name, got)
		}
		if got := languageKept(deploy, left); got != wantLeftLanguage {
			t.Errorf("%s: the person the device left keeps the language %q, want %q", change.name, got, wantLeftLanguage)
		}

		if _, err := service.SetTrackPicks(ctx, viewer, freshTitle, people.TrackPicks{AudioTrackID: &audio}, false); err != nil {
			t.Errorf("%s: keeping a pick: %v", change.name, err)
		}
		if got := pickKept(deploy, now, freshTitle); got != audio {
			t.Errorf("%s: the person the device is on keeps the pick %q, want %q", change.name, got, audio)
		}
		if got := pickKept(deploy, left, freshTitle); got != "" {
			t.Errorf("%s: the person the device left keeps the pick %q, want none", change.name, got)
		}

		if _, err := service.SetTrackPicks(ctx, viewer, keptTitle, people.TrackPicks{}, false); err != nil {
			t.Errorf("%s: clearing a pick: %v", change.name, err)
		}
		if got := pickKept(deploy, now, keptTitle); got != "" {
			t.Errorf("%s: the person the device is on keeps the pick %q after it was cleared", change.name, got)
		}
		if got := pickKept(deploy, left, keptTitle); got != wantLeftPick {
			t.Errorf("%s: the person the device left keeps the pick %q, want %q", change.name, got, wantLeftPick)
		}
	}
}

// A device that signs out after its request read who it was is refused by every
// call, and nothing is kept for the person it was.
func TestARequestOfADeviceThatSignedOutMeanwhileIsRefused(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	service := deploy.peopleService()
	ctx := context.Background()
	credential := signInNamed(t, provider, base, "signed-out-meanwhile", "Ada", "android-mobile")
	ada := currentProfileScope(t, deploy, credential)
	viewer, err := service.ViewerOf(ctx, credential)
	if err != nil {
		t.Fatal(err)
	}
	if out := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(credential), nil); out.status != http.StatusNoContent {
		t.Fatalf("signing the device out: status %d, want 204: %s", out.status, out.body)
	}

	french, audio := "fra", "audio.1"
	calls := map[string]func() error{
		"listing the people":    func() error { _, err := service.Profiles(ctx, viewer); return err },
		"reading the languages": func() error { _, err := service.LanguagePreferences(ctx, viewer); return err },
		"keeping the languages": func() error {
			_, err := service.SetLanguagePreferences(ctx, viewer, people.LanguagePreferences{
				AudioMode: people.AudioPreferred, PreferredAudioLanguage: &french, SubtitleMode: people.SubtitlesOff})
			return err
		},
		"reading a pick": func() error { _, err := service.TrackPicks(ctx, viewer, keptTitle); return err },
		"keeping a pick": func() error {
			_, err := service.SetTrackPicks(ctx, viewer, keptTitle, people.TrackPicks{AudioTrackID: &audio}, false)
			return err
		},
		"clearing a pick": func() error {
			_, err := service.SetTrackPicks(ctx, viewer, keptTitle, people.TrackPicks{}, false)
			return err
		},
	}
	for what, call := range calls {
		if err := call(); !errors.Is(err, people.NotSignedIn) {
			t.Errorf("%s after the device signed out: error %v, want %v", what, err, people.NotSignedIn)
		}
	}
	if got := languageKept(deploy, ada); got != "-" {
		t.Errorf("the person keeps the language %q after the signed-out device kept one, want none", got)
	}
	if got := pickKept(deploy, ada, keptTitle); got != "" {
		t.Errorf("the person keeps the pick %q after the signed-out device kept one, want none", got)
	}
}

// A languages read that is open while the person the device is on is removed and
// purged answers for the person the device is on after, not with a failure.
func TestALanguagesReadOpenDuringAPurgeAnswersForThePersonTheDeviceIsOnThen(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	heldBase, replica := deploy.serveThroughProxy()
	credential := signInNamed(t, provider, base, "read-open-during-a-purge", "Ada", "android-mobile")
	accountID := deploy.accountOf("read-open-during-a-purge")["id"]
	guest := insertProfile(t, deploy, accountID, "Guest")
	setProfilePreferences(t, base, credential, "fr")
	if picked := selectProfileAt(t, base, credential, guest); picked.status != http.StatusNoContent {
		t.Fatalf("selecting the second person: status %d, want 204: %s", picked.status, picked.body)
	}
	setProfilePreferences(t, base, credential, "de")

	held, release := holdStatement(t, replica, "preferred_subtitle_language")
	open := startAnswer(http.MethodGet, heldBase+"/api/v1/preferences/languages", bearer(credential))
	awaitStep(t, "the languages read", held, open)
	wantRemoved(t, "removing the person the device is on", removeProfile(t, base, credential, guest))
	purgePerson(t, deploy, guest)
	release()

	late := <-open
	if late.err != nil {
		t.Fatalf("the open read gave no answer: %v", late.err)
	}
	wantPreferences(t, "the read that was open during the purge", late.answer, map[string]any{
		"audioMode": "preferred", "preferredAudioLanguage": "fra", "subtitleMode": "off", "preferredSubtitleLanguage": nil})
}

// A languages read that is open when its device signs out is answered
// not-signed-in, as any request of a device that is not signed in, not with a
// failure or with the languages of a person the device was on.
func TestALanguagesReadOpenWhenItsDeviceSignsOutIsAnsweredNotSignedIn(t *testing.T) {
	provider := newFakeProvider(t)
	deploy := newFakeDeployment(t, provider)
	base, _ := deploy.serve()
	heldBase, replica := deploy.serveThroughProxy()
	credential := signInNamed(t, provider, base, "read-open-when-signing-out", "Ada", "android-mobile")

	held, release := holdStatement(t, replica, "preferred_subtitle_language")
	open := startAnswer(http.MethodGet, heldBase+"/api/v1/preferences/languages", bearer(credential))
	awaitStep(t, "the languages read", held, open)
	if out := send(t, appClient, http.MethodPost, base+"/api/v1/sign-out", bearer(credential), nil); out.status != http.StatusNoContent {
		t.Fatalf("signing the device out: status %d, want 204: %s", out.status, out.body)
	}
	release()

	late := <-open
	if late.err != nil {
		t.Fatalf("the open read gave no answer: %v", late.err)
	}
	wantRefusal(t, "the read that was open when the device signed out", late.answer, http.StatusUnauthorized, "not-signed-in", "sign-in")
}
