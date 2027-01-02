//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
)

// logged are the lines of any role that say msg and carry value at key.
func (deploy *rig) logged(msg, key, value string) []map[string]any {
	var found []map[string]any
	for _, text := range strings.Split(deploy.logs(), "\n") {
		var line map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(text)), &line) == nil && line["msg"] == msg && line[key] == value {
			found = append(found, line)
		}
	}
	return found
}

// wantOneLine waits for the line saying msg with value at key, then fails
// unless it is the only one and says want.
func (deploy *rig) wantOneLine(msg, key, value string, want map[string]any) {
	deploy.t.Helper()
	servertest.WaitUntil(deploy.t, fmt.Sprintf("line %q of %s %s", msg, key, value), func() bool {
		return len(deploy.logged(msg, key, value)) > 0
	})
	lines := deploy.logged(msg, key, value)
	if len(lines) != 1 {
		deploy.t.Fatalf("%d lines say %q of %s %s, want one: %v", len(lines), msg, key, value, lines)
	}
	for field, wanted := range want {
		if fmt.Sprint(lines[0][field]) != fmt.Sprint(wanted) {
			deploy.t.Errorf("%q says %s %v, want %v: %v", msg, field, lines[0][field], wanted, lines[0])
		}
	}
}

// An operator follows one device through the log: a playback has one line when
// it starts and one when it ends, however it ends, and a refused Play one, each
// naming the device and its kind of app.
func TestOneDeviceCanBeFollowedThroughTheLog(t *testing.T) {
	deploy := started(t, map[string][]byte{"Trail Tide (2004).mkv": clip(t, ".mkv", "red", 180)}, withAccountLimit(1))
	titleID := deploy.filmID("Trail Tide")
	versionID := deploy.onlyVersion(titleID).ID
	play := map[string]any{"titleId": titleID, "device": phone()}

	first := deploy.played(deploy.credential, play)
	device := deploy.text(`SELECT device_id::text FROM playbacks WHERE id = $1::uuid`, first.ID)
	named := map[string]any{"device": device, "app": "android-mobile"}
	of := func(more map[string]any) map[string]any {
		for field, value := range named {
			more[field] = value
		}
		return more
	}
	deploy.wantOneLine("a playback started", "playback", first.ID,
		of(map[string]any{"title": titleID, "version": versionID, "kind": "file"}))

	other := deploy.signIn()
	wantAccountLimitRefused(t, "a Play at the limit", deploy.play(other, play))
	otherDevice := deploy.text(`SELECT id::text FROM devices WHERE id <> $1::uuid`, device)
	deploy.wantOneLine("a Play was refused", "device", otherDevice,
		map[string]any{"app": "android-mobile", "title": titleID, "reason": "account-stream-limit"})

	// The viewer stops, twice over.
	for range 2 {
		if got := deploy.end(deploy.credential, first.ID); got.status != http.StatusNoContent {
			t.Fatalf("ending the playback: %d %s", got.status, got.body)
		}
	}
	deploy.wantOneLine("a playback ended", "playback", first.ID,
		of(map[string]any{"title": titleID, "version": versionID, "reason": "ended", "position_ms": 0}))

	// A player that says nothing more is found by the api, and its late report adds no second line.
	silent := deploy.played(deploy.credential, play)
	deploy.sql(`UPDATE playbacks SET reported_at = now() - interval '3 minutes' WHERE id = $1::uuid`, silent.ID)
	deploy.wantOneLine("a playback ended", "playback", silent.ID,
		of(map[string]any{"title": titleID, "version": versionID, "reason": "silent", "position_ms": 0}))
	if got := deploy.report(deploy.credential, silent.ID, 0); got.status != http.StatusGone {
		t.Fatalf("a report of the silent playback: %d %s, want 410", got.status, got.body)
	}
	deploy.wantOneLine("a playback ended", "playback", silent.ID, named)

	// An end the server arranges for the device, here a loss of access.
	previous := slog.Default()
	slog.SetDefault(deploy.inProcessLogger())
	t.Cleanup(func() { slog.SetDefault(previous) })
	barred := deploy.played(deploy.credential, play)
	ctx := context.Background()
	pool := deploy.openPool(deploy.readConfig())
	if err := playbacks.EndForDevice(ctx, pool, device, playbacks.AccessChanged); err != nil {
		t.Fatal(err)
	}
	deploy.wantOneLine("a playback ended", "playback", barred.ID,
		of(map[string]any{"title": titleID, "reason": "access-changed"}))
}
