//go:build integration

package playback_test

import (
	"net/http"
	"strings"
	"testing"
)

// A film whose sound and file type a device can't play is sent with its own
// picture, packet for packet, and its sound converted to stereo AAC; the answer
// says what was converted and why, and that the sound lost channels. A film
// whose sound it plays keeps it as it is. A film it plays as it is is still a
// file.
func TestAFilmWhoseSoundOrFileTheDeviceCannotPlayIsSentWithItsOwnPicture(t *testing.T) {
	loud := surround(t, ".mkv", "maroon", 6)
	deploy := started(t, map[string][]byte{
		"Loud Tide (2004).mkv":  loud,
		"Soft Tide (2004).mkv":  stereo(t, ".mkv", "olive", 6),
		"Plain Tide (2004).mp4": stereo(t, ".mp4", "navy", 6),
	})
	titleID := deploy.filmID("Loud Tide")
	film := deploy.onlyVersion(titleID)
	sound := film.Tracks[0].ID

	var got map[string]any
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()}), http.StatusCreated, &got)
	playing := converted{ID: got["id"].(string), Link: got["link"].(string), Delivery: got["delivery"].(string)}
	if !hlsLink.MatchString(playing.Link) {
		t.Fatalf("the link %q: want the playback's playlist", playing.Link)
	}
	for _, field := range []string{"id", "link", "fileStartMs", "startMs", "streamStartMs", "lengthMs"} {
		if _, ok := got[field]; !ok {
			t.Errorf("the answer has no %s", field)
		}
		delete(got, field)
	}
	same(t, "the answer", got, `{"titleId":"`+titleID+`","versionId":"`+film.ID+`","chosen":null,
		"delivery":"hls","mimeType":"application/vnd.apple.mpegurl",
		"how":{"as":"converted","picture":{"sent":"as-it-is","codec":"h264","width":320,"height":180,"hdr":"sdr","shown":"sdr","rangePreservation":"full-preservation"},
			"sound":{"sent":"converted","codec":"aac","channels":2,"filmCodec":"ac3","filmChannels":6},
			"container":{"sent":"converted"},"why":["container-not-played","sound-not-played","fewer-channels"]},
		"rendition":{"id":"original","delivery":"hls","picture":{"sent":"as-it-is","codec":"h264","width":320,"height":180,"hdr":"sdr","shown":"sdr","rangePreservation":"full-preservation"}},
		"audio":[{"trackId":"`+sound+`","delivery":"in-stream","fileOrder":null,"reason":null}],
		"subtitles":[],"reportEveryMs":10000,"endsAfterSilenceMs":120000}`)

	stream := deploy.whole(playing)
	if want, sent := probed(t, loud, "v:0", "packet=size,flags"), probed(t, stream, "v:0", "packet=size,flags"); sent != want {
		t.Errorf("the picture sent is not the film's own, packet for packet:\n sent %.200s\nwant %.200s", sent, want)
	}
	if sent := probed(t, stream, "a:0", "stream=codec_name,channels"); sent != "aac,2" {
		t.Errorf("the sound sent is %s, want aac,2", sent)
	}

	var soft struct {
		How map[string]any `json:"how"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": deploy.filmID("Soft Tide"), "device": mp4Browser()}), http.StatusCreated, &soft)
	same(t, "a film whose sound the device plays", soft.How, `{"as":"converted",
		"picture":{"sent":"as-it-is","codec":"h264","width":320,"height":180,"hdr":"sdr","shown":"sdr","rangePreservation":"full-preservation"},
		"sound":{"sent":"as-it-is","codec":"aac","channels":2,"filmCodec":"aac","filmChannels":2},
		"container":{"sent":"converted"},"why":["container-not-played"]}`)

	plain := deploy.played(deploy.credential, map[string]any{"titleId": deploy.filmID("Plain Tide"), "device": mp4Browser()})
	if !mp4Link.MatchString(plain.Link) {
		t.Errorf("a film the device plays as it is: link %q, want the file", plain.Link)
	}
}

// A device that declares E-AC-3 over HLS gets its converted sound as E-AC-3
// with the film's channels, named ec-3 in the playlist, instead of stereo
// AAC: the first declared format that takes the sound, never an undeclared
// one. The answer says so, and no channels were lost.
func TestASoundbarDeviceGetsSurroundSoundConverted(t *testing.T) {
	deploy := started(t, map[string][]byte{"Loud Tide (2004).mkv": surround(t, ".mkv", "maroon", 6)})
	device := with(mp4Browser(), "audio", []map[string]any{
		{"codec": "eac3", "maxChannels": 6},
		{"codec": "aac", "maxChannels": 2},
	})
	var got struct {
		Link string `json:"link"`
		How  struct {
			Sound struct {
				Sent     string `json:"sent"`
				Codec    string `json:"codec"`
				Channels int    `json:"channels"`
			} `json:"sound"`
			Why []string `json:"why"`
		} `json:"how"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": deploy.filmID("Loud Tide"), "device": device}), http.StatusCreated, &got)
	if got.How.Sound.Sent != "converted" || got.How.Sound.Codec != "eac3" || got.How.Sound.Channels != 6 {
		t.Errorf("the sound sent is %+v, want converted eac3 with 6 channels", got.How.Sound)
	}
	if strings.Join(got.How.Why, ",") != "container-not-played,sound-not-played" {
		t.Errorf("why %v, want the container and the sound, no channels lost", got.How.Why)
	}
	master := fetch(t, deploy.base, got.Link, nil)
	if !strings.Contains(string(master.body), `ec-3`) {
		t.Errorf("the master playlist %q does not name ec-3", master.body)
	}
	playing := converted{Link: got.Link}
	if sent := probed(t, deploy.whole(playing), "a:0", "stream=codec_name,channels"); sent != "eac3,6" {
		t.Errorf("the sound sent is %s, want eac3,6", sent)
	}
}

