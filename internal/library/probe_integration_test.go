//go:build integration

package library

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"jellyscale/internal/media"
	"jellyscale/internal/testenv"
)

// A file whose audio outlasts its video must report where the video ends, in
// both containers: mp4 says so per stream, Matroska only in a tag.
func TestProbeReportsVideoDuration(t *testing.T) {
	testenv.FFmpeg(t)
	for _, name := range []string{"long-audio.mp4", "long-audio.mkv"} {
		file := filepath.Join(t.TempDir(), name)
		out, err := testenv.Command(t, "ffmpeg", "-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=2",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=5",
			"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", file).CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg: %v: %s", err, out)
		}
		probe, err := ProbeInput(context.Background(), file)
		if err != nil {
			t.Fatal(err)
		}
		if probe.Picture == nil {
			t.Fatalf("%s: no picture", name)
		}
		if probe.Picture.LengthMs < 1_900 || probe.Picture.LengthMs > 2_100 {
			t.Errorf("%s: picture LengthMs %d, want about 2000", name, probe.Picture.LengthMs)
		}
		video := probe.Reading().Streams()[0]
		if video.DurationTicks < 19_000_000 || video.DurationTicks > 21_000_000 {
			t.Errorf("%s: video DurationTicks %d, want about 20000000", name, video.DurationTicks)
		}
		if probe.RunTimeTicks < 45_000_000 {
			t.Errorf("%s: RunTimeTicks %d should stay the format's", name, probe.RunTimeTicks)
		}
	}
}

// The H.264 profile a browser sends rules out level 5.3, interlaced and HDR
// files, so the probe has to record what shows it.
func TestProbeRecordsLevelFieldOrderAndRange(t *testing.T) {
	testenv.FFmpeg(t)
	cases := []struct {
		name      string
		args      []string
		level     int
		interlace bool
		hdr       string
		rangeType string
		transfer  string
	}{
		{"plain", nil, 10, false, "sdr", "SDR", ""},
		{"level", []string{"-level", "5.2"}, 52, false, "sdr", "SDR", ""},
		{"interlaced", []string{"-vf", "interlace=scan=tff", "-flags", "+ilme+ildct"}, -1, true, "sdr", "SDR", ""},
		{"hdr", []string{"-x264-params", "colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc"}, 10, false, "hdr10", "HDR10", "smpte2084"},
		{"hlg", []string{"-x264-params", "colorprim=bt2020:transfer=arib-std-b67:colormatrix=bt2020nc"}, 10, false, "hlg", "HLG", "arib-std-b67"},
	}
	for _, c := range cases {
		file := filepath.Join(t.TempDir(), "v.mkv")
		args := append([]string{"-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=160x92:rate=10:duration=1",
			"-c:v", "libx264", "-preset", "ultrafast"}, c.args...)
		if out, err := testenv.Command(t, "ffmpeg", append(args, file)...).CombinedOutput(); err != nil {
			t.Fatalf("%s: ffmpeg: %v: %s", c.name, err, out)
		}
		probe, err := ProbeInput(context.Background(), file)
		if err != nil {
			t.Fatal(err)
		}
		picture := probe.Picture
		if picture == nil {
			t.Fatalf("%s: no picture", c.name)
		}
		if picture.Transfer != c.transfer {
			t.Errorf("%s: Transfer %q, want %q", c.name, picture.Transfer, c.transfer)
		}
		if (picture.Level != c.level && c.level >= 0) || picture.Interlaced != c.interlace || picture.HDR() != c.hdr {
			t.Errorf("%s: level %v interlaced %v hdr %q, want %d %v %s", c.name, picture.Level, picture.Interlaced, picture.HDR(), c.level, c.interlace, c.hdr)
		}
		video := probe.Reading().Streams()[0]
		if video.ColorTransfer == nil || *video.ColorTransfer != c.transfer || video.VideoRangeType != c.rangeType {
			t.Errorf("%s: engine stream transfer=%v range=%q, want %q %q", c.name, video.ColorTransfer, video.VideoRangeType, c.transfer, c.rangeType)
		}
	}
}

