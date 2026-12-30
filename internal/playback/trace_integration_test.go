//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/db"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// A refused Play and a playback that ended mid-film each leave a failure
// record beside their operator log line: the operator finds both by the
// film's name and an approximate time, with the film, version, cause, moment
// and the viewer's reason, and no shared log line for the same events names
// the film. A failure past the retained seven days is not found.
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
		if failure.Count != 1 || !failure.FirstAt.Equal(failure.At) || !failure.LastAt.Equal(failure.At) {
			t.Errorf("%s is one failure of %d from %s to %s, want one at its moment", failure.Kind, failure.Count, failure.FirstAt, failure.LastAt)
		}
	}
	refused, ended := byKind["refused"], byKind["ended"]
	if refused.Reason != "track-not-found" {
		t.Errorf("refused reason is %q, want track-not-found", refused.Reason)
	}
	if ended.Reason != "film-changed" || ended.Cause != "the film's file was replaced or touched" {
		t.Errorf("ended is %q with cause %q, want film-changed with its file replaced or touched", ended.Reason, ended.Cause)
	}
	// track-not-found records only which track kind missed, never the raw id;
	// an ended failure keeps no inputs.
	var refusedInputs map[string]any
	if err := json.Unmarshal([]byte(refused.Inputs), &refusedInputs); err != nil {
		t.Fatalf("refused inputs %q are not JSON: %v", refused.Inputs, err)
	}
	if refusedInputs["audioMissing"] != true || len(refusedInputs) != 1 {
		t.Errorf("refused inputs = %v, want only audioMissing=true", refusedInputs)
	}
	if strings.Contains(refused.Inputs, subtitle) {
		t.Errorf("refused inputs leak track id %q: %s", subtitle, refused.Inputs)
	}
	if ended.Inputs != "" {
		t.Errorf("the ended failure keeps inputs %q, want none", ended.Inputs)
	}

	// At the ended failure's moment, it is the nearest.
	nearest, _, err := playbacks.Trace(ctx, pool, "Trace Tracks", ended.At)
	if err != nil {
		t.Fatal(err)
	}
	if len(nearest) == 0 || nearest[0].Kind != "ended" || !nearest[0].At.Equal(ended.At) {
		t.Fatalf("at the ended moment the nearest is %+v, want the ended failure", nearest)
	}

	// A moment nine days back has no record of its own: the failures still
	// inside retention are listed, without calling them the failures of that
	// moment.
	ancient, _, err := playbacks.Trace(ctx, pool, "Trace Tracks", ended.At.Add(-9*24*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(ancient) != 2 {
		t.Fatalf("a moment outside retention found %d failures, want the two still kept: %+v", len(ancient), ancient)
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

// A version asked for in the device's own words — here, the film's title —
// reaches no shared log line emitted for the Play and no stored version: the
// Play is refused for a version that does not exist, and the failure record
// names none resolved.
func TestARawRequestedVersionReachesNoSharedLogOrRecord(t *testing.T) {
	deploy := started(t, map[string][]byte{"Trace Tracks (2004).mkv": subtitled(t)}, func(deploy *rig) {
		deploy.lines = append(deploy.lines, "location.films.prepareSubtitles = off")
	})
	titleID := deploy.filmID("Trace Tracks")
	const raw = "Trace Tracks (2004) raw device words"
	before := deploy.logs()

	wantRefused(t, "a Play asking for a version named in words", deploy.play(deploy.credential, map[string]any{
		"titleId": titleID, "versionId": raw, "device": phone(),
	}), http.StatusNotFound, "version-not-found", "reload")

	emitted := strings.TrimPrefix(deploy.logs(), before)
	for _, line := range strings.Split(emitted, "\n") {
		if strings.Contains(line, raw) || strings.Contains(line, "Trace Tracks") {
			t.Errorf("a shared log line emitted for the Play carries the raw value or the title: %s", line)
		}
	}
	servertest.WaitUntil(t, "the failure record of the refused Play", func() bool {
		return deploy.count("SELECT count(*) FROM playback_failures WHERE title_id = $1::uuid", titleID) == 1
	})
	if got := deploy.count("SELECT count(*) FROM playback_failures WHERE title_id = $1::uuid AND version_id IS NULL", titleID); got != 1 {
		t.Errorf("%d failure records name no resolved version, want the one record to name none", got)
	}
}

// subtitleOf is a subtitle track id of the title's one version, for asking
// for it as sound: a refused Play with no database write of its own.
func (deploy *rig) subtitleOf(titleID string) string {
	deploy.t.Helper()
	for _, track := range deploy.onlyVersion(titleID).Tracks {
		if track.Kind == "subtitle" {
			return track.ID
		}
	}
	deploy.t.Fatal("the fixture is missing a subtitle track")
	return ""
}

// Writing the failure record never delays the answer: with the api's failure
// write held at the proxy, the refused Play still answers, and the record —
// carrying the moment of the Play, not of the delayed write — lands when the
// hold releases.
func TestAStalledFailureWriteDoesNotDelayARefusedPlay(t *testing.T) {
	deploy := started(t, map[string][]byte{"Trace Tracks (2004).mkv": subtitled(t)})
	titleID := deploy.filmID("Trace Tracks")
	subtitle := deploy.subtitleOf(titleID)

	proxy := testenv.NewDBProxy(deploy.t, testenv.DatabaseURL(deploy.t))
	deploy.apiThrough(proxy)
	held := make(chan struct{})
	var once sync.Once
	release := proxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("INSERT INTO playback_failures")) },
		func() { once.Do(func() { close(held) }) })
	t.Cleanup(release)

	answers := make(chan answer, 1)
	go func() {
		answers <- deploy.play(deploy.credential, map[string]any{
			"titleId": titleID, "audioTrackId": subtitle, "device": phone(),
		})
	}()
	<-held
	select {
	case got := <-answers:
		wantRefused(t, "the refused Play while its failure write is held", got,
			http.StatusNotFound, "track-not-found", "reload")
	case <-time.After(hangBound):
		t.Fatal("the refused Play's answer waited on the held failure write")
	}

	// The writer holds no request-pool connection while it waits: a Play
	// that needs the database answers too, with the write still held.
	deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})

	releasedAt := time.Now()
	release()
	servertest.WaitUntil(t, "the held failure record to be written", func() bool {
		return deploy.count("SELECT count(*) FROM playback_failures WHERE title_id = $1::uuid", titleID) == 1
	})
	host, port := servertest.PostgresAddress(t)
	pool, err := db.Open(context.Background(), db.Settings{
		Host: host, Port: port, Name: deploy.db.Name, User: deploy.db.User, Password: deploy.db.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var at time.Time
	if err := pool.QueryRow(context.Background(), `SELECT at FROM playback_failures WHERE title_id = $1::uuid`, titleID).Scan(&at); err != nil {
		t.Fatal(err)
	}
	if !at.Before(releasedAt) {
		t.Errorf("the record carries %s, after the write was held until %s: it should carry the Play's moment", at, releasedAt)
	}
}

// Track refusals persist resolved track ids (for track-unavailable) or missing
// kind booleans (for track-not-found) in playback_failures.inputs alongside a
// specific cause, and never echo raw client-supplied track ids.
func TestTrackRefusalInputsAndCausesAreTraced(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Bitmap Refusal (2004).mkv": pgsFilm(t),
		"Text Refusal (2004).mkv":   subtitled(t),
	})
	bitmapTitle := deploy.filmID("Bitmap Refusal")
	bitmapVersion := deploy.onlyVersion(bitmapTitle)
	var bitmapAudio, bitmapSub string
	for _, track := range bitmapVersion.Tracks {
		if track.Kind == "audio" {
			bitmapAudio = track.ID
		} else if track.Kind == "subtitle" {
			bitmapSub = track.ID
		}
	}
	textTitle := deploy.filmID("Text Refusal")
	textVersion := deploy.onlyVersion(textTitle)
	var textSub string
	for _, track := range textVersion.Tracks {
		if track.Kind == "subtitle" {
			textSub = track.ID
		}
	}
	if bitmapAudio == "" || bitmapSub == "" || textSub == "" {
		t.Fatalf("missing fixture tracks: bitmap=(%q,%q) text=%q", bitmapAudio, bitmapSub, textSub)
	}

	// 1. Picture subtitle refused when device lacks bitmap-cues-png.
	noBitmap := with(phone(), "subtitles", map[string]any{"externalText": []string{"webvtt"}})
	wantRefused(t, "picture subtitle without bitmap-cues-png", deploy.play(deploy.credential, map[string]any{
		"titleId": bitmapTitle, "subtitleTrackId": bitmapSub, "device": noBitmap,
	}), http.StatusUnprocessableEntity, "track-unavailable", "choose-another")

	// 2. Text subtitle refused when device refuses WebVTT.
	noWebVTT := with(with(phone(), "file", map[string]any{"containers": []string{"mkv", "mp4"}, "choosesAudio": true, "subtitlesByContainer": map[string][]string{}}),
		"subtitles", map[string]any{"externalBitmap": []string{"bitmap-cues-png"}})
	wantRefused(t, "text subtitle when device refuses WebVTT", deploy.play(deploy.credential, map[string]any{
		"titleId": textTitle, "subtitleTrackId": textSub, "device": noWebVTT,
	}), http.StatusUnprocessableEntity, "track-unavailable", "choose-another")

	// 3. Audio track refused when device cannot play stereo AAC under a data cap.
	noAAC := with(mp4Browser(), "audio", []map[string]any{{"codec": "opus", "maxChannels": 2}})
	wantRefused(t, "audio track refused under data cap", deploy.play(deploy.credential, map[string]any{
		"titleId": bitmapTitle, "audioTrackId": bitmapAudio, "maxBitrate": 4_000_000, "device": noAAC,
	}), http.StatusUnprocessableEntity, "track-unavailable", "choose-another")

	// 4. track-not-found with raw client strings records only booleans.
	const (
		rawAudio = "raw-client-audio-id-marker"
		rawSub   = "raw-client-sub-id-marker"
	)
	beforeLogs := deploy.logs()
	wantRefused(t, "invalid audio and subtitle ids", deploy.play(deploy.credential, map[string]any{
		"titleId": textTitle, "audioTrackId": rawAudio, "subtitleTrackId": rawSub, "device": phone(),
	}), http.StatusNotFound, "track-not-found", "reload")
	emitted := strings.TrimPrefix(deploy.logs(), beforeLogs)
	for _, raw := range []string{rawAudio, rawSub} {
		if strings.Contains(emitted, raw) {
			t.Errorf("shared logs echo raw client track id %q", raw)
		}
	}

	servertest.WaitUntil(t, "all track refusal failure records", func() bool {
		return deploy.count("SELECT count(*) FROM playback_failures WHERE title_id IN ($1::uuid, $2::uuid)", bitmapTitle, textTitle) == 4
	})

	host, port := servertest.PostgresAddress(t)
	ctx := context.Background()
	pool, err := db.Open(ctx, db.Settings{
		Host: host, Port: port, Name: deploy.db.Name, User: deploy.db.User, Password: deploy.db.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	parseInputs := func(t *testing.T, f playbacks.Failure) map[string]any {
		t.Helper()
		var got map[string]any
		if err := json.Unmarshal([]byte(f.Inputs), &got); err != nil {
			t.Fatalf("inputs %q not JSON for %s/%s: %v", f.Inputs, f.Reason, f.Cause, err)
		}
		return got
	}

	bitmapFound, _, err := playbacks.Trace(ctx, pool, "Bitmap Refusal", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(bitmapFound) != 2 {
		t.Fatalf("bitmap trace found %d failures, want 2: %+v", len(bitmapFound), bitmapFound)
	}
	var bitmapSubCause, audioCause string
	for _, f := range bitmapFound {
		in := parseInputs(t, f)
		if f.Reason != "track-unavailable" {
			t.Errorf("unexpected reason %q for %+v", f.Reason, f)
		}
		if f.Cause == "the device does not declare bitmap-cues-png support, and a picture subtitle cannot be sent as WebVTT" {
			bitmapSubCause = f.Cause
			if in["subtitleTrackId"] != bitmapSub {
				t.Errorf("bitmap subtitle inputs = %v, want subtitleTrackId=%q", in, bitmapSub)
			}
		} else if f.Cause == "the picked audio track cannot be delivered in a format this device plays over HLS" {
			audioCause = f.Cause
			if in["audioTrackId"] != bitmapAudio {
				t.Errorf("audio inputs = %v, want audioTrackId=%q", in, bitmapAudio)
			}
		} else {
			t.Errorf("unexpected bitmap refusal cause %q", f.Cause)
		}
	}
	if bitmapSubCause == "" || audioCause == "" {
		t.Errorf("missing expected bitmap failures: %+v", bitmapFound)
	}

	textFound, _, err := playbacks.Trace(ctx, pool, "Text Refusal", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(textFound) != 2 {
		t.Fatalf("text trace found %d failures, want 2: %+v", len(textFound), textFound)
	}
	var textSubCause string
	var sawNotFound bool
	for _, f := range textFound {
		in := parseInputs(t, f)
		switch f.Reason {
		case "track-unavailable":
			textSubCause = f.Cause
			if f.Cause != "the device does not accept WebVTT subtitles over this delivery" {
				t.Errorf("text subtitle cause = %q, want webvtt unsupported cause", f.Cause)
			}
			if in["subtitleTrackId"] != textSub {
				t.Errorf("text subtitle inputs = %v, want subtitleTrackId=%q", in, textSub)
			}
		case "track-not-found":
			sawNotFound = true
			if in["audioMissing"] != true || in["subtitleMissing"] != true || len(in) != 2 {
				t.Errorf("track-not-found inputs = %v, want audioMissing=true and subtitleMissing=true only", in)
			}
			for _, raw := range []string{rawAudio, rawSub} {
				if strings.Contains(f.Inputs, raw) {
					t.Errorf("track-not-found inputs echo raw client id %q: %s", raw, f.Inputs)
				}
			}
		default:
			t.Errorf("unexpected reason %q for %+v", f.Reason, f)
		}
	}
	if textSubCause == "" || !sawNotFound {
		t.Errorf("missing expected text failures: %+v", textFound)
	}
	if bitmapSubCause == textSubCause {
		t.Errorf("bitmap and text subtitle refusal causes must differ, both %q", bitmapSubCause)
	}
}