// A version asked for plays converted even where another version of the title
// plays as it is; with none asked for, the one that plays as it is is chosen.
// A player that named the version in cannotPlay is sent it re-encoded, never
// with its picture copied, and is told the device failed on it.
func TestTheVersionAskedForPlaysConvertedBesideOneThatPlaysAsItIs(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Twin Tide (2004) - 720p.mkv": surround(t, ".mkv", "teal", 4),
		"Twin Tide (2004) - 480p.mp4": clip(t, ".mp4", "blue", 480),
	})
	titleID := deploy.filmID("Twin Tide")
	cut := deploy.versionOfHeight(titleID, 180)
	plain := deploy.versionOfHeight(titleID, 480)

	asked := deploy.playedConverted(map[string]any{"titleId": titleID, "versionId": cut, "device": mp4Browser()})
	if asked.VersionID != cut {
		t.Errorf("the cut asked for: played %s, want %s", asked.VersionID, cut)
	}
	chosen := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()})
	if chosen.VersionID != plain || !mp4Link.MatchString(chosen.Link) {
		t.Errorf("none asked for: played %s at %s, want %s as it is", chosen.VersionID, chosen.Link, plain)
	}

	failedOn := with(mp4Browser(), "cannotPlay", []map[string]any{{"versionId": cut, "trackId": nil}})
	var again struct {
		VersionID string `json:"versionId"`
		Chosen    any    `json:"chosen"`
		How       struct {
			Picture struct {
				Sent string `json:"sent"`
			} `json:"picture"`
			Why []string `json:"why"`
		} `json:"how"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "versionId": cut, "device": failedOn}), http.StatusCreated, &again)
	if again.VersionID != cut {
		t.Errorf("a cut the player failed on: played %s, want the same cut", again.VersionID)
	}
	same(t, "a cut the player failed on: chosen", again.Chosen, `null`)
	if again.How.Picture.Sent != "re-encoded" {
		t.Errorf("a cut the player failed on: picture sent %q, want re-encoded", again.How.Picture.Sent)
	}
	if strings.Join(again.How.Why, ",") != "container-not-played,failed-on-device,sound-not-played,fewer-channels" {
		t.Errorf("a cut the player failed on: why %v, want the container, the failure, and the sound", again.How.Why)
	}
}

// Firefox, known by its User-Agent, plays an MP4 whose clock starts late, or
// whose picture starts after its sound, out of step. Given hls, it gets each as
// a stream of its own picture, told why; without, it is refused.
// The late picture is made with -fps_mode vfr: without it ffmpeg 6.1 fills the
// wait with repeats of the first frame, and the picture starts with the sound.
func TestFirefoxGetsTheMP4sItMisreadsAsAStreamOfTheirOwnPicture(t *testing.T) {
	lateClock := made(t, ".mp4", "-f", "lavfi", "-i", "color=c=olive:size=320x180:rate=24:duration=4",
		"-f", "lavfi", "-i", "sine=duration=4", "-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "aac", "-output_ts_offset", "2")
	latePicture := made(t, ".mp4", "-f", "lavfi", "-i", "sine=duration=4",
		"-itsoffset", "0.5", "-f", "lavfi", "-i", "color=c=purple:size=320x180:rate=24:duration=3",
		"-map", "1:v", "-map", "0:a", "-fps_mode", "vfr", "-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-c:a", "aac")
	deploy := started(t, map[string][]byte{"Late Tide (2004).mp4": lateClock, "Slow Tide (2004).mp4": latePicture})
	const firefox = "Mozilla/5.0 (X11; Linux x86_64; rv:159.0) Gecko/20100101 Firefox/159.0"
	for _, name := range []string{"Late Tide", "Slow Tide"} {
		titleID := deploy.filmID(name)
		var got struct {
			Delivery string `json:"delivery"`
			How      struct {
				Container map[string]any `json:"container"`
				Why       []string       `json:"why"`
			} `json:"how"`
		}
		deploy.decode(deploy.playAs(firefox, map[string]any{"titleId": titleID, "device": mp4Browser()}), http.StatusCreated, &got)
		if got.Delivery != "hls" || asJSON(t, got.How.Why) != `["player-misreads-file"]` || got.How.Container["sent"] != "converted" {
			t.Errorf("%s in Firefox: %+v, want a stream, its file repackaged because the player misreads it", name, got)
		}
		noHLS := with(mp4Browser(), "delivery", []string{"file"})
		wantRefused(t, name+" in Firefox without hls", deploy.playAs(firefox, map[string]any{"titleId": titleID, "device": noHLS}),
			http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
	}
}
