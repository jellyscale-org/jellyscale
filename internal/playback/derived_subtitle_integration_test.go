//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"jellyscale/internal/media"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// picturedFilm is an MKV with one sound track and three subtitle tracks: SubRip, then
// two picture subtitles, English, which a text track can be read from, and Japanese,
// which none can. Made once per run: its inputs are files, which the fixture cache
// of testenv does not keep.
var picturedFilm = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "jellyscale-playback-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	text, pictures, out := filepath.Join(dir, "cues.srt"), filepath.Join(dir, "cues.sup"), filepath.Join(dir, "film.mkv")
	if err := os.WriteFile(text, []byte("1\n00:00:00,100 --> 00:00:01,500\nwritten\n"), 0o600); err != nil {
		return nil, err
	}
	if err := os.WriteFile(pictures, testenv.PGS(320, 180, testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20}), 0o600); err != nil {
		return nil, err
	}
	output, err := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2", "-f", "lavfi", "-i", "sine=duration=2",
		"-i", text, "-f", "sup", "-i", pictures, "-f", "sup", "-i", pictures,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-map", "3:s", "-map", "4:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=eng", "-metadata:s:s:2", "language=jpn", out).CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg: %v: %s", err, output)
	}
	return os.ReadFile(out)
})

func pictured(t *testing.T) []byte {
	t.Helper()
	film, err := picturedFilm()
	if err != nil {
		t.Fatal(err)
	}
	return film
}

// reading is the reader of picture subtitles of a worker that finds the same words in
// every picture, or none if text is empty, and counts the pictures it is given.
type reading struct {
	text  string
	given atomic.Int64
}

func (*reading) Check(string) error { return nil }

func (r *reading) Read(_ context.Context, _ string, pictures [][]byte) ([]string, error) {
	r.given.Add(int64(len(pictures)))
	return slices.Repeat([]string{r.text}, len(pictures)), nil
}

