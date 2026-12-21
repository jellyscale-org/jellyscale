//go:build integration

package playback_test

import (
	"context"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/media"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// pictured is an MKV with one sound track and three subtitle tracks: SubRip, then
// two picture subtitles, English, which a text track can be read from, and Japanese,
// which none can.
func pictured(t *testing.T) []byte {
	t.Helper()
	folder := t.TempDir()
	text, pictures := filepath.Join(folder, "cues.srt"), filepath.Join(folder, "cues.sup")
	writeText(t, text, "1\n00:00:00,100 --> 00:00:01,500\nwritten\n")
	writeText(t, pictures, string(testenv.PGS(320, 180, testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20})))
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2", "-f", "lavfi", "-i", "sine=duration=2",
		"-i", text, "-f", "sup", "-i", pictures, "-f", "sup", "-i", pictures,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-map", "3:s", "-map", "4:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=eng", "-metadata:s:s:2", "language=jpn")
}

// subtitleTrack is the id of the title's one version's subtitle track of the codec and
// language.
func (deploy *rig) subtitleTrack(titleID, codec, language string) string {
	deploy.t.Helper()
	var details struct {
		Versions []struct {
			Tracks []struct{ ID, Kind, Codec, Language string }
		}
	}
	deploy.decode(deploy.send(http.MethodGet, "/api/v1/titles/"+titleID, deploy.credential, nil), http.StatusOK, &details)
	for _, each := range details.Versions {
		for _, track := range each.Tracks {
			if track.Kind == "subtitle" && track.Codec == codec && track.Language == language {
				return track.ID
			}
		}
	}
	deploy.t.Fatalf("the title has no %s subtitle in %q: %+v", codec, language, details)
	return ""
}

// planned is the copy and the token the stored plan of a playback holds.
func (deploy *rig) planned(playbackID string) (copyID, token string) {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	if err := conn.QueryRow(context.Background(), `SELECT plan->>'copyId', plan->>'token' FROM playbacks WHERE id = $1::uuid`, playbackID).Scan(&copyID, &token); err != nil {
		deploy.t.Fatal(err)
	}
	return copyID, token
}

// recognised is the text a worker reads from the English picture subtitle.
const recognised = "WEBVTT\n\n00:00.200 --> 00:01.200\nrecognised words\n"

// The picture subtitle's stream in pictured: the picture, the sound, SubRip, then it.
const englishPictureStream = 3

