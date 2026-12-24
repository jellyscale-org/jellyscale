//go:build integration

package playback_test

import (
	"net/http"
	"path/filepath"
	"testing"
)

// sdhTitledFilm is a 2 s H.264 MKV with an English AAC audio track titled SDH
// and unflagged English SubRip subtitles covering SDH, plain, substring, and
// negated titles.
func sdhTitledFilm(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	srt := filepath.Join(dir, "cue.srt")
	writeText(t, srt, "1\n00:00:00,100 --> 00:00:01,500\nhello\n")
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2",
		"-i", srt, "-i", srt, "-i", srt, "-i", srt,
		"-map", "0", "-map", "1", "-map", "2", "-map", "3", "-map", "4", "-map", "5",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:0", "title=SDH", "-disposition:a:0", "default",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:0", "title=English (SDH)", "-disposition:s:0", "0",
		"-metadata:s:s:1", "language=eng", "-metadata:s:s:1", "title=English", "-disposition:s:1", "0",
		"-metadata:s:s:2", "language=eng", "-metadata:s:s:2", "title=asdh", "-disposition:s:2", "0",
		"-metadata:s:s:3", "language=eng", "-metadata:s:s:3", "title=English (non-SDH)", "-disposition:s:3", "0")
}

// mp4SDHFilm writes an MP4 whose subtitle name ("English (SDH)") is exposed by
// ffprobe under tags.name rather than tags.title, with no disposition flag.
func mp4SDHFilm(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	srt := filepath.Join(dir, "cue.srt")
	writeText(t, srt, "1\n00:00:00,100 --> 00:00:01,500\nhello\n")
	return made(t, ".mp4",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2",
		"-i", srt,
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "mov_text",
		"-metadata:s:a:0", "language=eng",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:0", "title=English (SDH)", "-disposition:s:0", "0")
}

// forcedBeforeSDHFilm puts a flagged forced English subtitle ahead of an
// unflagged SDH-titled full English subtitle.
func forcedBeforeSDHFilm(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	srt := filepath.Join(dir, "cue.srt")
	writeText(t, srt, "1\n00:00:00,100 --> 00:00:01,500\nhello\n")
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2",
		"-i", srt, "-i", srt,
		"-map", "0", "-map", "1", "-map", "2", "-map", "3",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:0", "title=Forced", "-disposition:s:0", "forced",
		"-metadata:s:s:1", "language=eng", "-metadata:s:s:1", "title=English (SDH)", "-disposition:s:1", "0")
}

type sdhListedTrack struct {
	ID              string `json:"id"`
	Kind            string `json:"kind"`
	Language        string `json:"language"`
	Title           string `json:"title"`
	Forced          bool   `json:"forced"`
	HearingImpaired bool   `json:"hearingImpaired"`
}

func loadSDHTracks(t *testing.T, deploy *rig, titleID string) []sdhListedTrack {
	t.Helper()
	var details struct {
		Versions []struct {
			Tracks []sdhListedTrack `json:"tracks"`
		} `json:"versions"`
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+titleID, deploy.credential, nil), http.StatusOK, &details)
	if len(details.Versions) != 1 {
		t.Fatalf("got %d versions, want 1", len(details.Versions))
	}
	return details.Versions[0].Tracks
}

