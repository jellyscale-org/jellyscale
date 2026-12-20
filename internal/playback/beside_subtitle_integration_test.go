//go:build integration

package playback_test

import (
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"jellyscale/internal/testenv"
)

// trackDelivery is one track's place in a Play answer.
type trackDelivery struct {
	TrackID   string  `json:"trackId"`
	Delivery  string  `json:"delivery"`
	Link      string  `json:"link"`
	FileOrder *int    `json:"fileOrder"`
	Reason    *string `json:"reason"`
}

// subtitleFilesBeside are text subtitle files named for film, in the formats and
// character sets releases come in. The French one is Windows-1252, as "café à la
// crème" is there; the Dutch one is WebVTT; the German one is ASS.
func subtitleFilesBeside(film string) map[string][]byte {
	const head = "1\n00:00:00,100 --> 00:00:01,500\n"
	const ass = "[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\nStyle: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,1,0,2,10,10,10,1\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:00.10,0:00:01.50,Default,,0,0,0,,ass beside\n"
	return map[string][]byte{
		film + ".en.srt": []byte(head + "srt beside\n"),
		film + ".fr.srt": []byte(head + "caf\xe9 \xe0 la cr\xe8me\n"),
		film + ".de.ass": []byte(ass),
		film + ".nl.vtt": []byte("WEBVTT\n\n00:00:00.100 --> 00:00:01.500\nvtt beside\n"),
	}
}

// withAC3Sound is the film with its picture copied and its sound AC-3, which a
// browser does not play.
func withAC3Sound(t *testing.T, film []byte) []byte {
	t.Helper()
	source := filepath.Join(t.TempDir(), "film.mp4")
	if err := os.WriteFile(source, film, 0o600); err != nil {
		t.Fatal(err)
	}
	return made(t, ".mkv", "-i", source, "-map", "0:v", "-map", "0:a", "-c:v", "copy", "-c:a", "ac3")
}

// A viewer who picks a text subtitle file beside the film is sent it as WebVTT in
// UTF-8, whatever its format and character set, and the film is sent as it was
// without it: the same picture in the same range, as the file and as an HLS
// copy whether or not its sound is converted. Every other file beside the film
// is still unavailable, and has no link.
func TestPlayDeliversAPickedSubtitleFileBesideTheFilmAsWebVTTAndLeavesTheFilmAsItIs(t *testing.T) {
	hdr := labelled(t, testenv.HDRFilm{Base: "pq"})
	films := map[string][]byte{"Wide Tide (2004).mp4": hdr, "Loud Tide (2004).mkv": withAC3Sound(t, hdr)}
	maps.Copy(films, subtitleFilesBeside("Wide Tide (2004)"))
	maps.Copy(films, subtitleFilesBeside("Loud Tide (2004)"))
	deploy := started(t, films)

	asFile := hevcPlayer([]string{"file", "hls"}, []string{"hdr10"}, []int{})
	overHLS := with(asFile, "delivery", []string{"hls"})
	for _, test := range []struct {
		name, film, language string
		device               map[string]any
		delivery, sound, cue string
	}{
		{"SubRip as the file", "Wide Tide", "eng", asFile, "file", "as-it-is", "srt beside"},
		{"SubRip in Windows-1252 as the file", "Wide Tide", "fra", asFile, "file", "as-it-is", "café à la crème"},
		{"ASS as the file", "Wide Tide", "deu", asFile, "file", "as-it-is", "ass beside"},
		{"WebVTT as the file", "Wide Tide", "nld", asFile, "file", "as-it-is", "vtt beside"},
		{"ASS over an HLS copy", "Wide Tide", "deu", overHLS, "hls", "as-it-is", "ass beside"},
		{"SubRip over an HLS copy with its sound converted", "Loud Tide", "eng", overHLS, "hls", "converted", "srt beside"},
	} {
		t.Run(test.name, func(t *testing.T) {
			deploy := *deploy
			deploy.t = t
			titleID := deploy.filmID(test.film)
			film := deploy.onlyVersion(titleID)
			picked := deploy.subtitleFileIn(titleID, test.language)

			var got struct {
				converted
				SelectedSubtitleTrackID string
				Subtitles               []trackDelivery
				How                     struct {
					Picture map[string]any
					Sound   map[string]any
				}
			}
			deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "subtitleTrackId": picked, "device": test.device}), http.StatusCreated, &got)
			if got.Delivery != test.delivery || got.SelectedSubtitleTrackID != picked ||
				got.How.Picture["sent"] != "as-it-is" || got.How.Picture["hdr"] != "hdr10" ||
				got.How.Picture["shown"] != "hdr10" || got.How.Picture["rangePreservation"] != "full-preservation" ||
				got.How.Sound["sent"] != test.sound {
				t.Fatalf("the film is not sent as it is with its subtitle: %+v", got)
			}
			var tracks []string
			for _, track := range film.Tracks {
				if track.Kind == "subtitle" {
					tracks = append(tracks, track.ID)
				}
			}
			if len(got.Subtitles) != len(tracks) {
				t.Fatalf("the answer lists %d subtitles, the title %d: %+v", len(got.Subtitles), len(tracks), got.Subtitles)
			}
			for at, each := range got.Subtitles {
				switch {
				case each.TrackID != tracks[at]:
					t.Errorf("subtitle %d is %s, want %s", at, each.TrackID, tracks[at])
				case each.TrackID == picked:
					if each.Delivery != "webvtt" || each.Link != got.in("subtitles/selected.vtt") || each.FileOrder != nil || each.Reason != nil {
						t.Errorf("the picked file is %+v, want WebVTT at its link, with no place in the file and no reason", each)
					}
				case each.Delivery != "unavailable" || each.Link != "" || each.FileOrder != nil || each.Reason == nil || *each.Reason != "not-yet":
					t.Errorf("a file not picked is %+v, want unavailable, not-yet, with no link", each)
				}
			}

			text := fetch(t, deploy.base, got.in("subtitles/selected.vtt"), nil)
			body := string(text.body)
			if text.status != http.StatusOK || text.header.Get("Content-Type") != "text/vtt" || !utf8.Valid(text.body) ||
				!strings.HasPrefix(body, "WEBVTT") || !strings.Contains(body, "00:00:00.100 --> 00:00:01.500") || !strings.Contains(body, test.cue) {
				t.Errorf("the subtitle: %d %v %q", text.status, text.header, text.body)
			}
			if ended := deploy.end(deploy.credential, got.ID); ended.status != http.StatusNoContent {
				t.Fatalf("end playback: %d %q", ended.status, ended.body)
			}
		})
	}
}