// The bit depth comes from the pixel format, which is all ffprobe says of it
// for most HEVC and AV1: the master playlist of an AV1 copy names it.
func TestProbeRecordsBitDepth(t *testing.T) {
	testenv.FFmpeg(t)
	for _, c := range []struct {
		pixFmt string
		depth  int
	}{{"yuv420p", 8}, {"yuv420p10le", 10}} {
		file := filepath.Join(t.TempDir(), "v.mkv")
		if out, err := testenv.Command(t, "ffmpeg", "-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=160x92:rate=10:duration=1",
			"-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", c.pixFmt, file).CombinedOutput(); err != nil {
			t.Fatalf("%s: ffmpeg: %v: %s", c.pixFmt, err, out)
		}
		probe, err := ProbeInput(context.Background(), file)
		if err != nil {
			t.Fatal(err)
		}
		if got := probe.Picture.BitDepth; got != c.depth {
			t.Errorf("%s: bit depth %v, want %d", c.pixFmt, got, c.depth)
		}
		if !probe.wantsKeyframes() {
			t.Errorf("%s: an HEVC file in Matroska is not asked for an index", c.pixFmt)
		}
	}
}

// PGS, VobSub and DVB tracks are stored under ffprobe's codec names as image
// tracks, and converted to the engine's names in Reading.Streams().
func TestProbeRecordsImageSubtitles(t *testing.T) {
	testenv.FFmpeg(t)
	dir := t.TempDir()
	sup := filepath.Join(dir, "track.sup")
	if err := os.WriteFile(sup, testenv.PGS(1920, 1080, testenv.Cue{Start: 0.2, End: 0.8, X: 10, Y: 10, W: 100, H: 40}), 0o644); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "film.mkv")
	if out, err := testenv.Command(t, "ffmpeg", "-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=1",
		"-fix_sub_duration", "-i", sup, "-map", "0:v", "-map", "1", "-map", "1", "-map", "1", "-c:v", "libx264", "-preset", "ultrafast",
		"-c:s:0", "copy", "-c:s:1", "dvdsub", "-c:s:2", "dvbsub", "-metadata:s:s:0", "language=eng", "-disposition:s:0", "default+forced", file).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	probe, err := ProbeInput(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	streams := probe.Reading().Streams()
	for pos, want := range []struct {
		index          int
		stored         map[string]any
		engineCodec    string
		supportsExtern bool
	}{
		{
			index:          1,
			stored:         map[string]any{"codec": "hdmv_pgs_subtitle", "language": "eng", "width": 1920.0, "height": 1080.0, "default": true, "forced": true},
			engineCodec:    "PGSSUB",
			supportsExtern: true,
		},
		{
			index:          2,
			stored:         map[string]any{"codec": "dvd_subtitle", "width": 1920.0, "height": 1080.0},
			engineCodec:    "DVDSUB",
			supportsExtern: false,
		},
		{
			index:          3,
			stored:         map[string]any{"codec": "dvb_subtitle"},
			engineCodec:    "DVBSUB",
			supportsExtern: false,
		},
	} {
		encoded, _ := json.Marshal(probe.Tracks[pos])
		var got map[string]any
		_ = json.Unmarshal(encoded, &got)
		want.stored["index"], want.stored["kind"], want.stored["image"] = float64(want.index), "subtitle", true
		for key, value := range want.stored {
			if got[key] != value {
				t.Errorf("track %d: %s is %v, want %v (%v)", want.index, key, got[key], value, got)
			}
		}
		for _, forbidden := range []string{"Type", "DisplayTitle", "SupportsExternalStream", "IsImageSubtitleStream", "text"} {
			if _, has := got[forbidden]; has {
				t.Errorf("track %d: unexpected stored key %q in %v", want.index, forbidden, got)
			}
		}
		if _, has := got["width"]; want.index == 3 && has {
			t.Errorf("track 3: DVB says no size, and width is %v", got["width"])
		}
		stream := streams[pos+1]
		if stream.Codec != want.engineCodec || !stream.IsImage() || stream.SupportsExternalStream != want.supportsExtern {
			t.Errorf("engine stream %d: codec=%q image=%v external=%v", want.index, stream.Codec, stream.IsImage(), stream.SupportsExternalStream)
		}
	}
}

