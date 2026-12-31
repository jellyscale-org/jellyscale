//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/finding"
	"jellyscale/internal/people"
	"jellyscale/internal/place"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv"
)

// whoOf is who the api has read for the credential's device: the device, its
// account and the person it acts as now. A Play that arrives holds this, whatever
// the device does before the playback is written.
func whoOf(t *testing.T, deploy *rig, credential string) playbacks.Who {
	t.Helper()
	sum := sha256.Sum256([]byte(credential))
	var who playbacks.Who
	if err := deploy.apiService.Pool.QueryRow(context.Background(),
		`SELECT id::text, account_id::text, profile_id::text FROM devices WHERE credential_hash = $1`, sum[:]).
		Scan(&who.DeviceID, &who.AccountID, &who.ProfileID); err != nil {
		t.Fatalf("the signed-in device: %v", err)
	}
	return who
}

// addPerson adds a person to the account, as the people domain lists them.
func addPerson(t *testing.T, deploy *rig, accountID, name string) string {
	t.Helper()
	var id string
	if err := deploy.apiService.Pool.QueryRow(context.Background(),
		`INSERT INTO profiles (account_id, name) VALUES ($1::uuid, $2) RETURNING id::text`, accountID, name).Scan(&id); err != nil {
		t.Fatalf("adding %s: %v", name, err)
	}
	return id
}

// keepPlace gives the person a place on the title.
func keepPlace(t *testing.T, deploy *rig, profileID, titleID string, positionMs, lengthMs int64) {
	t.Helper()
	ctx := context.Background()
	err := pgx.BeginFunc(ctx, deploy.apiService.Pool, func(tx pgx.Tx) error {
		return place.Record(ctx, tx, place.Move{ProfileID: profileID, TitleID: titleID, PositionMs: positionMs, LengthMs: lengthMs, At: time.Now()})
	})
	if err != nil {
		t.Fatalf("keeping a place: %v", err)
	}
}

// playOf is a Play of the title on the device with no start asked, so it starts
// where the person's place is.
func playOf(t *testing.T, deploy *rig, titleID string, player map[string]any) playbacks.Request {
	t.Helper()
	viewer := finding.Viewer{DeviceID: whoOf(t, deploy, deploy.credential).DeviceID}
	details, err := finding.Title(context.Background(), deploy.apiService.Pool, viewer, titleID)
	if err != nil {
		t.Fatal(err)
	}
	if details.Film == nil {
		t.Fatalf("the title is no film: %+v", details)
	}
	raw, err := json.Marshal(player)
	if err != nil {
		t.Fatal(err)
	}
	var device playbacks.Device
	if err := json.Unmarshal(raw, &device); err != nil {
		t.Fatal(err)
	}
	return playbacks.Request{TitleID: titleID, Versions: details.Film.Versions, Device: device}
}

