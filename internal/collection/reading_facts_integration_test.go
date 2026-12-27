//go:build integration

package collection_test

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	"jellyscale/internal/testenv"
)

const chapterMetadata = `;FFMETADATA1
[CHAPTER]
TIMEBASE=1/1000
START=0
END=700
title=Opening
[CHAPTER]
TIMEBASE=1/1000
START=700
END=1500
title=
[CHAPTER]
TIMEBASE=1/1000
START=1500
END=2000
title=Ending
`

// markedFilm has every mark, a titled commentary with no disposition flag, an unnamed
// chapter and a cover picture. An MKV also has an image subtitle track.
func markedFilm(t *testing.T, extension string) []byte {
	t.Helper()
	text := madeText(t, "cues.srt", "1\n00:00:00,100 --> 00:00:01,500\nsynthetic\n")
	cover := madeText(t, "cover.png", string(madeFilm(t, ".png", "-f", "lavfi", "-i", "color=c=red:size=64x96", "-frames:v", "1")))
	args := slices.Concat(picture("320x180", "2"), tone("2"), []string{
		"-i", text, "-f", "ffmetadata", "-i", madeText(t, "chapters.txt", chapterMetadata)})
	maps := []string{"-map", "0:v", "-map", "1:a", "-map", "1:a", "-map", "1:a", "-map", "1:a", "-map", "2:s", "-map", "2:s"}
	codecs := []string{"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac"}
	marks := []string{
		"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
		"-metadata:s:a:1", "language=fre", "-disposition:a:1", "comment",
		"-metadata:s:a:2", "language=und", "-metadata:s:a:2", "title=Director commentary", "-disposition:a:2", "0",
		"-metadata:s:a:3", "language=eng", "-disposition:a:3", "visual_impaired",
		"-metadata:s:s:0", "language=eng", "-disposition:s:0", "forced",
		"-metadata:s:s:1", "language=ger", "-disposition:s:1", "hearing_impaired",
		"-map_chapters", "3",
	}
	if extension == ".mp4" {
		args = append(args, "-i", cover)
		maps = append(maps, "-map", "4:v")
		codecs = append(codecs, "-c:s", "mov_text", "-c:v:1", "png", "-disposition:v:1", "attached_pic")
	} else {
		sup := madeText(t, "cues.sup", string(testenv.PGS(320, 180, testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20})))
		args = append(args, "-f", "sup", "-i", sup)
		maps = append(maps, "-map", "4:s")
		codecs = append(codecs, "-c:s:0", "srt", "-c:s:1", "srt", "-c:s:2", "copy")
		marks = append(marks, "-metadata:s:s:2", "language=spa", "-disposition:s:2", "0",
			"-attach", cover, "-metadata:s:t:0", "mimetype=image/png", "-default_mode", "passthrough")
	}
	return madeFilm(t, extension, slices.Concat(args, maps, codecs, marks)...)
}

// mp4Tracks are markedFilm's tracks in MP4, which also flags the first track of
// each kind as the default one.
func mp4Tracks() []string {
	return []string{"audio|eng|default", "audio|fra|commentary", "audio||commentary", "audio|eng|audioDescription",
		"subtitle|eng|default|forced", "subtitle|deu|hearingImpaired"}
}

// described is one track as an operator would describe it: what it is, its
// language and the marks it has.
func described(track trackFact) string {
	words := []string{track.Kind, track.Language}
	for mark, set := range map[string]bool{
		"default": track.Default, "forced": track.Forced, "hearingImpaired": track.HearingImpaired,
		"audioDescription": track.AudioDescription, "commentary": track.Commentary,
	} {
		if set {
			words = append(words, mark)
		}
	}
	slices.Sort(words[2:])
	return strings.Join(words, "|")
}

func describedAll(tracks []trackFact) []string {
	var lines []string
	for _, track := range tracks {
		lines = append(lines, described(track))
	}
	return lines
}

