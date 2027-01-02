//go:build integration

package finding_test

import (
	"bytes"
	"encoding/binary"
	"net/http"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/testenv"
)

// markedClip is an MKV with two sound tracks that differ in nothing, every mark
// on one track or another, a track with no language, and text and picture
// subtitles.
func markedClip(t *testing.T) []byte {
	t.Helper()
	folder := t.TempDir()
	cues := filepath.Join(folder, "cues.srt")
	pictures := filepath.Join(folder, "cues.sup")
	writeFile(t, cues, []byte("1\n00:00:00,100 --> 00:00:01,500\nsynthetic\n"))
	writeFile(t, pictures, testenv.PGS(320, 180, testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20}))
	return made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=red:size=320x180:rate=24:duration=2", "-f", "lavfi", "-i", "sine=duration=2",
		"-i", cues, "-f", "sup", "-i", pictures,
		"-map", "0:v", "-map", "1:a", "-map", "1:a", "-map", "1:a", "-map", "1:a", "-map", "2:s", "-map", "2:s", "-map", "3:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-ac:a:2", "2",
		"-c:s:0", "srt", "-c:s:1", "srt", "-c:s:2", "copy",
		"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
		"-metadata:s:a:1", "language=eng", "-disposition:a:1", "0",
		"-metadata:s:a:2", "language=fre", "-metadata:s:a:2", "title=Notes", "-disposition:a:2", "comment",
		"-metadata:s:a:3", "language=und", "-disposition:a:3", "visual_impaired",
		"-metadata:s:s:0", "language=eng", "-disposition:s:0", "forced",
		"-metadata:s:s:1", "language=ger", "-disposition:s:1", "hearing_impaired",
		"-metadata:s:s:2", "language=spa", "-disposition:s:2", "0",
		"-default_mode", "passthrough")
}

// A track of a details answer, without its id. language and title are JSON
// values, and channels is "null" for a subtitle track.
type wantTrack struct {
	kind, codec, language, title, channels, profile string
	set                                             []string // The marks and traits that are true.
}

func (want wantTrack) json() string {
	fields := []string{`"kind":"` + want.kind + `"`, `"codec":"` + want.codec + `"`,
		`"language":` + want.language, `"title":` + want.title, `"channels":` + want.channels}
	if want.profile != "" {
		fields = append(fields, `"profile":"`+want.profile+`"`)
	}
	for _, flag := range []string{"text", "image", "beside", "default", "forced", "hearingImpaired", "audioDescription", "commentary"} {
		value := "false"
		if slices.Contains(want.set, flag) {
			value = "true"
		}
		fields = append(fields, `"`+flag+`":`+value)
	}
	return "{" + strings.Join(fields, ",") + "}"
}

func wantTracks(tracks ...wantTrack) string {
	var out []string
	for _, each := range tracks {
		out = append(out, each.json())
	}
	return "[" + strings.Join(out, ",") + "]"
}

