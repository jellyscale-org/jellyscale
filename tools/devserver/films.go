package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"jellyscale/internal/testenv"
)

// Every title is a coined word, so that none is a real film's, and every picture and sound is generated. A task that
// teaches the server a new kind of film adds one here.

const seconds = "30"

// maker writes files under a folder, and keeps the first error.
type maker struct {
	ctx     context.Context
	root    string
	scratch string
	made    int // Gives each film its own picture and tone, so no two are taken for copies.
	err     error
}

func (m *maker) path(name string) string {
	path := filepath.Join(m.root, filepath.FromSlash(name))
	if m.err == nil {
		m.err = os.MkdirAll(filepath.Dir(path), 0o755)
	}
	return path
}

func (m *maker) write(path string, data []byte) string {
	if m.err == nil {
		m.err = os.WriteFile(path, data, 0o644)
	}
	return path
}

// source writes an input file that is not part of the collection.
func (m *maker) source(name, text string) string {
	return m.write(filepath.Join(m.scratch, name), []byte(text))
}

func (m *maker) ffmpeg(args ...string) {
	if m.err == nil {
		_, m.err = run(m.ctx, "ffmpeg", append([]string{"-nostdin", "-v", "error", "-y"}, args...)...)
	}
}

// inputs are a picture and a tone no earlier film had.
func (m *maker) inputs(size string) []string {
	m.made++
	return []string{
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%s:rate=24:duration=%s,hue=h=%d", size, seconds, m.made*23),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:sample_rate=48000:duration=%s", 200+m.made*20, seconds),
	}
}

// film writes a plain H.264 film with one English sound track.
func (m *maker) film(name, size string) {
	args := append(m.inputs(size), "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-metadata:s:a:0", "language=eng")
	m.ffmpeg(append(args, m.path(name))...)
}

func (m *maker) hdr(name string, film testenv.HDRFilm) {
	film.Seconds = 30
	path := m.path(name)
	if m.err == nil {
		m.err = testenv.MakeHDRFilm(path, film)
	}
}

func cues(text string) []testenv.Cue {
	return []testenv.Cue{{Start: 1, End: 8, X: 40, Y: 40, W: 160, H: 24}, {Start: 10, End: 20, X: 40, Y: 40, W: 120, H: 24}}
}

func srt(word string) string {
	return "1\n00:00:01,000 --> 00:00:08,000\n" + word + " one\n\n2\n00:00:10,000 --> 00:00:20,000\n" + word + " two\n"
}

const ass = `[Script Info]
ScriptType: v4.00+

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, Alignment
Style: Default,Arial,28,&H0000FFFF,8

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:01.00,0:00:08.00,Default,,0,0,0,,A styled line at the top
`

const vtt = "WEBVTT\n\n00:00:01.000 --> 00:00:08.000\nuna linea\n"

const chapters = `;FFMETADATA1
[CHAPTER]
TIMEBASE=1/1000
START=0
END=10000
title=Setting out
[CHAPTER]
TIMEBASE=1/1000
START=10000
END=20000
title=The crossing
[CHAPTER]
TIMEBASE=1/1000
START=20000
END=30000
`

// manyTracks is a film with several sound tracks, each kind of subtitle inside it, and chapters.
func (m *maker) manyTracks(name string) {
	args := append(m.inputs("1280x720"),
		"-i", m.source("forced.srt", srt("forced")),
		"-i", m.source("hearing.srt", srt("heard")),
		"-i", m.source("styled.ass", ass),
		"-f", "sup", "-i", m.write(filepath.Join(m.scratch, "inside.sup"), testenv.PGS(1280, 720, cues("pgs")...)),
		"-f", "ffmetadata", "-i", m.source("chapters.txt", chapters),
		"-map", "0:v", "-map", "1:a", "-map", "1:a", "-map", "1:a", "-map", "1:a", "-map", "1:a",
		"-map", "2:s", "-map", "3:s", "-map", "4:s", "-map", "5:s", "-map_chapters", "6",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a:0", "aac", "-c:a:1", "ac3", "-c:a:2", "eac3", "-c:a:3", "aac", "-c:a:4", "aac",
		"-c:s:0", "srt", "-c:s:1", "srt", "-c:s:2", "ass", "-c:s:3", "copy",
		"-metadata:s:a:0", "language=eng", "-disposition:a:0", "default",
		"-metadata:s:a:1", "language=fre", "-disposition:a:1", "0",
		"-metadata:s:a:2", "language=jpn", "-disposition:a:2", "0",
		"-metadata:s:a:3", "language=eng", "-disposition:a:3", "comment",
		"-metadata:s:a:4", "language=eng", "-disposition:a:4", "visual_impaired",
		"-metadata:s:s:0", "language=eng", "-disposition:s:0", "forced",
		"-metadata:s:s:1", "language=ger", "-disposition:s:1", "hearing_impaired",
		"-metadata:s:s:2", "language=spa", "-disposition:s:2", "0",
		"-metadata:s:s:3", "language=ita", "-disposition:s:3", "0",
	)
	m.ffmpeg(append(args, m.path(name))...)
}