// A Play is read as one person and written once its device has moved on: the
// person was removed or purged, or the device selected another. It starts as the
// person the device acts as when it is written, from their place, and leaves
// nothing that names the person who left: a purged person least of all, whom no
// later purge could clear of it.
func TestAPlayThatMeetsADeviceMovedOffItsPersonStartsAsThePersonItActsAs(t *testing.T) {
	ctx := context.Background()
	deploy := started(t, filmsNamed(t, "Harbor End (2004).mkv"), withOptions(rigOptions{deleteEvery: time.Hour}))
	titleID := deploy.filmID("Harbor End")
	length := deploy.onlyVersion(titleID).LengthMs
	account := whoOf(t, deploy, deploy.credential)
	keepPlace(t, deploy, account.ProfileID, titleID, length/2, length)

	for _, change := range []struct {
		name string
		// onGuest is whether the device is on the person who is added when the Play is read.
		onGuest bool
		happen  func(t *testing.T, credential, guest string)
	}{
		{"removed", true, func(t *testing.T, credential, guest string) {
			if got := deploy.removeProfile(credential, guest); got.status != http.StatusNoContent {
				t.Fatalf("removing the person: %d %s, want 204", got.status, got.body)
			}
		}},
		{"purged", true, func(t *testing.T, credential, guest string) {
			if got := deploy.removeProfile(credential, guest); got.status != http.StatusNoContent {
				t.Fatalf("removing the person: %d %s, want 204", got.status, got.body)
			}
			if err := people.Purge(ctx, deploy.apiService.Pool, guest, playbacks.ForgetPersonIn); err != nil {
				t.Fatalf("purging the person: %v", err)
			}
		}},
		{"selected", false, func(t *testing.T, credential, guest string) {
			if got := selectProfileTo(t, deploy.base, credential, guest); got.status != http.StatusNoContent {
				t.Fatalf("selecting the person: %d %s, want 204", got.status, got.body)
			}
		}},
	} {
		credential := deploy.signIn()
		who := whoOf(t, deploy, credential)
		guest := addPerson(t, deploy, who.AccountID, "Guest "+change.name)
		keepPlace(t, deploy, guest, titleID, length/4, length)
		wantAs, wantAt := guest, length/4
		if change.onGuest {
			if got := selectProfileTo(t, deploy.base, credential, guest); got.status != http.StatusNoContent {
				t.Fatalf("%s: selecting the person: %d %s, want 204", change.name, got.status, got.body)
			}
			who = whoOf(t, deploy, credential)
			wantAs, wantAt = account.ProfileID, length/2
		}
		if who.ProfileID == wantAs {
			t.Fatalf("%s: the Play is read as %s, who is the person it must end as", change.name, who.ProfileID)
		}
		change.happen(t, credential, guest)

		got, err := deploy.apiService.Start(ctx, who, playOf(t, deploy, titleID, phone()))
		if err != nil {
			t.Errorf("%s: Play read before the person left: %v, want it started as the person the device acts as", change.name, err)
			continue
		}
		if as := deploy.text(`SELECT profile_id::text FROM playbacks WHERE id = $1::uuid`, got.ID); as != wantAs {
			t.Errorf("%s: the playback is of %s, want the person the device acts as, %s", change.name, as, wantAs)
		}
		if at := got.StartMs - got.FileStartMs; at != wantAt {
			t.Errorf("%s: the playback starts at %d ms, want the place of the person the device acts as, %d ms", change.name, at, wantAt)
		}
		if change.onGuest {
			if n := deploy.count(`SELECT count(*) FROM playbacks WHERE profile_id = $1::uuid`, guest); n != 0 {
				t.Errorf("%s: %d playbacks name the person who left, want none", change.name, n)
			}
		}
	}
}

// A device that signed out after its Play was read starts nothing: it is not
// signed in, and no playback is left naming it.
func TestAPlayFromADeviceSignedOutMeanwhileStartsNothing(t *testing.T) {
	deploy := started(t, filmsNamed(t, "Harbor End (2004).mkv"), withOptions(rigOptions{deleteEvery: time.Hour}))
	titleID := deploy.filmID("Harbor End")
	credential := deploy.signIn()
	who := whoOf(t, deploy, credential)
	deploy.signOut(credential)

	if _, err := deploy.apiService.Start(context.Background(), who, playOf(t, deploy, titleID, phone())); !errors.Is(err, people.NotSignedIn) {
		t.Errorf("Play read before the device signed out: %v, want %s", err, people.NotSignedIn)
	}
	if n := deploy.count(`SELECT count(*) FROM playbacks`); n != 0 {
		t.Errorf("%d playbacks are left by a Play of a device that is not signed in, want none", n)
	}
}