// A viewer who picks the text track read from a picture subtitle of the film is
// sent it as WebVTT at a link of its own, and the film as it is without the pick,
// as the file and as an HLS copy. The link sends what the worker stored for that
// copy, and is refused once the copy has changed; no pick ever asks for it to be
// made, writes a kept pick, or names a track the film has no reader for.
func TestAPickedTextTrackReadFromAPictureSubtitleIsSentAsWebVTTAtItsLink(t *testing.T) {
	deploy := started(t, map[string][]byte{"Pictured Tide (2004).mkv": pictured(t)})
	titleID := deploy.filmID("Pictured Tide")
	english := deploy.subtitleTrack(titleID, "hdmv_pgs_subtitle", "eng")
	picked := english + ".ocr"

	for _, test := range []struct {
		name, delivery string
		device         map[string]any
	}{
		{"as the file", "file", phone()},
		{"over an HLS copy", "hls", mp4Browser()},
	} {
		t.Run(test.name, func(t *testing.T) {
			deploy := *deploy
			deploy.t = t
			type answered struct {
				converted
				SelectedSubtitleTrackID string
				Subtitles               []answeredTrack
				How                     map[string]any
			}
			play := func(request map[string]any) answered {
				t.Helper()
				var got answered
				deploy.decode(deploy.play(deploy.credential, with(request, "device", test.device)), http.StatusCreated, &got)
				return got
			}
			without := play(map[string]any{"titleId": titleID})
			deploy.end(deploy.credential, without.ID)
			got := play(map[string]any{"titleId": titleID, "subtitleTrackId": picked})
			if got.Delivery != test.delivery || got.VersionID != without.VersionID || got.SelectedSubtitleTrackID != picked || !reflect.DeepEqual(got.How, without.How) {
				t.Fatalf("the film is not sent as it is without the pick: %+v, without: %+v", got, without)
			}
			want := append(slices.Clone(without.Subtitles), answeredTrack{TrackID: picked, Delivery: "webvtt", Link: got.in("subtitles/selected.vtt")})
			if !reflect.DeepEqual(got.Subtitles, want) {
				t.Fatalf("the subtitles are\n%+v\nwant every subtitle of the film as without the pick, then the picked one as WebVTT at its link:\n%+v", got.Subtitles, want)
			}
			if deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1::uuid AND (plan->>'revision')::int = $2 AND (plan->>'derived')::boolean
				AND (plan->>'webVtt')::int = $3`, got.ID, playbacks.PlanRevision, englishPictureStream) != 1 {
				t.Errorf("the plan stored for the playback is not the derived one of stream %d, of revision %d", englishPictureStream, playbacks.PlanRevision)
			}
			if jobs := deploy.count(`SELECT count(*) FROM subtitle_jobs WHERE key LIKE '%.ocr%'`); jobs != 0 {
				t.Errorf("a pick queued %d jobs to read the picture subtitle: only an ask for its link does", jobs)
			}

			// The ask, once the worker has put the text it read where it puts it.
			copyID, token := deploy.planned(got.ID)
			key := subtitles.DerivedKey(media.Source{ID: copyID, ETag: token}, englishPictureStream)
			if err := store.NewPosix(deploy.madePath()).Put(context.Background(), key, strings.NewReader(recognised)); err != nil {
				t.Fatal(err)
			}
			text := fetch(t, deploy.base, got.in("subtitles/selected.vtt"), nil)
			if text.status != http.StatusOK || text.header.Get("Content-Type") != "text/vtt" || string(text.body) != recognised {
				t.Errorf("the link: %d %v %q, want the text the worker stored", text.status, text.header, text.body)
			}
			if jobs := deploy.count(`SELECT count(*) FROM subtitle_jobs WHERE key LIKE '%.ocr%'`); jobs != 0 {
				t.Errorf("an ask for text that is stored queued %d jobs", jobs)
			}

			// A copy that has changed since the pick is not read for it.
			deploy.sql(`UPDATE playbacks SET plan = jsonb_set(plan, '{token}', to_jsonb($2::text)) WHERE id = $1::uuid`, got.ID, token+"-changed")
			wantRefused(t, "the link of a copy that has changed", fetch(t, deploy.base, got.in("subtitles/selected.vtt"), nil),
				http.StatusUnprocessableEntity, "track-unavailable", "choose-another")
			deploy.end(deploy.credential, got.ID)
		})
	}

	t.Run("ids that name no such track", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		before := deploy.count("SELECT count(*) FROM playbacks")
		for name, id := range map[string]string{
			"a picture subtitle with no reader": deploy.subtitleTrack(titleID, "hdmv_pgs_subtitle", "jpn") + ".ocr",
			"a text track":                      deploy.subtitleTrack(titleID, "subrip", "eng") + ".ocr",
			"a track once more":                 picked + ".ocr",
		} {
			wantRefused(t, name, deploy.play(deploy.credential, map[string]any{"titleId": titleID, "subtitleTrackId": id, "device": phone()}),
				http.StatusNotFound, "track-not-found", "reload")
		}
		if after := deploy.count("SELECT count(*) FROM playbacks"); after != before {
			t.Errorf("refused picks left %d playbacks", after-before)
		}
	})

	t.Run("a kept pick", func(t *testing.T) {
		deploy := *deploy
		deploy.t = t
		if kept := deploy.count("SELECT count(*) FROM profile_track_picks"); kept != 0 {
			t.Fatalf("playing with the pick kept %d picks", kept)
		}
		path := "/api/v1/titles/" + titleID + "/track-picks"
		for _, request := range []struct{ method, body string }{{http.MethodPut, picked}, {http.MethodGet, ""}} {
			var kept struct{ SubtitleTrackID *string }
			var body any
			if request.body != "" {
				body = map[string]any{"audioTrackId": nil, "subtitleTrackId": request.body}
			}
			deploy.decode(deploy.send(request.method, path, deploy.credential, body), http.StatusOK, &kept)
			if kept.SubtitleTrackID == nil || *kept.SubtitleTrackID != picked {
				t.Errorf("%s %s kept %v, want the id as it is", request.method, path, kept.SubtitleTrackID)
			}
		}
	})
}