// A film's details give each of its versions with every audio and subtitle track
// as itself, with its language and marks. A cut is another title, and a version
// whose file is gone is no version.
func TestAFilmsDetailsGiveEveryTrackOfEachVersionAsItself(t *testing.T) {
	deploy := started(t)
	hdr := filepath.Join(t.TempDir(), "hdr.mp4")
	if err := testenv.MakeHDRFilm(hdr, testenv.HDRFilm{Base: "pq"}); err != nil {
		t.Fatal(err)
	}
	deploy.putContent("Twin Tides (2004)/Twin Tides (2004).mkv", markedClip(t))
	// A picture the scan keeps as the film's: its details give the same poster link as its list.
	deploy.put("Twin Tides (2004)/Twin Tides (2004).jpg")
	deploy.putContent("Twin Tides (2004)/Twin Tides (2004).fr.forced.srt", []byte("1\n00:00:00,100 --> 00:00:01,500\nbeside\n"))
	deploy.putContent("Twin Tides (2004)/Twin Tides (2004) - 2160p.mp4", readFile(t, hdr))
	deploy.putContent("Twin Tides (2004)/Twin Tides (2004) - 720p.mkv", clip(t, "green"))
	deploy.putContent("Twin Tides (2004)/Twin Tides (2004) {edition-Director's Cut}.mkv", clip(t, "blue"))
	deploy.scan()
	deploy.remove("Twin Tides (2004)/Twin Tides (2004) - 720p.mkv")
	deploy.scan()
	deploy.awaitReading()

	id := deploy.titleID("films", "Twin Tides", "")
	if got := deploy.count("SELECT count(*) FROM items WHERE id = $1 AND picture_key IS NOT NULL", id); got != 1 {
		t.Fatal("the fixture's film was given no picture")
	}
	poster := deploy.posterOf("films", id)
	if poster == "" {
		t.Fatal("the films list gives the film with a picture no poster")
	}
	film := deploy.details(id)
	versions := objects(t, film, "versions")
	delete(film, "versions")
	var wantLength any = "null"
	for _, v := range versions {
		if v["state"] == "ready" && v["lengthMs"] != nil {
			wantLength = v["lengthMs"]
			break
		}
	}
	// StartLengths picks the HDR version first, then largest pixels.
	for _, v := range versions {
		if v["state"] == "ready" {
			if pic, ok := v["picture"].(map[string]any); ok && pic["hdr"] != "sdr" && v["lengthMs"] != nil {
				wantLength = v["lengthMs"]
				break
			}
		}
	}
	same(t, "the film", film, `{"kind":"film","id":"`+id+`","name":"Twin Tides","label":null,"year":2004,"poster":"`+poster+`","widePicture":null,"watched":false,"ready":true,"positionMs":0,"lengthMs":`+asJSON(t, wantLength)+`}`)
	if len(versions) != 2 {
		t.Fatalf("%d versions, want the two whose files are there: %s", len(versions), asJSON(t, versions))
	}

	eng := wantTrack{kind: "audio", codec: "aac", language: `"eng"`, title: "null", channels: "1", profile: "LC"}
	standard := wantTracks(
		wantTrack{kind: eng.kind, codec: eng.codec, language: eng.language, title: eng.title, channels: eng.channels, profile: eng.profile, set: []string{"default"}},
		eng,
		wantTrack{kind: "audio", codec: "aac", language: `"fra"`, title: `"Notes"`, channels: "2", profile: "LC", set: []string{"commentary"}},
		wantTrack{kind: "audio", codec: "aac", language: "null", title: "null", channels: "1", profile: "LC", set: []string{"audioDescription"}},
		wantTrack{kind: "subtitle", codec: "subrip", language: `"eng"`, title: "null", channels: "null", set: []string{"text", "forced"}},
		wantTrack{kind: "subtitle", codec: "subrip", language: `"deu"`, title: "null", channels: "null", set: []string{"text", "hearingImpaired"}},
		wantTrack{kind: "subtitle", codec: "hdmv_pgs_subtitle", language: `"spa"`, title: "null", channels: "null", set: []string{"image"}},
		// The file beside the film comes after the tracks inside it.
		wantTrack{kind: "subtitle", codec: "subrip", language: `"fra"`, title: "null", channels: "null", set: []string{"text", "beside", "forced"}},
	)
	high := wantTracks(wantTrack{kind: "audio", codec: "aac", language: `"eng"`, title: "null", channels: "1", profile: "LC", set: []string{"default"}})

	wanted := map[string]struct{ picture, tracks string }{
		"sdr":   {`{"codec":"h264","width":320,"height":180,"hdr":"sdr"}`, standard},
		"hdr10": {`{"codec":"hevc","width":640,"height":360,"hdr":"hdr10"}`, high},
	}
	seen := map[string]bool{}
	ownIDs := deploy.collectionTrackIDs(id)
	for _, version := range versions {
		picture, _ := version["picture"].(map[string]any)
		hdr, _ := picture["hdr"].(string)
		want, known := wanted[hdr]
		if !known || seen[hdr] {
			t.Errorf("a version's picture is %s; want one sdr and one hdr10", asJSON(t, version["picture"]))
			continue
		}
		seen[hdr] = true
		if version["state"] != "ready" || version["reason"] != nil {
			t.Errorf("the %s version: state %v, reason %v, want ready", hdr, version["state"], version["reason"])
		}
		if length, _ := version["lengthMs"].(float64); length < 900 || length > 2200 {
			t.Errorf("the %s version is %v ms long", hdr, version["lengthMs"])
		}
		same(t, "the "+hdr+" version's picture", version["picture"], want.picture)
		same(t, "the "+hdr+" version's chapters", version["chapters"], `[]`)
		tracks := objects(t, version, "tracks")
		var trackIDs []string
		for _, track := range tracks {
			trackID, _ := track["id"].(string)
			if trackID == "" || seen["track "+trackID] {
				t.Errorf("a track's id %v is empty or another track's", track["id"])
			}
			seen["track "+trackID] = true
			trackIDs = append(trackIDs, trackID)
			delete(track, "id")
		}
		versionID, _ := version["id"].(string)
		if !slices.Equal(trackIDs, ownIDs[versionID]) {
			t.Errorf("the %s version's track ids are %q, want the collection's own %q", hdr, trackIDs, ownIDs[versionID])
		}
		same(t, "the "+hdr+" version's tracks", tracks, want.tracks)
	}
	first, _ := versions[0]["id"].(string)
	second, _ := versions[1]["id"].(string)
	if first == "" || second == "" || first == second {
		t.Errorf("the versions' ids are %q and %q, want two of their own", first, second)
	}

	cut := deploy.details(deploy.titleID("films", "Twin Tides", "Director's Cut"))
	if cut["label"] != "Director's Cut" || len(objects(t, cut, "versions")) != 1 {
		t.Errorf("the cut: label %v and versions %s, want its own one", cut["label"], asJSON(t, cut["versions"]))
	}
}

