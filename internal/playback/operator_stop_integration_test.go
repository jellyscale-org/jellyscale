//go:build integration

package playback_test

import (
	"crypto/sha256"
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// The operator lists everyone signed in and each live playback through the
// deployment's CLI, then stops one selected playback without a report or a
// sign-out. Its link answers playback-ended at once, its conversion work ends,
// its device stays signed in and its other playback keeps playing.
func TestTheOperatorStopsOneLivePlaybackAndLeavesTheDeviceAndOtherPlayback(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Long Tide (2004).mkv":  surround(t, ".mkv", "maroon", 10),
		"Plain Tide (2004).mp4": stereo(t, ".mp4", "navy", 10),
	}, withOptions(rigOptions{maxProcs: 4, workerCores: 2, ffmpegRate: "0.5"}))
	titleID := deploy.filmID("Long Tide")
	converted := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	names := deploy.segmentNames(converted)
	if got := deploy.segment(converted, names[1]); got.status != http.StatusOK {
		t.Fatalf("the converted playback's first segment: %d %s", got.status, got.body)
	}
	jobID := deploy.text(`SELECT job_id::text FROM transcode_viewers WHERE play_session_id = $1 AND NOT stopped`, converted.ID)
	if state := deploy.text(`SELECT state FROM transcode_jobs WHERE id = $1::bigint`, jobID); state != "running" && state != "queued" {
		t.Fatalf("the conversion job before the stop is %q, want queued or running", state)
	}
	other := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Plain Tide"), "device": phone()})
	sum := sha256.Sum256([]byte(deploy.credential))
	accountID := deploy.text(`SELECT account_id::text FROM devices WHERE credential_hash = $1`, sum[:])
	deviceID := deploy.text(`SELECT id::text FROM devices WHERE credential_hash = $1`, sum[:])
	profileID := deploy.text(`SELECT profile_id::text FROM devices WHERE id = $1::uuid`, deviceID)

	config := servertest.ConfigFile(t, deploy.lines)
	listed, code := servertest.Run(t, deploy.env, "account", "view", "--config", config)
	if code != 0 {
		t.Fatalf("account view exited %d:\n%s", code, listed)
	}
	for _, want := range []string{accountID, profileID, deviceID, "android-mobile"} {
		if !strings.Contains(listed, want) {
			t.Errorf("account view is missing %q:\n%s", want, listed)
		}
	}
	listed, code = servertest.Run(t, deploy.env, "playback", "list", "--config", config)
	if code != 0 {
		t.Fatalf("playback list exited %d:\n%s", code, listed)
	}
	for _, want := range []string{converted.ID, other.ID, "Long Tide", "Plain Tide", "\tconverted\t", "\tfile\t", "\tplaying\t"} {
		if !strings.Contains(listed, want) {
			t.Errorf("playback list is missing %q:\n%s", want, listed)
		}
	}

	out, code := servertest.Run(t, deploy.env, "playback", "stop", "--config", config, "--playback", converted.ID)
	if code != 0 || out != "Playback "+converted.ID+" stopped.\n" {
		t.Fatalf("playback stop exited %d, output %q", code, out)
	}
	wantRefused(t, "the stopped playback's link", fetch(t, deploy.base, converted.Link, nil),
		http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "the stopped playback's report", deploy.report(deploy.credential, converted.ID, 0),
		http.StatusGone, "playback-ended", "play-again")
	if got := deploy.count(`SELECT count(*) FROM transcode_viewers WHERE play_session_id = $1 AND NOT stopped`, converted.ID); got != 0 {
		t.Errorf("%d of the stopped playback's conversion viewers are still watched", got)
	}
	if state := deploy.text(`SELECT state FROM transcode_jobs WHERE id = $1::bigint`, jobID); state != "cancelled" {
		t.Errorf("the stopped playback's conversion job is %q, want cancelled", state)
	}
	if got := deploy.count(`SELECT count(*) FROM transcode_jobs j WHERE state IN ('queued', 'running')
		AND spec_hash = (SELECT COALESCE(plan->'streams'->'v', plan->'streams'->'p')->>'hash' FROM playbacks WHERE id = $1::uuid)`, converted.ID); got != 0 {
		t.Errorf("%d conversion jobs of the stopped playback are still queued or running", got)
	}

	if got := deploy.send(http.MethodGet, "/api/v1/me", deploy.credential, nil); got.status != http.StatusOK {
		t.Errorf("the device after stopping its playback: status %d, want 200: %s", got.status, got.body)
	}
	if state := deploy.text(`SELECT state FROM accounts WHERE id = $1::uuid`, accountID); state != "active" {
		t.Errorf("the account state after the stop is %q, want active", state)
	}
	if got := fetch(t, deploy.base, other.Link, nil); got.status != http.StatusOK {
		t.Errorf("the other playback after the stop: status %d, want 200: %s", got.status, got.body)
	}
	if got := deploy.report(deploy.credential, other.ID, 0); got.status != http.StatusNoContent {
		t.Errorf("the other playback's report after the stop: status %d, want 204: %s", got.status, got.body)
	}
}