// answeredPlay is what a play answers of the film and its subtitles.
type answeredPlay struct {
	converted
	SelectedSubtitleTrackID string
	Subtitles               []answeredTrack
	How                     map[string]any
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

// derivationJobs counts the jobs that read a text track from a picture subtitle.
const derivationJobs = `SELECT count(*) FROM subtitle_jobs WHERE key LIKE '%.ocr%'`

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
			play := func(request map[string]any) answeredPlay {
				t.Helper()
				var got answeredPlay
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
				AND (plan->>'webVtt')::int = $3`, got.ID, playbacks.DerivedPlanRevision, englishPictureStream) != 1 {
				t.Errorf("the plan stored for the playback is not the derived one of stream %d, of revision %d", englishPictureStream, playbacks.DerivedPlanRevision)
			}
			if jobs := deploy.count(derivationJobs); jobs != 0 {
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
			if jobs := deploy.count(derivationJobs); jobs != 0 {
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

// The first ask for the link of a text track that has not been read yet has a
// worker read the picture subtitle, and is answered with what it read; the ask
// after it is answered from the store, and queues nothing.
func TestTheFirstAskForATextTrackReadFromAPictureSubtitleIsAnsweredWithWhatAWorkerReadsAndTheNextFromTheStore(t *testing.T) {
	deploy := started(t, map[string][]byte{"Pictured Tide (2004).mkv": pictured(t)},
		withOptions(rigOptions{pictures: &reading{text: "recognised words"}}))
	titleID := deploy.filmID("Pictured Tide")
	picked := deploy.subtitleTrack(titleID, "hdmv_pgs_subtitle", "eng") + ".ocr"
	var got answeredPlay
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "subtitleTrackId": picked, "device": phone()}), http.StatusCreated, &got)
	if jobs := deploy.count(derivationJobs); jobs != 0 {
		t.Fatalf("the pick queued %d jobs to read the picture subtitle: only an ask for its link does", jobs)
	}

	var first []byte
	for _, ask := range []string{"the first ask", "the ask after it"} {
		text := fetch(t, deploy.base, got.in("subtitles/selected.vtt"), nil)
		if text.status != http.StatusOK || text.header.Get("Content-Type") != "text/vtt" ||
			!bytes.HasPrefix(text.body, []byte("WEBVTT")) || !bytes.Contains(text.body, []byte("recognised words")) {
			t.Fatalf("%s: %d %v %q, want the words the worker read, as WebVTT", ask, text.status, text.header, text.body)
		}
		if first == nil {
			first = text.body
		} else if !bytes.Equal(text.body, first) {
			t.Errorf("%s: %q, want the text of the first ask, from the store", ask, text.body)
		}
		if jobs := deploy.count(derivationJobs + ` AND kind = 'track' AND state = 'done'`); jobs != 1 {
			t.Errorf("%s: %d jobs have read the picture subtitle, want the one the first ask queued", ask, jobs)
		}
		if jobs := deploy.count(derivationJobs); jobs != 1 {
			t.Errorf("%s: %d jobs read the picture subtitle, want 1", ask, jobs)
		}
	}
}

// A text track that a worker finds nothing to read in is refused to its asks, for
// good, and the picture subtitle it was to be read from stays listed and is
// answered as it was: the failure is the text track's alone, so a pick of the text
// track is still answered, with the link that is refused.
func TestATextTrackThatAWorkerCanReadNothingFromAPictureSubtitleIsRefusedAndTheSubtitleStaysAsItWas(t *testing.T) {
	reader := &reading{}
	deploy := started(t, map[string][]byte{"Pictured Tide (2004).mkv": pictured(t)}, withOptions(rigOptions{pictures: reader}))
	titleID := deploy.filmID("Pictured Tide")
	english := deploy.subtitleTrack(titleID, "hdmv_pgs_subtitle", "eng")
	picked := english + ".ocr"

	// What the film says of its tracks, and what a Play says of its subtitles
	// with no pick and with the picture subtitle picked as itself, which are
	// refused or answered however the film's picture subtitles are.
	shown := func() []string {
		t.Helper()
		answers := []string{asJSON(t, deploy.versions(titleID))}
		for _, request := range []map[string]any{{"titleId": titleID}, {"titleId": titleID, "subtitleTrackId": english}} {
			got := deploy.play(deploy.credential, with(request, "device", phone()))
			if got.status != http.StatusCreated {
				answers = append(answers, fmt.Sprintf("%d %s", got.status, got.body))
				continue
			}
			var played answeredPlay
			deploy.decode(got, http.StatusCreated, &played)
			deploy.end(deploy.credential, played.ID)
			answers = append(answers, asJSON(t, []any{played.Delivery, played.VersionID, played.SelectedSubtitleTrackID, played.Subtitles, played.How}))
		}
		return answers
	}
	before := shown()

	var got answeredPlay
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "subtitleTrackId": picked, "device": phone()}), http.StatusCreated, &got)
	for _, ask := range []string{"the first ask", "the ask after it"} {
		wantRefused(t, ask, fetch(t, deploy.base, got.in("subtitles/selected.vtt"), nil),
			http.StatusUnprocessableEntity, "track-unavailable", "choose-another")
		if jobs := deploy.count(derivationJobs); jobs != 1 {
			t.Errorf("%s: %d jobs read the picture subtitle, want 1: a text track found unreadable is not read again by an ask", ask, jobs)
		}
	}
	if jobs := deploy.count(derivationJobs + ` AND state = 'failed' AND permanent`); jobs != 1 {
		t.Errorf("%d jobs that read the picture subtitle failed for good, want the one", jobs)
	}
	if reader.given.Load() == 0 {
		t.Error("the worker was given no picture to read: the text track failed for another reason than the pictures having no text")
	}

	// A picture subtitle that a worker found unreadable is refused at the pick as a
	// source of text. The picture subtitle of this film is not: only the text read
	// from it failed.
	var again answeredPlay
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "subtitleTrackId": picked, "device": phone()}), http.StatusCreated, &again)
	deploy.end(deploy.credential, again.ID)

	if after := shown(); !reflect.DeepEqual(after, before) {
		t.Errorf("the film, as the viewer is told of it after the refused ask:\n%s\nwant it as before it:\n%s", strings.Join(after, "\n"), strings.Join(before, "\n"))
	}
}