// box is an MP4 box.
func box(kind string, body ...[]byte) []byte {
	joined := bytes.Join(body, nil)
	return slices.Concat(binary.BigEndian.AppendUint32(nil, uint32(8+len(joined))), []byte(kind), joined)
}

// withChapterList adds a Nero chapter list to an MP4 whose index is at its end,
// the entries in the order given.
func withChapterList(t *testing.T, body []byte, entries ...nero) []byte {
	t.Helper()
	moov := 0
	for moov+8 <= len(body) && string(body[moov+4:moov+8]) != "moov" {
		moov += int(binary.BigEndian.Uint32(body[moov:]))
	}
	if moov+8 > len(body) || moov+int(binary.BigEndian.Uint32(body[moov:])) != len(body) {
		t.Fatal("the fixture's index is not its last box")
	}
	list := []byte{1, 0, 0, 0, 0, 0, 0, 0, byte(len(entries))}
	for _, entry := range entries {
		list = binary.BigEndian.AppendUint64(list, uint64(entry.startMs)*10_000)
		list = append(append(list, byte(len(entry.name))), entry.name...)
	}
	out := slices.Concat(body, box("udta", box("chpl", list)))
	binary.BigEndian.PutUint32(out[moov:], uint32(len(out)-moov))
	return out
}

type nero struct {
	startMs int
	name    string
}

// A version's chapters come in the order they start, on the file's own clock,
// with the file's names; a chapter without one has none. A version without
// chapters says so, and one that was not read says nothing of them.
func TestAFilmsDetailsGiveEachVersionsChaptersInStartOrder(t *testing.T) {
	deploy := newDeployment(t)
	// Off, so that the worker cannot make a picture while the chapters are read.
	deploy.lines = append(deploy.lines, "location.films.chapterPictures = off")
	deploy.serve()
	deploy.signIn()
	// The file's clock starts at 2 s, and its list is out of order.
	late := made(t, ".mp4", "-f", "lavfi", "-i", "color=c=gray:size=64x36:rate=1:duration=125",
		"-c:v", "libx264", "-preset", "ultrafast", "-map_chapters", "-1", "-output_ts_offset", "2")
	chaptered := withChapterList(t, late, nero{60_000, ""}, nero{2_000, "Opening"}, nero{120_000, "Closing"})
	check := filepath.Join(t.TempDir(), "check.mp4")
	writeFile(t, check, chaptered)
	start, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=start_time", "-of", "csv=p=0", check).Output()
	if err != nil || strings.TrimSpace(string(start)) != "2.000000" {
		t.Fatalf("the fixture's clock starts at %q (%v), want 2 s", start, err)
	}
	deploy.putContent("Long Tide (2006)/Long Tide (2006).mp4", chaptered)
	deploy.putContent("Long Tide (2006)/Long Tide (2006) - 720p.mkv", clip(t, "yellow"))
	deploy.put("Long Tide (2006)/Long Tide (2006).iso")
	deploy.scan()
	deploy.awaitReading()

	versions := objects(t, deploy.details(deploy.titleID("films", "Long Tide", "")), "versions")
	var chapters []string
	for _, version := range versions {
		list, present := version["chapters"]
		if !present {
			t.Errorf("a version without a chapters field: %s", asJSON(t, version))
		}
		chapters = append(chapters, version["state"].(string)+" "+asJSON(t, list))
	}
	slices.Sort(chapters)
	want := []string{
		`ready [{"name":"Opening","picture":null,"pictureState":"none","startMs":2000},` +
			`{"name":null,"picture":null,"pictureState":"none","startMs":60000},` +
			`{"name":"Closing","picture":null,"pictureState":"none","startMs":120000}]`,
		`ready []`,
		`unsupported null`,
	}
	slices.Sort(want)
	if !slices.Equal(chapters, want) {
		t.Errorf("each version's chapters:\n got %q\nwant %q", chapters, want)
	}
}