// An unflagged subtitle titled SDH is published as deaf and hard of hearing,
// loses to a plain subtitle of the same language on automatic selection,
// ignores audio tracks and negated/substring titles, and keeps stored
// hearingImpaired strictly equal to the container disposition flag.
func TestSDHTitleIsPublishedAsHearingImpairedAndLosesToPlain(t *testing.T) {
	deploy := started(t, map[string][]byte{"Quiet Harbor (2020).mkv": sdhTitledFilm(t)})
	titleID := deploy.filmID("Quiet Harbor")

	tracks := loadSDHTracks(t, deploy, titleID)
	var audioSDH, sdhTrack, plainTrack, falsePosTrack, negatedTrack sdhListedTrack
	for _, tr := range tracks {
		switch {
		case tr.Kind == "audio" && tr.Title == "SDH":
			audioSDH = tr
		case tr.Kind == "subtitle" && tr.Title == "English (SDH)":
			sdhTrack = tr
		case tr.Kind == "subtitle" && tr.Title == "English":
			plainTrack = tr
		case tr.Kind == "subtitle" && tr.Title == "asdh":
			falsePosTrack = tr
		case tr.Kind == "subtitle" && tr.Title == "English (non-SDH)":
			negatedTrack = tr
		}
	}
	if audioSDH.ID == "" || sdhTrack.ID == "" || plainTrack.ID == "" || falsePosTrack.ID == "" || negatedTrack.ID == "" {
		t.Fatalf("missing expected tracks: %+v", tracks)
	}
	if audioSDH.HearingImpaired {
		t.Errorf("audio track titled SDH %+v was misclassified as hearingImpaired", audioSDH)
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
	if negatedTrack.HearingImpaired {
		t.Errorf("negated track %+v was misclassified as hearingImpaired", negatedTrack)
	}

	// Stored hearingImpaired remains the container disposition flag (false),
	// while hearingImpairedFromTitle records only the unflagged SDH subtitle.
	if n := deploy.count(`SELECT count(*) FROM readings, jsonb_array_elements(tracks->'tracks') AS elem
		WHERE kind = 'video' AND elem->>'title' = 'English (SDH)'
			AND NOT COALESCE((elem->>'hearingImpaired')::boolean, false)
			AND COALESCE((elem->>'hearingImpairedFromTitle')::boolean, false)`); n != 1 {
		t.Errorf("probe did not store separate hearingImpairedFromTitle=true for English (SDH): got %d, want 1", n)
	}
	if n := deploy.count(`SELECT count(*) FROM readings, jsonb_array_elements(tracks->'tracks') AS elem
		WHERE kind = 'video' AND elem->>'title' IN ('English', 'asdh', 'English (non-SDH)', 'SDH')
			AND (COALESCE((elem->>'hearingImpaired')::boolean, false) OR COALESCE((elem->>'hearingImpairedFromTitle')::boolean, false))`); n != 0 {
		t.Errorf("probe set hearingImpaired or hearingImpairedFromTitle on non-SDH/audio track: got %d, want 0", n)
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

	// Simulate an existing-library row without hearingImpairedFromTitle. It must
	// still publish hearingImpaired=true from Title, prefer plain, and keep its ID.
	deploy.sql(`UPDATE readings SET tracks = jsonb_set(
		tracks, '{tracks}',
		(SELECT jsonb_agg(elem - 'hearingImpairedFromTitle')
		 FROM jsonb_array_elements(tracks->'tracks') AS elem)
	) WHERE kind = 'video'`)

	reloaded := loadSDHTracks(t, deploy, titleID)
	var reloadedSDH sdhListedTrack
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

// A full SDH subtitle beats an earlier forced subtitle of the same language on
// automatic selection.
func TestSDHFullBeatsEarlierForcedTrack(t *testing.T) {
	deploy := started(t, map[string][]byte{"Forced First (2021).mkv": forcedBeforeSDHFilm(t)})
	titleID := deploy.filmID("Forced First")
	tracks := loadSDHTracks(t, deploy, titleID)
	var forcedTrack, sdhTrack sdhListedTrack
	for _, tr := range tracks {
		switch {
		case tr.Kind == "subtitle" && tr.Forced:
			forcedTrack = tr
		case tr.Kind == "subtitle" && tr.Title == "English (SDH)":
			sdhTrack = tr
		}
	}
	if forcedTrack.ID == "" || sdhTrack.ID == "" {
		t.Fatalf("missing forced or SDH track: %+v", tracks)
	}
	if !sdhTrack.HearingImpaired {
		t.Fatalf("expected SDH track %+v to be hearingImpaired", sdhTrack)
	}

	var played struct {
		SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId":                   titleID,
		"device":                    phone(),
		"preferredSubtitleLanguage": "eng",
	}), http.StatusCreated, &played)
	if played.SelectedSubtitleTrackID != sdhTrack.ID {
		t.Errorf("automatic hint picked forced %q instead of full SDH %q",
			played.SelectedSubtitleTrackID, sdhTrack.ID)
	}
}

// An MP4 whose SDH name lives only in tags.name is flagged at probe time,
// re-read from a legacy reader-7 row by reader 8 without changing its track ID,
// and keeps its saved track pick playable.
func TestLegacyMP4SDHNameReReadKeepsTrackIDAndKeptPick(t *testing.T) {
	deploy := started(t, map[string][]byte{"Named MP4 (2022).mp4": mp4SDHFilm(t)})
	titleID := deploy.filmID("Named MP4")

	tracks := loadSDHTracks(t, deploy, titleID)
	var sub sdhListedTrack
	for _, tr := range tracks {
		if tr.Kind == "subtitle" {
			sub = tr
		}
	}
	if sub.ID == "" {
		t.Fatalf("missing MP4 subtitle track: %+v", tracks)
	}
	if !sub.HearingImpaired {
		t.Fatalf("MP4 tags.name SDH subtitle %+v was not published as hearingImpaired", sub)
	}
	if n := deploy.count(`SELECT count(*) FROM readings, jsonb_array_elements(tracks->'tracks') AS elem
		WHERE kind = 'video' AND elem->>'kind' = 'subtitle'
			AND COALESCE(elem->>'title', '') = ''
			AND NOT COALESCE((elem->>'hearingImpaired')::boolean, false)
			AND COALESCE((elem->>'hearingImpairedFromTitle')::boolean, false)`); n != 1 {
		t.Fatalf("expected MP4 tags.name probe to store hearingImpaired=false and hearingImpairedFromTitle=true: got %d", n)
	}

	picksPath := "/api/v1/titles/" + titleID + "/track-picks"
	if res := deploy.send(http.MethodPut, picksPath, deploy.credential, map[string]any{
		"subtitleTrackId": sub.ID,
	}); res.status != http.StatusOK {
		t.Fatalf("storing kept pick: %d %s", res.status, res.body)
	}

	// Reset the reading to the shape reader 7 left on MP4 rows: no
	// hearingImpairedFromTitle and no title. Reader 8 must re-read it.
	deploy.sql(`UPDATE readings SET reader = 7, claimed_reader = 7, retry_at = NULL, tracks = jsonb_set(
		tracks, '{tracks}',
		(SELECT jsonb_agg(elem - 'hearingImpairedFromTitle')
		 FROM jsonb_array_elements(tracks->'tracks') AS elem)
	) WHERE kind = 'video' AND container = 'mp4'`)

	waitFor(t, "reader 8 re-read the legacy MP4 reading", func() bool {
		return deploy.count(`SELECT count(*) FROM readings WHERE kind = 'video' AND container = 'mp4' AND reader = 8 AND worker IS NULL`) == 1
	})

	reloaded := loadSDHTracks(t, deploy, titleID)
	var after sdhListedTrack
	for _, tr := range reloaded {
		if tr.Kind == "subtitle" {
			after = tr
		}
	}
	if after.ID != sub.ID {
		t.Fatalf("re-read changed MP4 subtitle track ID from %q to %q", sub.ID, after.ID)
	}
	if !after.HearingImpaired {
		t.Fatalf("re-read MP4 subtitle %+v was not published as hearingImpaired", after)
	}

	gotPicks := deploy.send(http.MethodGet, picksPath, deploy.credential, nil)
	if gotPicks.status != http.StatusOK {
		t.Fatalf("reading kept pick after re-read: %d %s", gotPicks.status, gotPicks.body)
	}
	decodePicks(t, "kept pick after MP4 re-read", gotPicks.body, nil, sub.ID)

	var played struct {
		SelectedSubtitleTrackID string `json:"selectedSubtitleTrackId"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId":         titleID,
		"device":          phone(),
		"subtitleTrackId": sub.ID,
	}), http.StatusCreated, &played)
	if played.SelectedSubtitleTrackID != sub.ID {
		t.Errorf("Play selected %q, want kept MP4 subtitle %q", played.SelectedSubtitleTrackID, sub.ID)
	}
}