// A Play that is converted meets the purge of the person it was read as: the
// conversion's record of who watches names the person the device acts as, as the
// playback does, and never the one who is gone, whom no later purge could clear of it.
func TestAConvertedPlayThatMeetsAPurgeNamesNoOneWhoIsGone(t *testing.T) {
	ctx := context.Background()
	deploy := started(t, filmsNamed(t, "Harbor End (2004).mkv"), withOptions(rigOptions{deleteEvery: time.Hour}))
	titleID := deploy.filmID("Harbor End")
	credential := deploy.signIn()
	who := whoOf(t, deploy, credential)
	first := who.ProfileID
	guest := addPerson(t, deploy, who.AccountID, "Guest")
	if got := selectProfileTo(t, deploy.base, credential, guest); got.status != http.StatusNoContent {
		t.Fatalf("selecting the person: %d %s, want 204", got.status, got.body)
	}
	who = whoOf(t, deploy, credential)
	if got := deploy.removeProfile(credential, guest); got.status != http.StatusNoContent {
		t.Fatalf("removing the person: %d %s, want 204", got.status, got.body)
	}
	if err := people.Purge(ctx, deploy.apiService.Pool, guest, playbacks.ForgetPersonIn); err != nil {
		t.Fatalf("purging the person: %v", err)
	}

	got, err := deploy.apiService.Start(ctx, who, playOf(t, deploy, titleID, mp4Browser()))
	if err != nil {
		t.Fatalf("Play read before the person was purged: %v, want it started as the person the device acts as", err)
	}
	if got.Delivery != "hls" {
		t.Fatalf("the Play is delivered as %q, want hls: a converted one", got.Delivery)
	}
	if as := deploy.text(`SELECT profile_id::text FROM playbacks WHERE id = $1::uuid`, got.ID); as != first {
		t.Errorf("the playback is of %s, want the person the device acts as, %s", as, first)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_viewers WHERE user_id = $1::uuid`, first); n != 1 {
		t.Errorf("%d conversion viewers name the person the device acts as, want 1", n)
	}
	if n := deploy.count(`SELECT count(*) FROM transcode_viewers WHERE user_id = $1::uuid`, guest); n != 0 {
		t.Errorf("%d conversion viewers name the purged person, want none", n)
	}
}

// A Play that is open when its device signs out is answered not-signed-in, as any
// request of a device that is not signed in, and starts nothing. Without an account
// limit the device's own row tells it. Under one, the account's signed-in devices
// do, and a device that is not among them is not told the account is full, as it
// is when another device's playback fills the limit.
func TestAPlayOpenWhenItsDeviceSignsOutIsAnsweredNotSignedIn(t *testing.T) {
	for _, each := range []struct {
		name  string
		limit int
		// held is the statement the Play waits at while its device signs out.
		held string
	}{
		{"without an account limit", 0, "FOR SHARE OF devices"},
		{"at the account limit", 1, "SELECT devices.id::text FROM devices"},
	} {
		t.Run(each.name, func(t *testing.T) {
			deploy := started(t, filmsNamed(t, "Harbor End (2004).mkv"), withAccountLimit(each.limit))
			player := map[string]any{"titleId": deploy.filmID("Harbor End"), "device": phone()}
			signingOut := deploy.signIn()
			if each.limit > 0 {
				deploy.played(deploy.credential, player)
			}
			before := deploy.count(`SELECT count(*) FROM playbacks`)

			proxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
			replica := deploy.apiReplica(proxy)
			held := make(chan struct{})
			var once sync.Once
			release := proxy.HoldStatements(
				func(sent []byte) bool { return bytes.Contains(sent, []byte(each.held)) },
				func() { once.Do(func() { close(held) }) })
			t.Cleanup(release)
			played := make(chan answer, 1)
			go func() { played <- playAt(t, replica, signingOut, player) }()
			select {
			case <-held:
			case got := <-played:
				t.Fatalf("the Play answered %d %s before the statement it was held at", got.status, got.body)
			}

			deploy.signOut(signingOut)
			release()

			wantRefused(t, "the Play whose device signed out", <-played, http.StatusUnauthorized, "not-signed-in", "sign-in")
			if got := deploy.count(`SELECT count(*) FROM playbacks`); got != before {
				t.Errorf("%d playbacks after the Play of a device that signed out, want the %d there were", got, before)
			}
		})
	}
}