// versionStates is each version as "state reason", sorted. A version that is not
// ready gives no facts.
func versionStates(t *testing.T, title map[string]any) []string {
	t.Helper()
	var states []string
	for _, version := range objects(t, title, "versions") {
		reason, _ := version["reason"].(string)
		states = append(states, strings.TrimSpace(version["state"].(string)+" "+reason))
		if version["state"] == "ready" {
			if len(objects(t, version, "tracks")) == 0 || version["picture"] == nil {
				t.Errorf("a ready version lacks its facts: %s", asJSON(t, version))
			}
			continue
		}
		for _, fact := range []string{"lengthMs", "picture", "tracks", "chapters"} {
			if value, present := version[fact]; !present || value != nil {
				t.Errorf("a %v version's %s is %v (present: %v), want null", version["state"], fact, value, present)
			}
		}
	}
	slices.Sort(states)
	return states
}

// A title with a version that can't be read, can't be read yet, or whose stored
// facts don't decode has details that say which and why, and its other versions
// are not hidden by it. A title with nothing ready says it isn't ready.
func TestAVersionThatCannotBeReadNeverHidesTheOthers(t *testing.T) {
	deploy := started(t)
	deploy.putContent("Mixed Tide (2007)/Mixed Tide (2007).mkv", clip(t, "red"))
	deploy.putContent("Mixed Tide (2007)/Mixed Tide (2007) - 480p.mkv", bytes.Repeat([]byte("not a video\n"), 200))
	deploy.put("Mixed Tide (2007)/Mixed Tide (2007).iso")
	deploy.putContent("Mixed Tide (2007)/Mixed Tide (2007) - 576p.mkv", made(t, ".mkv", "-f", "lavfi", "-i", "sine=duration=2", "-c:a", "aac"))
	set := map[string]string{
		"Mixed Tide (2007)/Mixed Tide (2007) - 720p.mkv":  `state = 'failed', reason = 'over-limit', failed_limit = 'tracks'`,
		"Mixed Tide (2007)/Mixed Tide (2007) - 1080p.mkv": `state = 'failed', reason = 'read-failed'`,
		"Mixed Tide (2007)/Mixed Tide (2007) - 2160p.mkv": `chapters = '{}'`,
		"Mixed Tide (2007)/Mixed Tide (2007) - 4k.mkv":    `state = 'waiting'`,
		"Waiting Tide (2007).mkv":                         `state = 'waiting'`,
	}
	colors := []string{"green", "blue", "yellow", "white", "black"}
	for key := range set {
		deploy.putContent(key, clip(t, colors[0]))
		colors = colors[1:]
	}
	deploy.putContent("Checking Tide (2007).mkv", clip(t, "pink"))
	deploy.scan()
	deploy.awaitReading()
	// No worker runs from here, so what is set below stays as set.
	deploy.worker.Kill()
	if got := deploy.count("SELECT count(*) FROM readings WHERE state = 'read'"); got != 7 {
		t.Fatalf("%d films were read, want 7: the fixture's films can't be set as meant", got)
	}
	for key, change := range set {
		runSQL(deploy, "UPDATE readings SET "+change+" WHERE id = (SELECT reading_id FROM media_sources WHERE store_key = '"+key+"')")
	}
	runSQL(deploy, "UPDATE media_sources SET checked_token = NULL WHERE store_key = 'Checking Tide (2007).mkv'")

	mixed := deploy.details(deploy.titleID("films", "Mixed Tide", ""))
	want := []string{"failed limit", "failed no-picture", "failed not-a-video", "failed unreadable", "failed unreadable",
		"ready", "unsupported", "waiting"}
	if got := versionStates(t, mixed); !slices.Equal(got, want) {
		t.Errorf("the versions:\n got %q\nwant %q", got, want)
	}
	if mixed["ready"] != true {
		t.Errorf("a film with a ready version says ready %v", mixed["ready"])
	}

	waiting := deploy.details(deploy.titleID("films", "Waiting Tide", ""))
	if got := versionStates(t, waiting); !slices.Equal(got, []string{"waiting"}) || waiting["ready"] != false {
		t.Errorf("a film not read yet: ready %v, versions %q", waiting["ready"], got)
	}
	checking := deploy.details(deploy.titleID("films", "Checking Tide", ""))
	same(t, "the versions of a film being checked", checking["versions"], `[]`)
	if checking["ready"] != false {
		t.Errorf("a film being checked says ready %v", checking["ready"])
	}
}

