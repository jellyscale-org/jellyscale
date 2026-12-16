//go:build integration

package playback_test

import (
	"context"
	"crypto/sha256"
	"net/http"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// Selecting another profile while a playback runs keeps its stored profile:
// reports move the original profile's place and Continue watching, never the
// newly selected profile's.
func TestSelectingAProfileDoesNotMoveARunningPlaybackOrItsPlaces(t *testing.T) {
	films := filmsNamed(t, "Harbor Tide (2004).mkv")
	deploy := started(t, films)
	titleID := deploy.filmID("Harbor Tide")
	start := startOf(t, films["Harbor Tide (2004).mkv"])

	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	sum := sha256.Sum256([]byte(deploy.credential))
	var accountID, firstProfile string
	if err := conn.QueryRow(context.Background(),
		`SELECT account_id::text, profile_id::text FROM devices WHERE credential_hash = $1`, sum[:]).Scan(&accountID, &firstProfile); err != nil {
		t.Fatalf("the signed-in device's account and profile: %v", err)
	}
	var secondProfile string
	if err := conn.QueryRow(context.Background(),
		`INSERT INTO profiles (account_id, name) VALUES ($1::uuid, $2) RETURNING id::text`, accountID, "Guest").Scan(&secondProfile); err != nil {
		t.Fatalf("inserting a second profile: %v", err)
	}

	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
	deploy.reached(deploy.credential, watching.ID, start+2000)
	selected := deploy.send(http.MethodPut, "/api/v1/profiles/selected", deploy.credential, map[string]any{"profileId": secondProfile})
	if selected.status != http.StatusNoContent {
		t.Fatalf("selecting the second profile during playback: %d %s, want 204", selected.status, selected.body)
	}
	deploy.reached(deploy.credential, watching.ID, start+4000)

	var originalPlaces, secondPlaces int
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM places WHERE profile_id = $1::uuid AND title_id = $2::uuid AND position_ms = 4000`,
		firstProfile, titleID).Scan(&originalPlaces); err != nil {
		t.Fatal(err)
	}
	if err := conn.QueryRow(context.Background(),
		`SELECT count(*) FROM places WHERE profile_id = $1::uuid AND title_id = $2::uuid`,
		secondProfile, titleID).Scan(&secondPlaces); err != nil {
		t.Fatal(err)
	}
	if originalPlaces != 1 || secondPlaces != 0 {
		t.Fatalf("places after a report under the original profile: %d for the original profile at 4000 ms and %d for the selected profile, want 1 and 0",
			originalPlaces, secondPlaces)
	}
	deploy.wantContinuing("the selected second profile", deploy.credential)

	selectedBack := deploy.send(http.MethodPut, "/api/v1/profiles/selected", deploy.credential, map[string]any{"profileId": firstProfile})
	if selectedBack.status != http.StatusNoContent {
		t.Fatalf("selecting the original profile back: %d %s, want 204", selectedBack.status, selectedBack.body)
	}
	deploy.wantContinuing("the original profile after selecting it back", deploy.credential, "Harbor Tide@4000")
}
