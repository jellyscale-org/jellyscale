//go:build integration

package playback_test

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"jellyscale/internal/collection/collectiontest"
	"jellyscale/internal/testenv"
)

// subtitled is an H.264 MKV with two AAC tracks, the first the default, then a
// SubRip and an ASS subtitle track.
func subtitled(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	srt := filepath.Join(dir, "one.srt")
	ass := filepath.Join(dir, "two.ass")
	writeText(t, srt, "1\n00:00:00,100 --> 00:00:01,500\ninside\n")
	writeText(t, ass, "[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\nStyle: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,1,0,2,10,10,10,1\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:00.10,0:00:01.50,Default,,0,0,0,,styled\n")
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=teal:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-f", "lavfi", "-i", "sine=frequency=880:duration=2",
		"-i", srt, "-i", ass,
		"-map", "0", "-map", "1", "-map", "2", "-map", "3", "-map", "4",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "copy",
		"-disposition:a:0", "default", "-disposition:a:1", "0")
}

func writeText(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// silent is a 2 s H.264 MKV with no sound track.
func silent(t *testing.T) []byte {
	t.Helper()
	return made(t, ".mkv", "-f", "lavfi", "-i", "color=c=gray:size=320x180:rate=24:duration=2", "-c:v", "libx264", "-preset", "ultrafast")
}

// startOf is where a film's own clock starts, in milliseconds, as ffprobe reads
// the file and the server keeps it. ffmpeg 6.1 starts a film with AAC at -23 ms
// for the sound's priming, and later versions at 0.
func startOf(t *testing.T, content []byte) int64 {
	t.Helper()
	path := filepath.Join(t.TempDir(), "film")
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=start_time", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	start, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil {
		t.Fatalf("ffprobe gave the start %q: %v", out, err)
	}
	return int64(start * 1000)
}

var (
	playbackID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	mkvLink    = regexp.MustCompile(`^/api/stream/v1/playbacks/[A-Za-z0-9_-]{43}/film\.mkv$`)
)