// A Matroska file has no bit rate field for a track, but muxers write one as a
// BPS tag; the probe reads it, since a copied audio track is counted against
// the bitrate cap by it. A track with neither stays without a bitrate.
func TestProbeRecordsAudioBitrate(t *testing.T) {
	testenv.FFmpeg(t)
	cases := []struct {
		name string
		args []string
		want int64
	}{
		{"mp4", []string{"-c:a", "aac", "-b:a", "128k", "v.mp4"}, 128_000},
		{"mkv with a BPS tag", []string{"-c:a", "aac", "-metadata:s:a:0", "BPS=123456", "v.mkv"}, 123456},
		{"mkv with a BPS tag for the language", []string{"-c:a", "aac", "-metadata:s:a:0", "language=eng", "-metadata:s:a:0", "BPS-eng=234567", "v.mkv"}, 234567},
		{"mkv with neither", []string{"-c:a", "flac", "-fflags", "+bitexact", "v.mkv"}, 0},
	}
	for _, c := range cases {
		dir := t.TempDir()
		args := append([]string{"-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=2",
			"-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-c:v", "libx264", "-preset", "ultrafast"}, c.args...)
		args[len(args)-1] = filepath.Join(dir, args[len(args)-1])
		if out, err := testenv.Command(t, "ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("%s: ffmpeg: %v: %s", c.name, err, out)
		}
		probe, err := ProbeInput(context.Background(), args[len(args)-1])
		if err != nil {
			t.Fatal(err)
		}
		var got int64
		for _, track := range probe.Tracks {
			if track.Kind == "audio" {
				got = track.BitRate
			}
		}
		// mp4 reports what the encoder wrote, close to the asked-for rate.
		if got < c.want*95/100 || got > c.want*105/100 {
			t.Errorf("%s: BitRate %d, want %d", c.name, got, c.want)
		}
	}
}

// chapterMetadata is an ffmetadata file with three chapters, the last untitled.
const chapterMetadata = `;FFMETADATA1
[CHAPTER]
TIMEBASE=1/1000
START=0
END=20000
title=Opening
[CHAPTER]
TIMEBASE=1/1000
START=20000
END=45500
title=Middle Part
[CHAPTER]
TIMEBASE=1/1000
START=45500
END=60000
`

