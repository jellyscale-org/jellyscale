//go:build integration

package playback_test

import (
	"net/http"
	"path/filepath"
	"testing"
)

// sdhTitledFilm is a 2 s H.264 MKV with an English AAC sound track and three
// unflagged English SubRip subtitles: an SDH-titled track first, a plain track
// second, and a false-positive substring title third.
func sdhTitledFilm(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	srt := filepath.Join(dir, "cue.srt")
	writeText(t, srt, "1\n00:00:00,100 --> 00:00:01,500\nhello\n")
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2",
		"-i", srt, "-i", srt, "-i", srt,
		"-map", "0", "-map", "1", "-map", "2", "-map", "3", "-map", "4",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:0", "title=English (SDH)", "-disposition:s:0", "0",
		"-metadata:s:s:1", "language=eng", "-metadata:s:s:1", "title=English", "-disposition:s:1", "0",
		"-metadata:s:s:2", "language=eng", "-metadata:s:s:2", "title=asdh", "-disposition:s:2", "0")
}

// An unflagged subtitle titled SDH is published as deaf and hard of hearing,
// loses to a plain subtitle of the same language on automatic selection, and
// already-read rows gain the fact without losing kept track picks.
func TestSDHTitleIsPublishedAsHearingImpairedAndLosesToPlain(t *testing.T) {
	deploy := started(t, map[string][]byte{"Quiet Harbor (2020).mkv": sdhTitledFilm(t)})
	titleID := deploy.filmID("Quiet Harbor")

	type listedTrack struct {
		ID              string `json:"id"`
		Kind            string `json:"kind"`
		Language        string `json:"language"`
		Title           string `json:"title"`
		HearingImpaired bool   `json:"hearingImpaired"`
	}
	loadTracks := func() []listedTrack {
		t.Helper()
		var details struct {
			Versions []struct {
				Tracks []listedTrack `json:"tracks"`
			} `json:"versions"`
		}
		deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+titleID, deploy.credential, nil), http.StatusOK, &details)
		if len(details.Versions) != 1 {
			t.Fatalf("got %d versions, want 1", len(details.Versions))
		}
		return details.Versions[0].Tracks
	}

	tracks := loadTracks()
	var sdhTrack, plainTrack, falsePosTrack listedTrack
	for _, tr := range tracks {
		if tr.Kind != "subtitle" {
			continue
		}
		switch tr.Title {
		case "English (SDH)":
			sdhTrack = tr
		case "English":
			plainTrack = tr
		case "asdh":
			falsePosTrack = tr
		}
	}
	if sdhTrack.ID == "" || plainTrack.ID == "" || falsePosTrack.ID == "" {
		t.Fatalf("missing expected subtitle tracks: %+v", tracks)
	}
	if !sdhTrack.HearingImpaired {
		t.Errorf("unflagged SDH-titled track %+v was not published as hearingImpaired", sdhTrack)
	}
	if plainTrack.HearingImpaired {
		t.Errorf("plain track %+v was misclassified as hearingImpaired", plainTrack)
	}
	if falsePosTrack.HearingImpaired {
		t.Errorf("false-positive track %+v was misclassified as hearingImpaired", falsePosTrack)
	}

	// Confirm the probe itself stored hearingImpaired=true for the SDH-titled
	// track (not only read-time derivation) and left the others false.
	if n := deploy.count(`SELECT count(*) FROM readings, jsonb_array_elements(tracks->'tracks') AS elem
		WHERE kind = 'video' AND elem->>'title' = 'English (SDH)' AND COALESCE((elem->>'hearingImpaired')::boolean, false)`); n != 1 {
		t.Errorf("probe did not store hearingImpaired=true for English (SDH): got %d matching rows, want 1", n)
	}
	if n := deploy.count(`SELECT count(*) FROM readings, jsonb_array_elements(tracks->'tracks') AS elem
		WHERE kind = 'video' AND elem->>'title' IN ('English', 'asdh') AND COALESCE((elem->>'hearingImpaired')::boolean, false)`); n != 0 {
		t.Errorf("probe stored hearingImpaired=true for non-SDH subtitle: got %d matching rows, want 0", n)
	}

	// Store a kept subtitle pick on the SDH track and confirm automatic hint
	// selection picks the plain track while keeping the saved pick intact.
	picksPath := "/api/v1/titles/" + titleID + "/track-picks"
	if res := deploy.send(http.MethodPut, picksPath, deploy.credential, map[string]any{
		"subtitleTrackId": sdhTrack.ID,
	}); res.status != http.StatusOK {
		t.Fatalf("storing kept pick: %d %s", res.status, res.body)
	}

	var played struct {
		SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId":                   titleID,
		"device":                    phone(),
		"preferredSubtitleLanguage": "eng",
	}), http.StatusCreated, &played)
	if played.SelectedSubtitleTrackID != plainTrack.ID {
		t.Errorf("automatic subtitle hint picked %q, want plain track %q over SDH track %q",
			played.SelectedSubtitleTrackID, plainTrack.ID, sdhTrack.ID)
	}

	// Simulate an existing-library row stored with hearingImpaired=false on the
	// SDH-titled subtitle. It must still publish hearingImpaired=true, prefer
	// the plain track, and preserve the kept track pick ID.
	deploy.sql(`UPDATE readings SET tracks = jsonb_set(
		tracks, '{tracks}',
		(SELECT jsonb_agg(
			CASE WHEN elem->>'title' = 'English (SDH)'
				THEN jsonb_set(elem, '{hearingImpaired}', 'false'::jsonb)
				ELSE elem
			END
		) FROM jsonb_array_elements(tracks->'tracks') AS elem)
	) WHERE kind = 'video'`)

	reloaded := loadTracks()
	var reloadedSDH listedTrack
	for _, tr := range reloaded {
		if tr.Title == "English (SDH)" {
			reloadedSDH = tr
		}
	}
	if reloadedSDH.ID != sdhTrack.ID {
		t.Fatalf("track ID changed from %q to %q", sdhTrack.ID, reloadedSDH.ID)
	}
	if !reloadedSDH.HearingImpaired {
		t.Errorf("existing-library unflagged SDH track %+v was not published as hearingImpaired", reloadedSDH)
	}

	var playedLegacy struct {
		SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId":                   titleID,
		"device":                    phone(),
		"preferredSubtitleLanguage": "eng",
	}), http.StatusCreated, &playedLegacy)
	if playedLegacy.SelectedSubtitleTrackID != plainTrack.ID {
		t.Errorf("existing-library automatic hint picked %q, want plain track %q",
			playedLegacy.SelectedSubtitleTrackID, plainTrack.ID)
	}

	gotPicks := deploy.send(http.MethodGet, picksPath, deploy.credential, nil)
	if gotPicks.status != http.StatusOK {
		t.Fatalf("reading kept pick: %d %s", gotPicks.status, gotPicks.body)
	}
	decodePicks(t, "kept pick after existing-row SDH derivation", gotPicks.body, nil, sdhTrack.ID)
}