func TestEveryTrackAndMarkIsReadAsTheFileGivesIt(t *testing.T) {
	inMKV := []string{"audio|eng|default", "audio|fra|commentary", "audio||commentary", "audio|eng|audioDescription",
		"subtitle|eng|forced", "subtitle|deu|hearingImpaired"}
	for _, each := range []struct {
		extension, container string
		want                 []string
	}{
		{".mkv", "mkv", append(inMKV, "subtitle|spa")},
		{".mp4", "mp4", mp4Tracks()},
	} {
		t.Run(each.container, func(t *testing.T) {
			deploy := newRig(t)
			deploy.disk("films")
			key := "Marked (2001)" + each.extension
			deploy.put("films", key, markedFilm(t, each.extension))
			deploy.startOn()
			found := deploy.awaitRead("films", key)
			facts := found.tracks(t)
			if got := describedAll(facts.Tracks); !slices.Equal(got, each.want) {
				t.Errorf("tracks, in file order:\n got %q\nwant %q", got, each.want)
			}
			if facts.Picture == nil || facts.Picture.Codec != "h264" || facts.Picture.Width != 320 || facts.Picture.Height != 180 {
				t.Errorf("the picture is %+v; want the film's own h264 320x180, not its cover", facts.Picture)
			}
			if found.Container != each.container || found.LengthMs == nil || *found.LengthMs < 1900 || *found.LengthMs > 2200 {
				t.Errorf("container %q, length %v ms; want %s of about 2000 ms", found.Container, found.LengthMs, each.container)
			}
			if each.extension == ".mkv" && len(facts.Tracks) == 7 {
				if facts.Tracks[2].Title != "Director commentary" {
					t.Errorf("the title-flagged commentary's title is %q", facts.Tracks[2].Title)
				}
				if !facts.Tracks[4].Text || !facts.Tracks[6].Image || facts.Tracks[6].Codec != "hdmv_pgs_subtitle" {
					t.Errorf("subtitle tracks are not told apart as text and image: %+v %+v", facts.Tracks[4], facts.Tracks[6])
				}
			}
		})
	}
}

func chapterWords(chapters []chapterFact) []string {
	if chapters == nil {
		return nil
	}
	words := []string{}
	for _, chapter := range chapters {
		name := "no name"
		if chapter.Name != nil {
			name = strconv.Quote(*chapter.Name)
		}
		words = append(words, fmt.Sprintf("%d %s", chapter.StartMs, name))
	}
	return words
}

// An MP4's chapters are parsed by the server. ffmpeg writes both kinds an MP4
// can hold: Nero chapters (chpl) and a chapter text track (linked by chap).
func TestChaptersKeepTheirStartAndNameAndNoneIsToldApartFromUnread(t *testing.T) {
	linked := mp4Tracks()
	for _, each := range []struct {
		name, extension, hidden string
		tracks                  []string
	}{
		{"mkv", ".mkv", "", nil},
		{"mp4", ".mp4", "", linked},
		{"mp4 with only its text track", ".mp4", "chpl", linked},
		// With no link the text track is no chapter track: it is a subtitle
		// track of the file, as ffprobe lists it, and Nero names the chapters.
		{"mp4 with its text track unlinked", ".mp4", "chap", append(slices.Clone(linked), "subtitle|eng")},
	} {
		t.Run(each.name, func(t *testing.T) {
			body := markedFilm(t, each.extension)
			if each.hidden != "" {
				body = withoutBoxes(t, body, each.hidden)
			}
			deploy := newRig(t)
			deploy.disk("films")
			deploy.put("films", "Chaptered (2001)"+each.extension, body)
			deploy.put("films", "Plain (2001)"+each.extension, smallFilm(t, each.extension, "blue"))
			deploy.startOn()
			chaptered := deploy.awaitRead("films", "Chaptered (2001)"+each.extension)
			want := []string{`0 "Opening"`, "700 no name", `1500 "Ending"`}
			if got := chapterWords(chaptered.chapters(t)); !slices.Equal(got, want) {
				t.Errorf("chapters %q; want %q", got, want)
			}
			if got := describedAll(chaptered.tracks(t).Tracks); each.tracks != nil && !slices.Equal(got, each.tracks) {
				t.Errorf("tracks %q; want %q", got, each.tracks)
			}
			plain := deploy.awaitRead("films", "Plain (2001)"+each.extension)
			if plain.ChaptersJSON != "[]" {
				t.Errorf("a film without chapters stores %q; want an empty list, not nothing", plain.ChaptersJSON)
			}
		})
	}
}