// Only a signed-in device reads details. A hidden, unknown or invalid id answers
// the same refusal, and the id of a title joined into another answers that one.
func TestOnlyAListedTitleHasDetailsAndOnlyForASignedInDevice(t *testing.T) {
	deploy := started(t)
	var identity struct {
		Versions []struct {
			Operations []string `json:"operations"`
		} `json:"versions"`
	}
	deploy.decode("/api", &identity)
	if len(identity.Versions) != 1 || !slices.Contains(identity.Versions[0].Operations, "getTitle") {
		t.Errorf("identity does not say the server offers getTitle: %v", identity)
	}
	deploy.put("Kept Film.mkv", "Gone Film (2001).mkv", "Spare Film (2001).mkv",
		episodeKey("Gone Show (2001)", "Gone Show (2001)", 1), "Join Film (2001) {tmdb-55}.mkv")
	deploy.scan()
	older := deploy.titleID("films", "Join Film", "")
	deploy.put("Join.Film.2001.mkv")
	deploy.scan()
	kept := deploy.titleID("films", "Kept Film", "")
	goneFilm := deploy.titleID("films", "Gone Film", "")
	goneShow := deploy.titleID("shows", "Gone Show", "")
	var newer string
	for _, entry := range deploy.all("films", "name", "asc", 0) {
		if id, _ := entry["id"].(string); entry["name"] == "Join Film" && id != older {
			newer = id
			break
		}
	}
	if newer == "" {
		t.Fatal("the second Join Film was not listed")
	}
	deploy.rename("Join.Film.2001.mkv", "Join.Film.2001 {tmdb-55}.mkv")
	deploy.remove("Gone Film (2001).mkv")
	deploy.remove(episodeKey("Gone Show (2001)", "Gone Show (2001)", 1))
	deploy.scan()
	if got := deploy.count("SELECT count(*) FROM items WHERE id = $1 AND merged_into = $2", newer, older); got != 1 {
		t.Fatal("the fixture's two films were not joined")
	}

	deploy.wantNotFound("a hidden film", goneFilm)
	deploy.wantNotFound("a hidden show", goneShow)
	deploy.wantNotFound("an unknown id", "5eb97db7-0e14-4f7e-a883-38f7173f875f")
	deploy.wantNotFound("an id that is none", "kept-film")

	for what, id := range map[string]string{"the title": kept, "the id in capitals": strings.ToUpper(kept)} {
		film := deploy.details(id)
		// The files give no year and no cut.
		same(t, what, []any{film["id"], film["name"], film["label"], film["year"]}, `["`+kept+`","Kept Film",null,null]`)
	}
	if got := deploy.details(newer); got["id"] != older || got["name"] != "Join Film" {
		t.Errorf("a joined id answers %v %v, want the title it was joined into, %s", got["id"], got["name"], older)
	}

	for what, id := range map[string]string{"a title": kept, "a hidden title": goneFilm, "no title": "kept-film"} {
		wantRefused(t, what+" with no credential", getAt(t, deploy.base, "", "/api/v1/titles/"+id),
			http.StatusUnauthorized, "not-signed-in", "sign-in")
	}
	for what, id := range map[string]string{"details": kept, "title-not-found": goneFilm} {
		got := deploy.get("/api/v1/titles/" + id)
		vary := strings.ToLower(strings.Join(got.header.Values("Vary"), ", "))
		if !strings.Contains(got.header.Get("Cache-Control"), "no-store") || !strings.Contains(vary, "authorization") {
			t.Errorf("%s: Cache-Control %q, Vary %q; want no-store and a Vary on the credential", what, got.header.Get("Cache-Control"), vary)
		}
	}
}

