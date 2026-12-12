//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/db"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
)

// A refused Play and a playback that ended mid-film each leave a failure
// record beside their operator log line: the operator finds both by the
// film's name and an approximate time, with the film, version, cause, moment
// and the viewer's reason, and no shared log line for the same events names
// the film. A failure past the retained seven days is unavailable.
func TestAnOperatorCanTraceARefusedAndAnEndedPlaybackByFilmAndTime(t *testing.T) {
	deploy := started(t, map[string][]byte{"Trace Tracks (2004).mkv": subtitled(t)})
	titleID := deploy.filmID("Trace Tracks")
	film := deploy.onlyVersion(titleID)
	var subtitle string
	for _, track := range film.Tracks {
		if track.Kind == "subtitle" {
			subtitle = track.ID
			break
		}
	}
	if subtitle == "" {
		t.Fatalf("the fixture is missing a subtitle track: %+v", film.Tracks)
	}

	// A subtitle named as the audio pick is refused at Play.
	wantRefused(t, "a subtitle in the audio pick", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "audioTrackId": subtitle, "device": phone(),
	}), http.StatusNotFound, "track-not-found", "reload")

	// The film plays, its file is replaced, and its next fetch ends it.
	playing := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
	deploy.put("Trace Tracks (2004).mkv", clip(t, ".mkv", "blue", 360))
	wantRefused(t, "its link after its file was replaced", fetch(t, deploy.base, playing.Link, nil),
		http.StatusGone, "playback-ended", "play-again")
	wantRefused(t, "its report after its file was replaced", deploy.report(deploy.credential, playing.ID, 500),
		http.StatusGone, "film-changed", "play-again")

	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: deploy.db.Name, User: deploy.db.User, Password: deploy.db.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	servertest.WaitUntil(t, "the refused and ended failure records", func() bool {
		return deploy.count("SELECT count(*) FROM playback_failures WHERE title_id = $1::uuid", titleID) == 2
	})

	// The shared logs for these events name ids, reasons and causes, never the film.
	for _, line := range strings.Split(deploy.logs(), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) != nil {
			continue
		}
		if record["msg"] == "a Play was refused" || record["msg"] == "a playback ended mid-film" {
			if strings.Contains(line, "Trace Tracks") {
				t.Errorf("a shared log line names the film: %s", line)
			}
		}
	}

	ctx := context.Background()
	found, retainedFrom, err := playbacks.Trace(ctx, pool, "trace tracks", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if retainedFrom.IsZero() {
		t.Fatal("the retained-from time is missing")
	}
	if len(found) != 2 {
		t.Fatalf("trace found %d failures, want the refused and the ended: %+v", len(found), found)
	}
	byKind := map[string]playbacks.Failure{}
	for _, failure := range found {
		byKind[failure.Kind] = failure
		if failure.Title != "Trace Tracks" || failure.Year == nil || *failure.Year != 2004 {
			t.Errorf("%s names %q (%v), want Trace Tracks (2004)", failure.Kind, failure.Title, failure.Year)
		}
		if failure.VersionID != film.ID {
			t.Errorf("%s version is %q, want %q", failure.Kind, failure.VersionID, film.ID)
		}
		if failure.Cause == "" {
			t.Errorf("%s names no cause", failure.Kind)
		}
	}
	refused, ended := byKind["refused"], byKind["ended"]
	if refused.Reason != "track-not-found" {
		t.Errorf("refused reason is %q, want track-not-found", refused.Reason)
	}
	if ended.Reason != "film-changed" || ended.Cause != "the film's file was replaced or touched" {
		t.Errorf("ended is %q with cause %q, want film-changed with its file replaced or touched", ended.Reason, ended.Cause)
	}

	// At the ended failure's moment, it is the nearest.
	nearest, _, err := playbacks.Trace(ctx, pool, "Trace Tracks", ended.At)
	if err != nil {
		t.Fatal(err)
	}
	if len(nearest) == 0 || nearest[0].Kind != "ended" || !nearest[0].At.Equal(ended.At) {
		t.Fatalf("at the ended moment the nearest is %+v, want the ended failure", nearest)
	}

	// Eight days past, both are outside retention: unavailable, never a guess,
	// and the deletion that runs hourly takes them with the playback records.
	servertest.RunSQL(t, deploy.db.Name, `UPDATE playback_failures SET at = now() - interval '8 days' WHERE title_id = $1::uuid`, titleID)
	past, retainedFrom, err := playbacks.Trace(ctx, pool, "Trace Tracks", ended.At)
	if err != nil {
		t.Fatal(err)
	}
	if len(past) != 0 {
		t.Fatalf("a failure outside retention was found: %+v", past)
	}
	if !retainedFrom.After(ended.At.Add(-playbacks.Keep)) {
		t.Errorf("retained from %s, want after the window's start for the ended failure", retainedFrom)
	}
	service := &playbacks.Service{Pool: pool, Silence: playbacks.Silence}
	if err := service.DeleteOld(ctx); err != nil {
		t.Fatal(err)
	}
	if got := deploy.count("SELECT count(*) FROM playback_failures WHERE title_id = $1::uuid", titleID); got != 0 {
		t.Errorf("%d failure records remained after deletion, want none", got)
	}
}