func TestEachKindOfHDRIsKnown(t *testing.T) {
	films := []struct {
		name, want string
		made       testenv.HDRFilm
		dolby      int
	}{
		{"Ten", "hdr10", testenv.HDRFilm{Base: "pq"}, 0},
		{"Plus", "hdr10-plus", testenv.HDRFilm{Base: "pq", HDR10Plus: true}, 0},
		{"Hybrid", "hlg", testenv.HDRFilm{Base: "hlg"}, 0},
		{"Standard", "sdr", testenv.HDRFilm{Base: "sdr"}, 0},
		{"Vision", "dolby-vision", testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1}, 8},
	}
	deploy := newRig(t)
	deploy.disk("films")
	folder := t.TempDir()
	for _, each := range films {
		path := folder + "/" + each.name + ".mp4"
		if err := testenv.MakeHDRFilm(path, each.made); err != nil {
			t.Fatal(err)
		}
		deploy.put("films", each.name+" (2001).mp4", fileBytes(t, path))
	}
	deploy.startOn()
	for _, each := range films {
		shown := deploy.awaitRead("films", each.name+" (2001).mp4").tracks(t).Picture
		if shown == nil || shown.HDR() != each.want || shown.Codec != "hevc" || shown.Width != 640 || shown.Height != 360 {
			t.Errorf("%s: %+v; want hevc 640x360 %s", each.name, shown, each.want)
		}
		if each.dolby != 0 && (shown == nil || shown.DolbyVision == nil || shown.DolbyVision.Profile != each.dolby) {
			t.Errorf("%s: Dolby Vision %+v; want profile %d", each.name, shown.DolbyVision, each.dolby)
		}
	}
}

// packetsOf are the keyframe times of a film's video and where its last frame
// shown stops, in ticks, from every packet.
func packetsOf(t *testing.T, body []byte, extension string) (keyframes []int64, end int64) {
	t.Helper()
	path := madeText(t, "film"+extension, string(body))
	output, err := testenv.Command(t, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts_time,duration_time,flags", "-of", "csv=p=0", path).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	for _, line := range strings.Fields(string(output)) {
		fields := strings.Split(line, ",")
		start, startErr := strconv.ParseFloat(fields[0], 64)
		length, lengthErr := strconv.ParseFloat(fields[1], 64)
		if startErr != nil || lengthErr != nil {
			t.Fatalf("a packet line %q", line)
		}
		end = max(end, int64((start+length)*1e7))
		if strings.HasPrefix(fields[2], "K") {
			keyframes = append(keyframes, int64(start*1e7))
		}
	}
	slices.Sort(keyframes)
	return keyframes, end
}

func near(first, second int64) bool { return max(first-second, second-first) <= 10_000 }

// The sound outlasts the picture, so the file's length is not where the video ends.
func TestWhatSendingThePictureAsItIsNeedsMatchesItsPackets(t *testing.T) {
	for _, extension := range []string{".mkv", ".mp4"} {
		t.Run(extension, func(t *testing.T) {
			body := madeFilm(t, extension, slices.Concat(picture("320x180", "5"), tone("8"),
				[]string{"-c:v", "libx264", "-preset", "veryfast", "-g", "24", "-bf", "3", "-c:a", "aac"})...)
			deploy := newRig(t)
			deploy.disk("films")
			deploy.put("films", "Indexed (2001)"+extension, body)
			deploy.startOn()
			found := deploy.awaitRead("films", "Indexed (2001)"+extension)
			keyframes, end := packetsOf(t, body, extension)
			if found.KeyframeState != "read" || !slices.EqualFunc(found.Keyframes, keyframes, near) {
				t.Errorf("keyframes %q %v; want read %v", found.KeyframeState, found.Keyframes, keyframes)
			}
			if !near(found.VideoEnd, end) {
				t.Errorf("the video ends at %d ticks; want %d", found.VideoEnd, end)
			}
		})
	}
}

type besideTrack struct {
	kind  string
	track trackFact
}

// besideTracks are the tracks of the side files of one video that are read.
func (deploy *rig) besideTracks(key string) []besideTrack {
	deploy.t.Helper()
	rows := rowsOf[struct {
		Kind   string `db:"kind"`
		Tracks string `db:"tracks"`
	}](deploy.t, deploy.db.Name, `SELECT r.kind, r.tracks::text AS tracks FROM side_files s
		JOIN readings r ON r.id = s.reading_id JOIN media_sources m ON m.id = s.media_source_id
		WHERE r.state = 'read' AND s.checked_token IS NOT NULL AND m.store_key = '`+key+`'`)
	var found []besideTrack
	for _, row := range rows {
		for _, track := range (stored{TracksJSON: row.Tracks}).tracks(deploy.t).Tracks {
			found = append(found, besideTrack{row.Kind, track})
		}
	}
	return found
}