// Every audio and subtitle track — inside a film or in a file beside it of any
// kind — gives its language in the contract's one canonical form, or null when
// undetermined.
func TestEveryTrackGivesItsLanguageInTheContractsSingleForm(t *testing.T) {
	deploy := started(t)
	folder := t.TempDir()
	cues := filepath.Join(folder, "cues.srt")
	srt := []byte("1\n00:00:00,100 --> 00:00:01,500\nsynthetic\n")
	writeFile(t, cues, srt)
	film := made(t, ".mkv",
		"-f", "lavfi", "-i", "color=c=red:size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-i", cues,
		"-map", "0:v",
		"-map", "1:a", "-map", "1:a", "-map", "1:a", "-map", "1:a", "-map", "1:a", "-map", "1:a",
		"-map", "2:s", "-map", "2:s", "-map", "2:s", "-map", "2:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-c:s", "srt",
		"-metadata:s:a:0", "language=ger",
		"-metadata:s:a:1", "language=fre",
		"-metadata:s:a:2", "language=dut",
		"-metadata:s:a:3", "language=en",
		"-metadata:s:a:4", "language=pt-BR",
		"-metadata:s:a:5", "language=und",
		"-metadata:s:s:0", "language=ger",
		"-metadata:s:s:1", "language=fre",
		"-metadata:s:s:2", "language=zh-Hant",
		"-metadata:s:s:3", "language=und",
		"-default_mode", "passthrough")

	cue := testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20}
	idx, sub := testenv.VobSub(320, 180, cue)
	idx = append(idx, []byte(
		"\nid: de, index: 1\ntimestamp: 00:00:00:200, filepos: 000000000"+
			"\nid: fre, index: 2\ntimestamp: 00:00:00:200, filepos: 000000000"+
			"\nid: --, index: 3\ntimestamp: 00:00:00:200, filepos: 000000000\n")...)
	sideMKA := made(t, ".mka", "-f", "lavfi", "-i", "sine=duration=2", "-c:a", "ac3", "-metadata:s:a:0", "language=ger")
	sideAC3 := made(t, ".ac3", "-f", "lavfi", "-i", "sine=duration=2", "-c:a", "ac3")

	deploy.putContent("One Form (2009).mkv", film)
	deploy.putContent("One Form (2009).dut.ac3", sideAC3)
	deploy.putContent("One Form (2009).ger.srt", srt)
	deploy.putContent("One Form (2009).idx", idx)
	deploy.putContent("One Form (2009).sub", sub)
	deploy.putContent("One Form (2009).mka", sideMKA)
	deploy.putContent("One Form (2009).nl.sup", testenv.PGS(320, 180, cue))
	deploy.putContent("One Form (2009).pt-BR.srt", srt)
	deploy.putContent("One Form (2009).und.srt", srt)
	deploy.scan()
	deploy.awaitReading()

	details := deploy.details(deploy.titleID("films", "One Form", ""))
	versions := objects(t, details, "versions")
	if len(versions) != 1 {
		t.Fatalf("got %d versions, want 1", len(versions))
	}
	var got []string
	for _, tr := range objects(t, versions[0], "tracks") {
		lang := "<null>"
		if s, ok := tr["language"].(string); ok {
			lang = s
		}
		beside := "in"
		if tr["beside"] == true {
			beside = "beside"
		}
		got = append(got, tr["kind"].(string)+"|"+tr["codec"].(string)+"|"+beside+"|"+lang)
	}
	want := []string{
		// Embedded audio and subtitles, in file order.
		"audio|aac|in|deu",
		"audio|aac|in|fra",
		"audio|aac|in|nld",
		"audio|aac|in|eng",
		"audio|aac|in|por-BR",
		"audio|aac|in|<null>",
		"subtitle|subrip|in|deu",
		"subtitle|subrip|in|fra",
		"subtitle|subrip|in|zho-Hant",
		"subtitle|subrip|in|<null>",
		// Beside files, in file name order.
		"audio|ac3|beside|nld",
		"subtitle|subrip|beside|deu",
		"subtitle|dvd_subtitle|beside|eng",
		"subtitle|dvd_subtitle|beside|deu",
		"subtitle|dvd_subtitle|beside|fra",
		"subtitle|dvd_subtitle|beside|<null>",
		"audio|ac3|beside|deu",
		"subtitle|hdmv_pgs_subtitle|beside|nld",
		"subtitle|subrip|beside|por-BR",
		"subtitle|subrip|beside|<null>",
	}
	if !slices.Equal(got, want) {
		t.Errorf("track languages:\n got %q\nwant %q", got, want)
	}
}