// mp4Tracks is an MP4 with two sound tracks and MP4's own text subtitles.
func (m *maker) mp4Tracks(name string) {
	args := append(m.inputs("1280x720"),
		"-i", m.source("english.srt", srt("english")),
		"-i", m.source("french.srt", srt("francais")),
		"-map", "0:v", "-map", "1:a", "-map", "1:a", "-map", "2:s", "-map", "3:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", "-c:s", "mov_text",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=fre",
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=fre",
	)
	m.ffmpeg(append(args, m.path(name))...)
}

// besideFiles is a film with each kind of subtitle file, and a sound file, beside it.
func (m *maker) besideFiles(stem string) {
	m.film(stem+".mkv", "1280x720")
	m.write(m.path(stem+".en.srt"), []byte(srt("english")))
	m.write(m.path(stem+".en.sdh.srt"), []byte(srt("heard")))
	m.write(m.path(stem+".fr.forced.srt"), []byte(srt("force")))
	m.write(m.path(stem+".de.ass"), []byte(ass))
	m.write(m.path(stem+".es.vtt"), []byte(vtt))
	m.write(m.path(stem+".nl.sup"), testenv.PGS(1280, 720, cues("pgs")...))
	idx, sub := testenv.VobSub(720, 480, cues("vobsub")...)
	m.write(m.path(stem+".idx"), idx)
	m.write(m.path(stem+".sub"), sub)
	m.ffmpeg("-f", "lavfi", "-i", "sine=frequency=300:duration="+seconds, "-c:a", "ac3",
		"-metadata:s:a:0", "language=ita", m.path(stem+".ita.mka"))
}

// dvd is an SD, anamorphic MPEG-2 film with image subtitles inside it, as a DVD rip is.
func (m *maker) dvd(name string) {
	idx, sub := testenv.VobSub(720, 480, cues("vobsub")...)
	index := m.write(filepath.Join(m.scratch, "dvd.idx"), idx)
	m.write(filepath.Join(m.scratch, "dvd.sub"), sub)
	args := append(m.inputs("720x480"), "-i", index,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-vf", "setsar=32/27",
		"-c:v", "mpeg2video", "-c:a", "ac3", "-c:s", "copy",
		"-metadata:s:a:0", "language=eng", "-metadata:s:s:0", "language=eng")
	m.ffmpeg(append(args, m.path(name))...)
}