func TestEverySubtitleAndSoundFileBesideAFilmIsListed(t *testing.T) {
	cue := []byte("1\n00:00:00,100 --> 00:00:01,500\nsynthetic\n")
	index, pictures := testenv.VobSub(320, 180, testenv.Cue{Start: 0.2, End: 1.2, X: 10, Y: 10, W: 40, H: 20})
	index = append(index, []byte("\nid: de, index: 1\ntimestamp: 00:00:00:200, filepos: 000000000\n")...)
	sound := madeFilm(t, ".mka", append(tone("2"), "-c:a", "ac3", "-metadata:s:a:0", "language=ita", "-disposition:a:0", "comment")...)

	deploy := newRig(t)
	deploy.disk("films")
	key := "Beside (2001).mkv"
	deploy.put("films", key, smallFilm(t, ".mkv", "green"))
	deploy.put("films", "Beside (2001).fr.forced.srt", cue)
	deploy.put("films", "Beside (2001).es.sdh.srt", cue)
	deploy.put("films", "Beside (2001).nl.commentary.srt", cue)
	deploy.put("films", "Beside (2001).idx", index)
	deploy.put("films", "Beside (2001).sub", pictures)
	deploy.put("films", "Beside (2001).mka", sound)
	deploy.startOn()
	deploy.awaitRead("films", key)

	var found []besideTrack
	eventually(t, "six tracks beside the film", func() (bool, string) {
		found = deploy.besideTracks(key)
		return len(found) == 6, fmt.Sprintf("%+v", found)
	})
	var listed, sounds []string
	for _, each := range found {
		if !each.track.Beside {
			t.Errorf("%s is not marked as beside the film", described(each.track))
		}
		listed = append(listed, described(each.track))
		if each.kind == "audio" {
			sounds = append(sounds, each.track.Language+" "+each.track.Codec)
		}
	}
	slices.Sort(listed)
	// Every track gives its language in the canonical three-letter form.
	want := []string{"audio|ita|commentary", "subtitle|deu", "subtitle|eng", "subtitle|fra|forced",
		"subtitle|nld|commentary", "subtitle|spa|hearingImpaired"}
	if !slices.Equal(listed, want) {
		t.Errorf("the tracks beside the film:\n got %q\nwant %q", listed, want)
	}
	if !slices.Equal(sounds, []string{"ita ac3"}) {
		t.Errorf("the sound beside the film: %q; want one Italian ac3 track, as its own file says", sounds)
	}
}

func TestSubtitlesOfOneNameBesideTwoCopiesAreBothListed(t *testing.T) {
	cue := []byte("1\n00:00:00,100 --> 00:00:01,500\nsynthetic\n")
	film := smallFilm(t, ".mkv", "yellow")
	deploy := newRig(t)
	deploy.disk("films")
	deploy.disk("shelf")
	for _, location := range []string{"films", "shelf"} {
		deploy.put(location, "Twice (2001).mkv", film)
		deploy.put(location, "Twice (2001).en.srt", cue)
	}
	deploy.startOn()
	deploy.awaitRead("films", "Twice (2001).mkv")
	eventually(t, "a subtitle beside each of the two copies", func() (bool, string) {
		found := deploy.besideTracks("Twice (2001).mkv")
		return len(found) == 2, fmt.Sprintf("%+v", found)
	})
}

// A narrow list of allowed formats would pass the canary check and read nothing.
func TestEverySupportedVideoTypeIsRead(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	var keys []string
	for extension, codec := range map[string]string{
		".mkv": "libx264", ".mp4": "libx264", ".m4v": "libx264", ".mov": "libx264", ".ts": "libx264", ".m2ts": "libx264",
		".avi": "mpeg4", ".wmv": "wmv2", ".webm": "libvpx-vp9", ".mpg": "mpeg2video", ".vob": "mpeg2video",
	} {
		args := slices.Concat(picture("320x180", "1"), []string{"-c:v", codec})
		if extension == ".m4v" {
			args = append(args, "-f", "mp4")
		}
		key := "Type " + strings.TrimPrefix(extension, ".") + " (2001)" + extension
		deploy.put("films", key, madeFilm(t, extension, args...))
		keys = append(keys, key)
	}
	deploy.startOn()
	for _, key := range keys {
		deploy.awaitRead("films", key)
	}
}

