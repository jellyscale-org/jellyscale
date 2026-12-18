//go:build integration

package playback_test

import (
	"context"
	"net/http"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// removeProfile asks for a person of the credential's account to be removed.
func (deploy *rig) removeProfile(credential, profileID string) answer {
	deploy.t.Helper()
	return deploy.send(http.MethodDelete, "/api/v1/profiles/"+profileID, credential, nil)
}

// A person removed while their film plays cannot be selected back, so the
// playback is neither ended nor stopped: it keeps taking reports, and they keep
// moving the place of the person it started under, finishing included, though
// the device now acts as another person. Nothing is written for that other
// person, and the removed person's place stays kept.
func TestAPlaybackOfAPersonRemovedMeanwhileKeepsRunningAndReportsToTheirPlace(t *testing.T) {
	films := filmsNamed(t, "Harbor End (2004).mkv")
	deploy := started(t, films)
	titleID := deploy.filmID("Harbor End")
	start := startOf(t, films["Harbor End (2004).mkv"])
	length := deploy.onlyVersion(titleID).LengthMs
	first, second := profilePair(t, deploy, deploy.credential)

	if got := selectProfileTo(t, deploy.base, deploy.credential, second); got.status != http.StatusNoContent {
		t.Fatalf("selecting the second person: %d %s, want 204", got.status, got.body)
	}
	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
	deploy.reached(deploy.credential, watching.ID, start+2000)

	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	if position, _, found := placeRow(t, conn, second, titleID); !found || position != 2000 {
		t.Fatalf("the second person's place before they were removed: found %v, position %d ms; want found and 2000 ms", found, position)
	}

	if got := deploy.removeProfile(deploy.credential, second); got.status != http.StatusNoContent {
		t.Fatalf("removing the second person: %d %s, want 204", got.status, got.body)
	}

	middle := length / 2
	deploy.reached(deploy.credential, watching.ID, start+middle)
	if position, played, found := placeRow(t, conn, second, titleID); !found || position != middle || played != nil {
		t.Errorf("the removed person's place after a report: found %v, position %d ms, played %v; want found, %d ms and not played", found, position, played, middle)
	}
	deploy.reached(deploy.credential, watching.ID, start+length-100)
	if position, played, found := placeRow(t, conn, second, titleID); !found || position != 0 || played == nil {
		t.Errorf("the removed person's place after the finishing report: found %v, position %d ms, played %v; want found, 0 ms and played", found, position, played)
	}
	if _, _, found := placeRow(t, conn, first, titleID); found {
		t.Error("the person the device acts as now got a place for the removed person's playback")
	}
	if live := deploy.liveCount(); live != 1 {
		t.Errorf("%d playbacks are live after the removal, want the removed person's one", live)
	}
}

// A device the database still has on a removed person, as a replica of an earlier
// release leaves it, acts as the earliest person left: the playback that person
// started keeps moving their place, and the removed person gets none.
func TestAReportFromADeviceStillOnARemovedPersonMovesThePlaceOfThePersonItActsAs(t *testing.T) {
	films := filmsNamed(t, "Harbor End (2004).mkv")
	deploy := started(t, films)
	titleID := deploy.filmID("Harbor End")
	start := startOf(t, films["Harbor End (2004).mkv"])
	length := deploy.onlyVersion(titleID).LengthMs
	first, second := profilePair(t, deploy, deploy.credential)

	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
	if got := deploy.removeProfile(deploy.credential, second); got.status != http.StatusNoContent {
		t.Fatalf("removing the second person: %d %s, want 204", got.status, got.body)
	}
	// A replica that is older than the removal still lets a device select the person.
	servertest.RunSQL(t, deploy.db.Name,
		`UPDATE devices SET profile_id = $1::uuid WHERE id = (SELECT device_id FROM playbacks WHERE id = $2::uuid)`, second, watching.ID)

	middle := length / 2
	deploy.reached(deploy.credential, watching.ID, start+middle)
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	if position, _, found := placeRow(t, conn, first, titleID); !found || position != middle {
		t.Errorf("the place of the person the device acts as after a report: found %v, position %d ms; want found and %d ms", found, position, middle)
	}
	if _, _, found := placeRow(t, conn, second, titleID); found {
		t.Error("the removed person got a place for a playback they did not start")
	}
}
