//go:build integration

package playback_test

import (
	"net/http"
	"regexp"
	"slices"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// webmFilm is a 2 s AV1 and Opus WebM, ending in extension.
func webmFilm(t *testing.T, extension string, args ...string) []byte {
	t.Helper()
	return made(t, extension, append([]string{"-f", "lavfi", "-i", "color=c=maroon:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libsvtav1", "-preset", "10", "-c:a", "libopus", "-f", "webm"}, args...)...)
}

// quickTimeFilm is a 2 s H.264 and AAC QuickTime file, its brand qt.
func quickTimeFilm(t *testing.T, args ...string) []byte {
	t.Helper()
	return made(t, ".mov", append([]string{"-f", "lavfi", "-i", "color=c=orange:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac"}, args...)...)
}

func listing(containers ...string) map[string]any {
	return with(phone(), "file", map[string]any{"containers": containers, "choosesAudio": true, "subtitlesByContainer": map[string][]string{}})
}

// Criterion 2. A WebM plays as it is on a device that lists webm or mkv, and a
// QuickTime film on one that lists mov or mp4, each told as what the file is
// whatever its name; a device that lists neither is refused with a reason.
func TestAWebMOrQuickTimeFilmPlaysOnTheDevicesThatPlayThatKind(t *testing.T) {
	webm, quickTime := webmFilm(t, ".webm"), quickTimeFilm(t)
	deploy := started(t, map[string][]byte{"Web Tide (2004).mkv": webm, "Quick Tide (2004).mp4": quickTime})
	for _, film := range []struct {
		name, link, mimeType string
		content              []byte
		plays, refused       []string
	}{
		{"Web Tide", `/film\.webm$`, "video/webm", webm, []string{"webm", "mkv"}, []string{"mp4", "mov"}},
		{"Quick Tide", `/film\.mov$`, "video/quicktime", quickTime, []string{"mov", "mp4"}, []string{"mkv", "webm"}},
	} {
		titleID := deploy.filmID(film.name)
		for _, container := range film.plays {
			var got struct {
				Link     string `json:"link"`
				MimeType string `json:"mimeType"`
			}
			deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": listing(container)}), http.StatusCreated, &got)
			if !regexp.MustCompile(film.link).MatchString(got.Link) || got.MimeType != film.mimeType {
				t.Errorf("%s on a device listing %s: the link %q of type %q, want one matching %s of type %s",
					film.name, container, got.Link, got.MimeType, film.link, film.mimeType)
			}
			wantSentAsItIs(t, film.name, deploy.base, got.Link, film.content, film.mimeType)
		}
		for _, container := range film.refused {
			wantRefused(t, film.name+" on a device listing "+container,
				deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": listing(container)}),
				http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
		}
	}
}

// playedAs is what a check compares of a film before and after it is read again.
type playedAs struct {
	versionID, link, mimeType string
	trackIDs                  []string
	lengthMs, startMs         int64
}

func (deploy *rig) playedAs(titleID string) playedAs {
	deploy.t.Helper()
	var got struct {
		VersionID string `json:"versionId"`
		Link      string `json:"link"`
		MimeType  string `json:"mimeType"`
		LengthMs  int64  `json:"lengthMs"`
		StartMs   int64  `json:"startMs"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": phone()}), http.StatusCreated, &got)
	found := playedAs{versionID: got.VersionID, link: regexp.MustCompile(`[^/]*$`).FindString(got.Link), mimeType: got.MimeType,
		lengthMs: got.LengthMs, startMs: got.StartMs}
	for _, track := range deploy.onlyVersion(titleID).Tracks {
		found.trackIDs = append(found.trackIDs, track.ID)
	}
	return found
}

// Criterion 1. Films read before the server told WebM and QuickTime apart, and
// a Matroska film whose clock starts late read before its length was its
// picture's, are read again with nothing for the operator to do. Each keeps its
// version, its tracks and the viewer's place, plays while it waits, and is then
// told as what it is, as long as it is.
func TestFilmsReadBeforeAreReadAgainAndToldAsWhatTheyAre(t *testing.T) {
	late := made(t, ".mkv", "-f", "lavfi", "-i", "color=c=olive:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-output_ts_offset", "2")
	wide := made(t, ".mkv", "-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-vf", "setsar=2", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
	deploy := started(t, map[string][]byte{
		"Web Tide (2004).webm":    webmFilm(t, ".webm"),
		"Quick Tide (2004).mov":   quickTimeFilm(t),
		"Late Tide (2004).mkv":    late,
		"Wide Tide (2004).mkv":    wide,
		"Current Tide (2004).mkv": clip(t, ".mkv", "olive", 180),
	})
	names := []string{"Web Tide", "Quick Tide", "Late Tide", "Wide Tide"}
	before := map[string]playedAs{}
	for _, name := range names {
		titleID := deploy.filmID(name)
		started := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
		deploy.reached(deploy.credential, started.ID, started.StartMs+1_000)
		before[name] = deploy.playedAs(titleID)
	}

	// As the earlier reader stored them: WebM as Matroska, QuickTime as MP4, a
	// late Matroska as long as where it ends, and a non-square picture without
	// its pixel shape. A film already read at this version keeps its reading.
	servertest.RunSQL(t, deploy.db.Name, `UPDATE readings SET reader = 2, claimed_reader = 2,
		container = CASE container WHEN 'webm' THEN 'mkv' WHEN 'mov' THEN 'mp4' ELSE container END,
		length_ms = CASE WHEN container = 'mkv' AND start_ms > 1000 THEN length_ms + start_ms ELSE length_ms END,
		tracks = jsonb_set(tracks, '{picture}', (tracks->'picture') - 'sampleAspectRatio')
		WHERE kind = 'video'`)
	servertest.RunSQL(t, deploy.db.Name, `UPDATE readings SET reader = 8, claimed_reader = 8,
		tracks = tracks || '{"kept":"yes"}'::jsonb
		WHERE media_source_id IN (SELECT id FROM media_sources WHERE store_key LIKE 'Current Tide%')`)
	for _, name := range names {
		if got := deploy.play(deploy.credential, map[string]any{"titleId": deploy.filmID(name), "device": phone()}); got.status != http.StatusCreated {
			t.Errorf("%s while it waits to be read again: %d %s, want it to play", name, got.status, got.body)
		}
	}
	servertest.WaitUntil(t, "the films read again", func() bool {
		return deploy.count("SELECT count(*) FROM readings WHERE kind = 'video' AND (reader < 8 OR worker IS NOT NULL)") == 0
	})

	if n := deploy.count(`SELECT count(*) FROM readings WHERE tracks->'picture'->>'sampleAspectRatio' = '2'`); n != 1 {
		t.Errorf("%d readings carry the non-square picture's pixel shape after being read again, want 1", n)
	}
	if n := deploy.count(`SELECT count(*) FROM readings WHERE tracks->>'kept' = 'yes'`); n != 1 {
		t.Errorf("the film already read at the current version was read again: kept marker seen %d times", n)
	}

	want := map[string][2]string{"Web Tide": {"film.webm", "video/webm"}, "Quick Tide": {"film.mov", "video/quicktime"},
		"Late Tide": {"film.mkv", "video/x-matroska"}, "Wide Tide": {"film.mkv", "video/x-matroska"}}
	for _, name := range names {
		after := deploy.playedAs(deploy.filmID(name))
		if after.link != want[name][0] || after.mimeType != want[name][1] {
			t.Errorf("%s read again is sent as %s of type %s, want %s of type %s", name, after.link, after.mimeType, want[name][0], want[name][1])
		}
		was := before[name]
		if after.versionID != was.versionID || !slices.Equal(after.trackIDs, was.trackIDs) {
			t.Errorf("%s read again is version %s with tracks %v, want %s with %v", name, after.versionID, after.trackIDs, was.versionID, was.trackIDs)
		}
		if after.lengthMs != was.lengthMs || after.startMs != was.startMs {
			t.Errorf("%s read again lasts %d ms and starts at %d, want %d and the place %d", name, after.lengthMs, after.startMs, was.lengthMs, was.startMs)
		}
	}
}