func TestEverySupportedSoundFileTypeBesideAFilmIsRead(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	key := "Sounds (2001).mkv"
	deploy.put("films", key, smallFilm(t, ".mkv", "white"))
	kinds := map[string][]string{
		"mka": {"-c:a", "flac"}, "ac3": {"-c:a", "ac3"}, "eac3": {"-c:a", "eac3"}, "aac": {"-c:a", "aac"},
		"m4a": {"-c:a", "aac"}, "flac": {"-c:a", "flac"},
		"dts": {"-c:a", "dca", "-strict", "-2", "-ac", "2"}, "thd": {"-c:a", "truehd", "-strict", "-2", "-ac", "2", "-f", "truehd"},
	}
	for extension, codec := range kinds {
		deploy.put("films", "Sounds (2001)."+extension, madeFilm(t, "."+extension, append(tone("1"), codec...)...))
	}
	deploy.startOn()
	eventually(t, "a track from each sound file", func() (bool, string) {
		found := deploy.besideTracks(key)
		return len(found) == len(kinds), fmt.Sprintf("%+v", found)
	})
}

func TestADiscImageOrFolderIsSaidToBeAKindThatCannotBeReadYet(t *testing.T) {
	setting, runs := countingFFprobe(t)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", "Folder (2001)/BDMV/STREAM/00000.m2ts", content("disc-folder", 4096))
	deploy.put("films", "DVD Folder (2001)/VIDEO_TS/VTS_01_1.VOB", content("dvd-folder", 4096))
	deploy.put("films", "Image (2001).iso", content("disc-image", 4096))
	deploy.startOn(setting)
	for _, key := range []string{"DVD Folder (2001)", "Folder (2001)", "Image (2001).iso"} {
		found := deploy.awaitReading("films", key)
		if found.State != "unsupported" || found.TracksJSON != "" && len(found.tracks(t).Tracks) > 0 || found.ChaptersJSON != "" {
			t.Errorf("%s: state %q, tracks %q, chapters %q; want unsupported and no facts", key, found.State, found.TracksJSON, found.ChaptersJSON)
		}
		deploy.reportSays(`(?m)^` + strings.NewReplacer("(", `\(`, ")", `\)`, ".", `\.`).Replace(key) + ` in location films is a disc: this kind can't be read yet\. Convert it to an MKV file without re-encoding; jellyscale does not decrypt protected discs\.$`)
	}
	deploy.reportSays(`(?m)^Reading: 0 files read, 0 could not be read, 3 of a kind that can't be read yet\.$`)
	if runs() != 0 {
		t.Errorf("ffprobe ran %d times for discs; want none", runs())
	}
}

// A real scan of plain E-AC-3 and TrueHD sound records no profile: ffprobe
// omits it when its capped decode saw no Atmos marker, so a missing profile is
// not evidence of a missing Atmos. getTitle leaves atmos absent, never false.
func TestAPlainEAC3AndTrueHDScanRecordsNoProfile(t *testing.T) {
	deploy := newRig(t)
	deploy.disk("films")
	key := "Plain Atmos Candidates (2001).mkv"
	args := slices.Concat(picture("320x180", "2"), tone("2"), tone("2"), []string{
		"-map", "0:v", "-map", "1:a", "-map", "2:a",
		"-c:v", "libx264", "-preset", "ultrafast",
		"-c:a:0", "eac3", "-c:a:1", "truehd", "-strict", "-2", "-ac", "2",
	})
	deploy.put("films", key, madeFilm(t, ".mkv", args...))
	deploy.startOn()
	tracks := deploy.awaitRead("films", key).tracks(t).ofType("audio")
	seen := map[string]bool{}
	for _, track := range tracks {
		seen[track.Codec] = true
		if track.Profile != "" {
			t.Errorf("a real scan of plain %s gave profile %q, want none", track.Codec, track.Profile)
		}
	}
	for _, codec := range []string{"eac3", "truehd"} {
		if !seen[codec] {
			t.Errorf("no %s track was read: %+v", codec, tracks)
		}
	}
}