// Criterion 1. A film the device plays is answered as it is, with how it plays and
// why, every track as itself, and the timings the app reports by. A player that
// plays only a file's default audio is told why the other track can't be had, and
// a subtitle it doesn't show and one beside the film are each given a reason. A
// film with no sound plays.
func TestPlayAnswersHowAFilmThatTheDevicePlaysIsSentAsItIs(t *testing.T) {
	twin := subtitled(t)
	start := asJSON(t, startOf(t, twin))
	deploy := started(t, map[string][]byte{
		"Twin Tide (2004).mkv":    twin,
		"Twin Tide (2004).en.srt": []byte("1\n00:00:00,100 --> 00:00:01,500\nbeside\n"),
		"Quiet Tide (2004).mkv":   silent(t),
	})
	titleID := deploy.filmID("Twin Tide")
	film := deploy.onlyVersion(titleID)
	var audio, subtitles []string
	for _, track := range film.Tracks {
		if track.Kind == "audio" {
			audio = append(audio, track.ID)
			continue
		}
		subtitles = append(subtitles, track.ID)
	}
	if len(audio) != 2 || len(subtitles) != 3 {
		t.Fatalf("the fixture's film has %d audio and %d subtitle tracks, want 2 and 3", len(audio), len(subtitles))
	}

	browser := with(phone(), "file", map[string]any{"containers": []string{"mkv"}, "choosesAudio": false, "subtitlesByContainer": map[string][]string{"mkv": {"subrip"}}})
	var got map[string]any
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": browser}), http.StatusCreated, &got)
	id, _ := got["id"].(string)
	link, _ := got["link"].(string)
	if !playbackID.MatchString(id) || !mkvLink.MatchString(link) {
		t.Errorf("the playback's id %q and link %q: want a uuid, and a path holding a 43-character secret and the film's extension", id, link)
	}
	delete(got, "id")
	delete(got, "link")
	same(t, "the answer", got, `{"titleId":"`+titleID+`","versionId":"`+film.ID+`","chosen":null,
		"delivery":"file","mimeType":"video/x-matroska","lengthMs":`+asJSON(t, film.LengthMs)+`,"fileStartMs":`+start+`,"startMs":`+start+`,
		"how":{"as":"as-it-is","picture":{"sent":"as-it-is","codec":"h264","width":320,"height":180,"hdr":"sdr","shown":"sdr","rangePreservation":"full-preservation"},
			"sound":{"sent":"as-it-is"},"why":[]},
		"renditionId":"original",
		"audio":[{"trackId":"`+audio[0]+`","delivery":"in-file","fileOrder":0,"reason":null},
			{"trackId":"`+audio[1]+`","delivery":"unavailable","fileOrder":1,"reason":"player-plays-default-audio-only"}],
		"subtitles":[{"trackId":"`+subtitles[0]+`","delivery":"in-file","fileOrder":0,"reason":null},
			{"trackId":"`+subtitles[1]+`","delivery":"unavailable","fileOrder":1,"reason":"player-cannot-show"},
			{"trackId":"`+subtitles[2]+`","delivery":"unavailable","fileOrder":null,"reason":"not-yet"}],
		"reportEveryMs":10000,"endsAfterSilenceMs":120000}`)

	var quiet struct {
		Audio []any `json:"audio"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": deploy.filmID("Quiet Tide"), "device": browser}), http.StatusCreated, &quiet)
	if len(quiet.Audio) != 0 {
		t.Errorf("a film with no sound lists audio %v", quiet.Audio)
	}
}

// Criterion 1. A film is never sent as it is to a device that said it can't play
// it, can't play its default sound, or doesn't play its picture or container, and
// takes no stream:
// each is refused as one the device can't play, and the same device's plain
// statement plays it.
func TestPlayNeverSendsAsItIsWhatTheDeviceCannotPlay(t *testing.T) {
	deploy := started(t, map[string][]byte{"Lone Tide (2004).mkv": clip(t, ".mkv", "navy", 180)})
	titleID := deploy.filmID("Lone Tide")
	film := deploy.onlyVersion(titleID)
	defaultAudio := ""
	for _, track := range film.Tracks {
		if track.Kind == "audio" && track.Default {
			defaultAudio = track.ID
		}
	}
	if defaultAudio == "" {
		t.Fatal("the fixture's film has no default sound track")
	}
	cases := map[string]map[string]any{
		"the version failed on it":   with(phone(), "cannotPlay", []map[string]any{{"versionId": film.ID, "trackId": nil}}),
		"its default sound failed":   with(phone(), "cannotPlay", []map[string]any{{"versionId": film.ID, "trackId": defaultAudio}}),
		"it plays no AAC":            with(phone(), "audio", []map[string]any{{"codec": "opus", "maxChannels": 2}}),
		"it plays no H.264":          with(phone(), "video", phone()["video"].([]map[string]any)[1:]),
		"it plays no MKV":            with(phone(), "file", map[string]any{"containers": []string{"mp4"}, "choosesAudio": true, "subtitlesByContainer": map[string][]string{}}),
		"it takes no file or stream": with(phone(), "delivery", []string{}),
	}
	for name, statement := range cases {
		for _, asked := range []map[string]any{
			{"titleId": titleID, "device": statement},
			{"titleId": titleID, "versionId": film.ID, "device": statement},
		} {
			wantRefused(t, name, deploy.play(deploy.credential, asked), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
		}
	}
	deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
}

// Firefox, known by its User-Agent, is refused an MP4 or QuickTime file whose
// clock starts late, which it would play with its picture behind its sound. It
// plays an MP4 whose clock starts at zero and a late MKV, and other players play
// the late MP4 and QuickTime file.
func TestFirefoxIsRefusedOnlyAnMP4OrQuickTimeFileWhoseClockStartsLate(t *testing.T) {
	late := func(extension string) []byte {
		return made(t, extension, "-f", "lavfi", "-i", "color=c=olive:size=320x180:rate=24:duration=2",
			"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-output_ts_offset", "2")
	}
	deploy := started(t, map[string][]byte{
		"Late Tide (2004).mp4":  late(".mp4"),
		"Even Tide (2004).mp4":  clip(t, ".mp4", "navy", 180),
		"Other Tide (2004).mkv": late(".mkv"),
		"Quick Tide (2004).mov": late(".mov"),
	})
	const (
		firefox  = "Mozilla/5.0 (X11; Linux x86_64; rv:159.0) Gecko/20100101 Firefox/159.0"
		chromium = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/159.0.0.0 Safari/537.36"
		media3   = "Octave/1.0 (Linux;Android 16) AndroidXMedia3/1.11.1"
	)
	play := func(userAgent, name string) answer {
		return deploy.playAs(userAgent, map[string]any{"titleId": deploy.filmID(name), "device": phone()})
	}
	wantRefused(t, "Firefox, a late MP4", play(firefox, "Late Tide"), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
	wantRefused(t, "Firefox, a late QuickTime file", play(firefox, "Quick Tide"), http.StatusUnprocessableEntity, "device-cannot-play", "choose-another")
	for _, each := range []struct{ userAgent, name string }{
		{chromium, "Late Tide"}, {media3, "Late Tide"}, {firefox, "Even Tide"}, {firefox, "Other Tide"},
		{chromium, "Quick Tide"}, {media3, "Quick Tide"},
	} {
		if got := play(each.userAgent, each.name); got.status != http.StatusCreated {
			t.Errorf("%s, asked by %s: %d %s, want it to play", each.name, each.userAgent, got.status, got.body)
		}
	}
}

// Criterion 1. With no version named, the larger picture is chosen among the
// versions the device plays as they are; a version asked for that the device
// can't play gives way to one it can, and the answer says which was asked and
// why. HDR10+ plays on a device that shows HDR10, shown as HDR10.
func TestPlayChoosesTheLargerPictureAmongVersionsThatPlayAsTheyAre(t *testing.T) {
	hdr := filepath.Join(t.TempDir(), "hdr.mp4")
	if err := testenv.MakeHDRFilm(hdr, testenv.HDRFilm{Base: "pq", HDR10Plus: true}); err != nil {
		t.Fatal(err)
	}
	hdrContent, err := os.ReadFile(hdr)
	if err != nil {
		t.Fatal(err)
	}
	deploy := started(t, map[string][]byte{
		"Wide Tide (2004)/Wide Tide (2004) - 1080p.mkv": made(t, ".mkv", "-f", "lavfi", "-i", "color=c=red:size=1920x1080:rate=24:duration=2",
			"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libx265", "-preset", "ultrafast", "-c:a", "aac"),
		"Wide Tide (2004)/Wide Tide (2004) - 720p.mkv": clip(t, ".mkv", "green", 720),
		"Wide Tide (2004)/Wide Tide (2004) - 480p.mp4": clip(t, ".mp4", "blue", 480),
		"Bright Tide (2004).mp4":                       hdrContent,
	})
	titleID := deploy.filmID("Wide Tide")
	hevc1080 := deploy.versionOfHeight(titleID, 1080)
	h264720 := deploy.versionOfHeight(titleID, 720)
	h264480 := deploy.versionOfHeight(titleID, 480)
	hevcPlayer := with(phone(), "video", append(phone()["video"].([]map[string]any), map[string]any{
		"codec": "hevc", "profiles": []string{"main", "main-10"}, "maxLevel": 153, "maxWidth": 3840, "maxHeight": 2160,
		"maxFrameRate": 60, "interlaced": false, "ranges": []string{"sdr", "hdr10"}, "dolbyVisionProfiles": []int{}}))

	cases := []struct {
		name        string
		request     map[string]any
		wantVersion string
		wantChosen  string
	}{
		{"none named, no HEVC", map[string]any{"device": phone()}, h264720, `null`},
		{"none named, HEVC", map[string]any{"device": hevcPlayer}, hevc1080, `null`},
		{"the smaller one named", map[string]any{"versionId": h264480, "device": phone()}, h264480, `null`},
		{"one it can't play named", map[string]any{"versionId": hevc1080, "device": phone()}, h264720,
			`{"asked":"` + hevc1080 + `","because":"device-cannot-play"}`},
		{"the larger one failed on it", map[string]any{"device": with(phone(), "cannotPlay", []map[string]any{{"versionId": h264720, "trackId": nil}})},
			h264480, `null`},
	}
	for _, each := range cases {
		each.request["titleId"] = titleID
		var got struct {
			VersionID string `json:"versionId"`
			Chosen    any    `json:"chosen"`
		}
		deploy.decode(deploy.play(deploy.credential, each.request), http.StatusCreated, &got)
		if got.VersionID != each.wantVersion {
			t.Errorf("%s: played version %s, want %s", each.name, got.VersionID, each.wantVersion)
		}
		same(t, each.name+": chosen", got.Chosen, each.wantChosen)
	}

	bright := deploy.filmID("Bright Tide")
	var shown struct {
		How struct {
			Picture map[string]any `json:"picture"`
		} `json:"how"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": bright, "device": hevcPlayer}), http.StatusCreated, &shown)
	if shown.How.Picture["hdr"] != "hdr10-plus" || shown.How.Picture["shown"] != "hdr10" ||
		shown.How.Picture["rangePreservation"] != "base-layer-preservation" {
		t.Errorf("HDR10+ on an HDR10 device: picture %v, want hdr10-plus shown as hdr10 with only its base layer kept", shown.How.Picture)
	}
}

// Criterion 1. Play starts where the app asks, on the version's own clock: a
// start before the film's clock begins is taken as its beginning, never refused,
// and one past its end is taken as the end.
func TestPlayStartsWhereTheAppAsks(t *testing.T) {
	// The film's own clock starts at 2 s, less the sound's priming on some ffmpeg.
	late := made(t, ".mkv", "-f", "lavfi", "-i", "color=c=olive:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-output_ts_offset", "2")
	start := startOf(t, late)
	deploy := started(t, map[string][]byte{"Late Tide (2004).mkv": late})
	titleID := deploy.filmID("Late Tide")
	film := deploy.onlyVersion(titleID)

	var got struct {
		FileStartMs int64 `json:"fileStartMs"`
		StartMs     int64 `json:"startMs"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "startMs": 3000, "device": phone()}), http.StatusCreated, &got)
	if got.FileStartMs != start || got.StartMs != 3000 {
		t.Errorf("asked to start at 3000: fileStartMs %d, startMs %d; want %d and 3000", got.FileStartMs, got.StartMs, start)
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": phone()}), http.StatusCreated, &got)
	if got.StartMs != start {
		t.Errorf("asked for no start: startMs %d, want the film's own start, %d", got.StartMs, start)
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "startMs": 999999, "device": phone()}), http.StatusCreated, &got)
	if got.StartMs != start+film.LengthMs {
		t.Errorf("asked to start past the end: startMs %d, want its end, %d", got.StartMs, start+film.LengthMs)
	}
	for _, before := range []int64{1000, 0} {
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "startMs": before, "device": phone()}), http.StatusCreated, &got)
		if got.StartMs != start {
			t.Errorf("asked to start at %d, before the film's clock begins: startMs %d, want its start, %d", before, got.StartMs, start)
		}
	}
}

// Criterion 2. A disc image or a disc folder is refused as a kind that can't be
// played yet, and no file out of a disc is ever played as the film; where the
// title has a file that plays, that one plays and the answer says which was
// asked and why.
func TestPlayOnADiscIsRefusedAndAnotherVersionPlays(t *testing.T) {
	m2ts := made(t, ".m2ts", "-f", "lavfi", "-i", "color=c=maroon:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
	deploy := started(t, map[string][]byte{
		"Disc Tide (2004)/Disc Tide (2004).iso":     clip(t, ".mkv", "purple", 180),
		"Disc Tide (2004)/Disc Tide (2004).mkv":     clip(t, ".mkv", "orange", 180),
		"Image Tide (2004).iso":                     clip(t, ".mkv", "silver", 180),
		"Folder Tide (2004)/BDMV/STREAM/00000.m2ts": m2ts,
	})
	for _, name := range []string{"Image Tide", "Folder Tide"} {
		titleID := deploy.filmID(name)
		disc := deploy.onlyVersion(titleID)
		wantRefused(t, name+", none named", deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": phone()}),
			http.StatusUnprocessableEntity, "cannot-play-yet", "choose-another")
		wantRefused(t, name+", the disc named", deploy.play(deploy.credential, map[string]any{"titleId": titleID, "versionId": disc.ID, "device": phone()}),
			http.StatusUnprocessableEntity, "cannot-play-yet", "choose-another")
	}

	titleID := deploy.filmID("Disc Tide")
	image, file := "", ""
	for _, each := range deploy.versions(titleID) {
		if each.State == "unsupported" {
			image = each.ID
			continue
		}
		file = each.ID
	}
	if image == "" || file == "" {
		t.Fatal("the fixture's title has no disc image beside its file")
	}
	var got struct {
		VersionID string `json:"versionId"`
		Chosen    any    `json:"chosen"`
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": titleID, "versionId": image, "device": phone()}), http.StatusCreated, &got)
	if got.VersionID != file {
		t.Errorf("asked for the disc image: played %s, want the file %s", got.VersionID, file)
	}
	same(t, "chosen", got.Chosen, `{"asked":"`+image+`","because":"cannot-play-yet"}`)
}

// Criterion 2. A version not yet read, or still being checked, is refused as
// being got ready, to try again later; where another version is ready, it plays
// and the answer says which was asked and why.
func TestPlayOnAVersionBeingGotReadyIsRefusedAndAReadyOnePlays(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Wait Tide (2004)/Wait Tide (2004).mkv":          clip(t, ".mkv", "red", 720),
		"Wait Tide (2004)/Wait Tide (2004) - 480p.mkv":   clip(t, ".mkv", "green", 480),
		"Check Tide (2004)/Check Tide (2004).mkv":        clip(t, ".mkv", "blue", 720),
		"Check Tide (2004)/Check Tide (2004) - 480p.mkv": clip(t, ".mkv", "yellow", 480),
		"Alone Tide (2004).mkv":                          clip(t, ".mkv", "white", 720),
		"Checked Alone Tide (2004).mkv":                  clip(t, ".mkv", "black", 720),
	})
	ids := map[string]string{}
	for _, name := range []string{"Wait Tide", "Check Tide", "Alone Tide", "Checked Alone Tide"} {
		ids[name] = deploy.filmID(name)
		ids[name+" 720"] = deploy.versionOfHeight(ids[name], 720)
	}
	ids["Wait Tide 480"] = deploy.versionOfHeight(ids["Wait Tide"], 480)
	ids["Check Tide 480"] = deploy.versionOfHeight(ids["Check Tide"], 480)
	// No worker runs from here, so the states set below stay as set.
	deploy.worker.Kill()
	collectiontest.Unread(t, deploy.db.Name, "Wait Tide (2004)/Wait Tide (2004).mkv")
	collectiontest.Unread(t, deploy.db.Name, "Alone Tide (2004).mkv")
	collectiontest.BeingChecked(t, deploy.db.Name, "Check Tide (2004)/Check Tide (2004).mkv")
	collectiontest.BeingChecked(t, deploy.db.Name, "Checked Alone Tide (2004).mkv")

	for _, name := range []string{"Alone Tide", "Checked Alone Tide"} {
		wantRefused(t, name+", none named", deploy.play(deploy.credential, map[string]any{"titleId": ids[name], "device": phone()}),
			http.StatusConflict, "not-ready", "retry")
		wantRefused(t, name+", named", deploy.play(deploy.credential, map[string]any{"titleId": ids[name], "versionId": ids[name+" 720"], "device": phone()}),
			http.StatusConflict, "not-ready", "retry")
	}
	for _, name := range []string{"Wait Tide", "Check Tide"} {
		var got struct {
			VersionID string `json:"versionId"`
			Chosen    any    `json:"chosen"`
		}
		deploy.decode(deploy.play(deploy.credential, map[string]any{"titleId": ids[name], "versionId": ids[name+" 720"], "device": phone()}), http.StatusCreated, &got)
		if got.VersionID != ids[name+" 480"] {
			t.Errorf("%s: played %s, want the ready version %s", name, got.VersionID, ids[name+" 480"])
		}
		same(t, name+": chosen", got.Chosen, `{"asked":"`+ids[name+" 720"]+`","because":"not-ready"}`)
	}
}