func chapteredFilm(t *testing.T, file string, extra ...string) {
	t.Helper()
	meta := filepath.Join(t.TempDir(), "chapters.txt")
	if err := os.WriteFile(meta, []byte(chapterMetadata), 0o644); err != nil {
		t.Fatal(err)
	}
	args := append([]string{"-nostdin", "-v", "error", "-y"}, extra...)
	args = append(args, "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=60", "-i", meta,
		"-map", "0:v", "-map_metadata", "1", "-map_chapters", "1", "-c:v", "libx264", "-preset", "ultrafast", file)
	if out, err := testenv.Command(t, "ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
}

// The probe reads chapters in Matroska and MP4 in whole milliseconds on the
// file's clock (a film whose streams start 2 s late keeps its chapters where
// the file says), with nil for an untitled chapter.
func TestProbeReadsChapters(t *testing.T) {
	testenv.FFmpeg(t)
	for _, c := range []struct {
		name  string
		extra []string
	}{{"v.mkv", nil}, {"v.mp4", nil}, {"late.mkv", []string{"-itsoffset", "2"}}, {"late.mp4", []string{"-itsoffset", "2"}}} {
		file := filepath.Join(t.TempDir(), c.name)
		chapteredFilm(t, file, c.extra...)
		probe, err := ProbeInput(context.Background(), file)
		if err != nil {
			t.Fatal(err)
		}
		want := []media.Chapter{
			{StartMs: 0, Name: media.Ptr("Opening")},
			{StartMs: 20_000, Name: media.Ptr("Middle Part")},
			{StartMs: 45_500, Name: nil},
		}
		if len(probe.Chapters) != len(want) {
			t.Fatalf("%s: %d chapters: %+v", c.name, len(probe.Chapters), probe.Chapters)
		}
		for i, w := range want {
			got := probe.Chapters[i]
			if got.StartMs != w.StartMs || (got.Name == nil) != (w.Name == nil) || (w.Name != nil && *got.Name != *w.Name) {
				t.Errorf("%s: chapter %d is %+v, want %+v", c.name, i, got, w)
			}
		}
	}

	// A file with none has an empty list, not nil: that is how a scan knows it looked.
	file := filepath.Join(t.TempDir(), "plain.mkv")
	if out, err := testenv.Command(t, "ffmpeg", "-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=1",
		"-c:v", "libx264", "-preset", "ultrafast", file).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	probe, err := ProbeInput(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	if probe.Chapters == nil || len(probe.Chapters) != 0 {
		t.Errorf("a file without chapters: %#v", probe.Chapters)
	}
}

// QuickTime keeps chapters in a text track that the video's track points to
// (tref/chap). ffmpeg reads the chapters and lists the track as data, so it
// must not appear as a subtitle track a viewer could pick.
func TestProbeReadsQuickTimeChapterTrack(t *testing.T) {
	testenv.FFmpeg(t)
	dir := t.TempDir()
	srt := filepath.Join(dir, "chapters.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:20,000\nOpening\n\n2\n00:00:20,000 --> 00:01:00,000\nMiddle Part\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(dir, "plain.mp4")
	if out, err := testenv.Command(t, "ffmpeg", "-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=60",
		"-i", srt, "-map", "0:v", "-map", "1:s", "-c:v", "libx264", "-preset", "ultrafast", "-c:s", "mov_text", plain).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	data, err := os.ReadFile(plain)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "quicktime.mp4")
	if err := os.WriteFile(file, pointVideoAtTextTrack(t, data), 0o644); err != nil {
		t.Fatal(err)
	}
	probe, err := ProbeInput(context.Background(), file)
	if err != nil {
		t.Fatal(err)
	}
	if len(probe.Chapters) != 2 || probe.Chapters[0].Name == nil || *probe.Chapters[0].Name != "Opening" || probe.Chapters[1].StartMs != 20_000 {
		t.Errorf("chapters %+v", probe.Chapters)
	}
	for _, track := range probe.Tracks {
		if track.Kind == "subtitle" {
			t.Errorf("the chapter track is listed as a subtitle track: %+v", track)
		}
	}
}

// pointVideoAtTextTrack adds the video track's tref/chap box naming the text
// track, as QuickTime writes it. ffmpeg's mp4 muxer puts the moov last, so no
// chunk offset moves.
func pointVideoAtTextTrack(t *testing.T, file []byte) []byte {
	t.Helper()
	type box struct {
		at, size int
		kind     string
	}
	children := func(from, to int) (list []box) {
		for at := from; at < to; {
			size := int(binary.BigEndian.Uint32(file[at:]))
			list = append(list, box{at, size, string(file[at+4 : at+8])})
			at += size
		}
		return list
	}
	var moov box
	for _, b := range children(0, len(file)) {
		if b.kind == "moov" {
			moov = b
		}
	}
	var video box
	var textID uint32
	for _, trak := range children(moov.at+8, moov.at+moov.size) {
		if trak.kind != "trak" {
			continue
		}
		var id uint32
		var handler string
		for _, b := range children(trak.at+8, trak.at+trak.size) {
			switch b.kind {
			case "tkhd": // Version 0: the track ID follows 8 bytes of header, version, flags and two dates.
				id = binary.BigEndian.Uint32(file[b.at+20:])
			case "mdia":
				for _, m := range children(b.at+8, b.at+b.size) {
					if m.kind == "hdlr" {
						handler = string(file[m.at+16 : m.at+20])
					}
				}
			}
		}
		switch handler {
		case "vide":
			video = trak
		case "sbtl", "text":
			textID = id
		}
	}
	if video.size == 0 || textID == 0 {
		t.Fatal("the fixture has no video track and text track")
	}
	tref := binary.BigEndian.AppendUint32(nil, 20)
	tref = append(tref, "tref"...)
	tref = binary.BigEndian.AppendUint32(tref, 12)
	tref = append(tref, "chap"...)
	tref = binary.BigEndian.AppendUint32(tref, textID)
	for _, b := range []box{video, moov} {
		binary.BigEndian.PutUint32(file[b.at:], uint32(b.size+len(tref)))
	}
	end := video.at + video.size
	return slices.Concat(file[:end], tref, file[end:])
}

// dolbyVisionFilms are the films of compat/captures/dolby-vision-12.4.json, by
// the name they have there.
var dolbyVisionFilms = map[string]struct {
	film    testenv.HDRFilm
	wantHDR string
}{
	"Plain Sdr Film (1990)":            {testenv.HDRFilm{Base: "sdr"}, "sdr"},
	"Plain Pq Film (1991)":             {testenv.HDRFilm{Base: "pq"}, "hdr10"},
	"Plain Hlg Film (1992)":            {testenv.HDRFilm{Base: "hlg"}, "hlg"},
	"Plain Plus Film (1993)":           {testenv.HDRFilm{Base: "pq", HDR10Plus: true}, "hdr10-plus"},
	"Dolby Five Film (1994)":           {testenv.HDRFilm{Base: "pq", DVProfile: 5}, "dolby-vision"},
	"Dolby Seven Film (1995)":          {testenv.HDRFilm{Base: "pq", DVProfile: 7, DVCompat: 6, DVEnhancement: true}, "dolby-vision"},
	"Dolby Eight One Film (1996)":      {testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1}, "dolby-vision"},
	"Dolby Eight Two Film (1997)":      {testenv.HDRFilm{Base: "sdr", DVProfile: 8, DVCompat: 2}, "dolby-vision"},
	"Dolby Eight Four Film (1998)":     {testenv.HDRFilm{Base: "hlg", DVProfile: 8, DVCompat: 4}, "dolby-vision"},
	"Dolby Eight Zero Film (1999)":     {testenv.HDRFilm{Base: "pq", DVProfile: 8}, "dolby-vision"},
	"Dolby Eight Three Film (2000)":    {testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 3}, "dolby-vision"},
	"Dolby Ten Film (2001)":            {testenv.HDRFilm{Base: "av1", DVProfile: 10, DVCompat: 1}, "dolby-vision"},
	"Dolby Eight One Plus Film (2002)": {testenv.HDRFilm{Base: "pq", HDR10Plus: true, DVProfile: 8, DVCompat: 1}, "dolby-vision"},
	"Dolby Seven Plus Film (2003)":     {testenv.HDRFilm{Base: "pq", HDR10Plus: true, DVProfile: 7, DVCompat: 6, DVEnhancement: true}, "dolby-vision"},
	"Dolby Five Plus Film (2004)":      {testenv.HDRFilm{Base: "pq", HDR10Plus: true, DVProfile: 5}, "dolby-vision"},
}