// subtitleFileIn is the id of the subtitle file beside the title's film that is
// in the language.
func (deploy *rig) subtitleFileIn(titleID, language string) string {
	deploy.t.Helper()
	film := deploy.onlyVersion(titleID)
	for _, track := range film.Tracks {
		if track.Kind == "subtitle" && track.Beside && track.Language == language {
			return track.ID
		}
	}
	deploy.t.Fatalf("the film has no subtitle file beside it in %q: %+v", language, film.Tracks)
	return ""
}

// A subtitle file that is no subtitle is found out by the viewer who picks it: at
// its link the track can't be had, and a pick of it is refused from then on, while
// the good file beside the same film is still sent.
func TestAPickedSubtitleFileThatIsNoSubtitleIsRefusedAtItsLinkAndThenAtPlay(t *testing.T) {
	films := map[string][]byte{"Odd Tide (2004).mkv": clip(t, ".mkv", "navy", 180)}
	maps.Copy(films, subtitleFilesBeside("Odd Tide (2004)"))
	films["Odd Tide (2004).en.srt"] = []byte("this is not a subtitle file\x00\x01\x02")
	deploy := started(t, films)
	titleID := deploy.filmID("Odd Tide")
	pick := func(id string) answer {
		return deploy.play(deploy.credential, map[string]any{"titleId": titleID, "subtitleTrackId": id, "device": phone()})
	}

	bad, good := deploy.subtitleFileIn(titleID, "eng"), deploy.subtitleFileIn(titleID, "nld")
	var got converted
	deploy.decode(pick(bad), http.StatusCreated, &got)
	wantRefused(t, "the link of a file that is no subtitle", fetch(t, deploy.base, got.in("subtitles/selected.vtt"), nil),
		http.StatusUnprocessableEntity, "track-unavailable", "choose-another")
	deploy.end(deploy.credential, got.ID)
	wantRefused(t, "a pick of the file again", pick(bad), http.StatusUnprocessableEntity, "track-unavailable", "choose-another")

	deploy.decode(pick(good), http.StatusCreated, &got)
	if text := fetch(t, deploy.base, got.in("subtitles/selected.vtt"), nil); text.status != http.StatusOK || !strings.Contains(string(text.body), "vtt beside") {
		t.Errorf("the good file beside the same film: %d %q", text.status, text.body)
	}
	deploy.end(deploy.credential, got.ID)
}