// episode writes an episode with two languages of sound and one of subtitles.
func (m *maker) episode(name string) {
	args := append(m.inputs("640x360"), "-i", m.source("episode.srt", srt("episode")),
		"-map", "0:v", "-map", "1:a", "-map", "1:a", "-map", "2:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-c:a", "aac", "-c:s", "srt",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=ger", "-metadata:s:s:0", "language=eng")
	m.ffmpeg(append(args, m.path(name))...)
}

// surround is a film whose sound tracks have names and more than two channels.
func (m *maker) surround(name string) {
	args := append(m.inputs("1280x720"),
		"-map", "0:v", "-map", "1:a", "-map", "1:a", "-map", "1:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
		"-c:a:0", "ac3", "-ac:a:0", "6", "-c:a:1", "eac3", "-ac:a:1", "6", "-c:a:2", "flac", "-ac:a:2", "8",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:0", "title=Surround 5.1",
		"-metadata:s:a:1", "language=fre", "-metadata:s:a:1", "title=Version française 5.1",
		"-metadata:s:a:2", "language=eng", "-metadata:s:a:2", "title=Lossless 7.1",
	)
	m.ffmpeg(append(args, m.path(name))...)
}

// ultraHD is a 2160p film, compressed hard so that it stays small and quick to make.
func (m *maker) ultraHD(name string) {
	args := append(m.inputs("3840x2160"), "-c:v", "libx264", "-preset", "superfast", "-crf", "38", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-metadata:s:a:0", "language=eng")
	m.ffmpeg(append(args, m.path(name))...)
}

// soundOnly writes a file named as a film that holds no picture.
func (m *maker) soundOnly(name string) {
	m.ffmpeg("-f", "lavfi", "-i", "sine=frequency=400:duration="+seconds, "-c:a", "aac", m.path(name))
}

// poster writes a picture of a poster's shape.
func (m *maker) poster(name string) {
	m.made++
	m.ffmpeg("-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=600x900,hue=h=%d", m.made*23),
		"-frames:v", "1", "-update", "1", m.path(name))
}

// unreadable writes a file the server lists and says why it can't use.
func (m *maker) unreadable(name string) {
	data := make([]byte, 2<<20)
	_, _ = rand.Read(data) // Never fails: crypto/rand ends the program instead.
	m.write(m.path(name), data)
}

func makeCollection(ctx context.Context, root string) error {
	scratch, err := os.MkdirTemp("", "jellyscale-dev-inputs-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	m := &maker{ctx: ctx, root: root, scratch: scratch}

	// Several versions of one film, and a cut of its own.
	m.film("Vessimarq (2019)/Vessimarq (2019).mkv", "1920x1080")
	m.film("Vessimarq (2019)/Vessimarq.2019.480p.mp4", "854x480")
	m.film("Vessimarq (2019)/Vessimarq (2019) - Director's Cut.mkv", "1280x720")

	m.manyTracks("The Polyquorum (2021).mkv")
	m.mp4Tracks("Mubbrelin (2008).mp4")
	m.besideFiles("Sidrelloq (2015)/Sidrelloq (2015)")
	m.dvd("Dovandrelle (1998).mkv")
	m.surround("Ombrasquet (2021).mkv")
	m.ultraHD("Quorvandine (2022).mkv")
	m.film("Зелмирка (2017).mkv", "640x360")

	// HDR, Dolby Vision and AV1. The first is also there in SDR.
	m.hdr("Hadrimelk (2020)/Hadrimelk (2020).mp4", testenv.HDRFilm{Base: "pq"})
	m.film("Hadrimelk (2020)/Hadrimelk.2020.1080p.mkv", "1920x1080")
	m.hdr("Lumagreffe (2018).mp4", testenv.HDRFilm{Base: "hlg"})
	m.hdr("Dobravique (2023).mp4", testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1})
	m.hdr("Tenplavo (2022).mp4", testenv.HDRFilm{Base: "pq", HDR10Plus: true})
	av1 := slices.Concat(m.inputs("1280x720"), []string{
		"-c:v", "libsvtav1", "-preset", "12", "-pix_fmt", "yuv420p10le", "-c:a", "libopus", "-metadata:s:a:0", "language=eng",
	})
	m.ffmpeg(append(av1, m.path("Avtrobel (2024).mkv"))...)

	// Names that show how a list sorts and jumps to a letter.
	for _, name := range []string{"2 Brindlequins (2010)", "10 Brindlequins (2011)", "Éblorvane (2012)", "Marquevost (1987)", "Wintrelque"} {
		m.film(name+".mkv", "640x360")
	}
	m.film("Jorvalune (2005) - Part 1.mkv", "640x360")
	m.film("Jorvalune (2005) - Part 2.mkv", "640x360")

	// Films that can't be used, each for its own reason.
	m.unreadable("Discavorn (2003).iso")
	m.unreadable("Tornavequ (2007).mkv")
	m.soundOnly("Murmellisk (2014).mkv")
	m.unreadable("Drovaquine (2006)/BDMV/STREAM/00000.m2ts") // A disc folder.

	for _, name := range strings.Fields("S01E01_-_First_Sample S01E02_-_Second_Sample S01E03 S02E01-E02_-_Double_Sample") {
		season := "Season " + name[1:3]
		m.episode("Kestravolt (2016)/" + season + "/Kestravolt - " + strings.ReplaceAll(name, "_", " ") + ".mkv")
	}
	m.episode("Kestravolt (2016)/Specials/Kestravolt - S00E01 - Special Sample.mkv")
	m.episode("Nuvellisk (2020)/Season 1/Nuvellisk - 1x01 - First Sample.mkv")
	m.episode("Nuvellisk (2020)/Season 1/Nuvellisk - 1x02 - Second Sample.mkv")

	// Posters, in each place one is found. The other titles have none.
	m.poster("Vessimarq (2019)/Vessimarq (2019).jpg")
	m.poster("Hadrimelk (2020)/poster.jpg")
	m.poster("The Polyquorum (2021)-poster.jpg")
	m.poster("Зелмирка (2017).jpg")
	m.poster("Kestravolt (2016)/poster.jpg")
	return m.err
}