// The probe stores raw HDR and Dolby Vision facts without Jellyfin labels,
// derives Picture.HDR() from them, and Reading.Streams() reproduces the engine
// fields the playback decision depends on.
func TestProbeRecordsHDRAndDolbyVisionAndConvertsForEngine(t *testing.T) {
	testenv.FFmpeg(t)
	raw, err := os.ReadFile("../../compat/captures/dolby-vision-12.4.json")
	if err != nil {
		t.Fatal(err)
	}
	var capture struct {
		Files map[string]struct{ Video map[string]any }
	}
	if err := json.Unmarshal(raw, &capture); err != nil {
		t.Fatal(err)
	}
	for name, tc := range dolbyVisionFilms {
		t.Run(name, func(t *testing.T) {
			film := tc.film
			film.Seconds = 1
			file := filepath.Join(t.TempDir(), "film.mp4")
			if err := testenv.MakeHDRFilm(file, film); err != nil {
				t.Fatal(err)
			}
			probe, err := ProbeInput(context.Background(), file)
			if err != nil {
				t.Fatal(err)
			}
			if probe.Picture == nil {
				t.Fatal("no picture")
			}
			if got := probe.Picture.HDR(); got != tc.wantHDR {
				t.Errorf("Picture.HDR() = %q, want %q", got, tc.wantHDR)
			}
			encoded, _ := json.Marshal(probe.Picture)
			var stored map[string]any
			_ = json.Unmarshal(encoded, &stored)
			for _, forbidden := range []string{"Type", "VideoRange", "VideoRangeType", "VideoDoViTitle", "DisplayTitle",
				"DvProfile", "DvLevel", "DvVersionMajor", "DvVersionMinor", "RpuPresentFlag", "ElPresentFlag", "BlPresentFlag",
				"DvBlSignalCompatibilityId", "Hdr10PlusPresentFlag", "hdr", "baseLayer"} {
				if _, has := stored[forbidden]; has {
					t.Errorf("stored picture has forbidden key %q: %s", forbidden, encoded)
				}
			}
			encodedAudio, _ := json.Marshal(probe.Tracks[0])
			var storedAudio map[string]any
			_ = json.Unmarshal(encodedAudio, &storedAudio)
			for _, forbidden := range []string{"VideoRange", "VideoRangeType", "DisplayTitle", "Type"} {
				if _, has := storedAudio[forbidden]; has {
					t.Errorf("stored audio has forbidden key %q: %s", forbidden, encodedAudio)
				}
			}

			// Verify Reading.Streams() feeds the engine the exact same values.
			stream := probe.Reading().Streams()[0]
			want := capture.Files[name].Video
			if stream.VideoRange != want["VideoRange"] || stream.VideoRangeType != want["VideoRangeType"] {
				t.Errorf("engine range=%q/%q, want %v/%v", stream.VideoRange, stream.VideoRangeType, want["VideoRange"], want["VideoRangeType"])
			}
			checkOptInt := func(field string, got *int) {
				wantVal, wantSet := want[field]
				if !wantSet {
					if got != nil {
						t.Errorf("%s = %d, want nil", field, *got)
					}
					return
				}
				if got == nil || float64(*got) != wantVal {
					t.Errorf("%s = %v, want %v", field, got, wantVal)
				}
			}
			checkOptInt("DvProfile", stream.DvProfile)
			checkOptInt("DvLevel", stream.DvLevel)
			checkOptInt("DvBlSignalCompatibilityId", stream.DvBlSignalCompatibilityID)
			wantPlus, hasPlus := want["Hdr10PlusPresentFlag"].(bool)
			if hasPlus != (stream.Hdr10PlusPresentFlag != nil && *stream.Hdr10PlusPresentFlag == wantPlus) {
				t.Errorf("Hdr10PlusPresentFlag = %v, want %v (%v)", stream.Hdr10PlusPresentFlag, wantPlus, hasPlus)
			}
		})
	}
}
