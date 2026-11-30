//go:build integration

package library

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

const parityChapterMetadata = `;FFMETADATA1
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

func parityChapterFilm(t *testing.T, extra ...string) []byte {
	t.Helper()
	testenv.FFmpeg(t)
	meta := filepath.Join(t.TempDir(), "chapters.txt")
	if err := os.WriteFile(meta, []byte(parityChapterMetadata), 0o644); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "film.mp4")
	args := []string{"-nostdin", "-v", "error", "-y"}
	args = append(args, extra...)
	args = append(args, "-f", "lavfi", "-i", "color=c=blue:size=160x90:rate=10:duration=2", "-i", meta,
		"-map", "0:v", "-map_chapters", "1", "-c:v", "libx264", "-preset", "ultrafast", file)
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	return fileBytesForParity(t, file)
}

func fileBytesForParity(t *testing.T, file string) []byte {
	t.Helper()
	body, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestMP4ChaptersMatchDefaultFFprobe(t *testing.T) {
	base := parityChapterFilm(t)
	textRenamed := bytes.Clone(base)
	textAt := parityTextLayout(t, textRenamed).samples[0].start + 2
	copy(textRenamed[textAt:textAt+len("Closing")], "Closing")
	neroRenamed := bytes.Clone(base)
	neroAt := bytes.Index(neroRenamed, []byte("Opening"))
	if neroAt < 0 {
		t.Fatal("the fixture has no Nero chapter name")
	}
	copy(neroRenamed[neroAt:], "NeroOne")
	edited := bytes.Clone(base)
	layout := parityTextLayout(t, edited)
	entry := layout.elst + 16
	binary.BigEndian.PutUint32(edited[entry:], 40_000)
	binary.BigEndian.PutUint32(edited[entry+4:], 20_000)
	scaled := bytes.Clone(base)
	binary.BigEndian.PutUint32(scaled[parityTextLayout(t, scaled).mdhd+20:], 2000)
	invalidText := bytes.Clone(base)
	invalidAt := parityTextLayout(t, invalidText).samples[0].start
	binary.BigEndian.PutUint16(invalidText[invalidAt:], 0xffff)
	invalidNero := bytes.ReplaceAll(base, []byte("chap"), []byte("free"))
	chpl := bytes.LastIndex(invalidNero, []byte("chpl")) - 4
	if chpl < 0 {
		t.Fatal("the fixture has no Nero chapter box")
	}
	version := invalidNero[chpl+8]
	offset := 9
	if version == 0 {
		offset = 5
	}
	invalidNero[chpl+8+offset+8] = 0xff

	cases := []struct {
		name string
		body []byte
	}{
		{"text and Nero", base},
		{"text takes precedence", textRenamed},
		{"Nero changes do not replace text names", neroRenamed},
		{"text only", bytes.ReplaceAll(base, []byte("chpl"), []byte("free"))},
		{"Nero only", bytes.ReplaceAll(base, []byte("chap"), []byte("free"))},
		{"an empty edit", parityChapterFilm(t, "-itsoffset", "2")},
		{"a trimmed edit", edited},
		{"different movie and track timescales", scaled},
		{"UTF-8", parityWithEncoding(t, base, "utf8")},
		{"UTF-16 big endian", parityWithEncoding(t, base, "utf16be")},
		{"UTF-16 little endian", parityWithEncoding(t, base, "utf16le")},
		{"an invalid text entry", invalidText},
		{"an invalid Nero entry", invalidNero},
	}
	for _, each := range cases {
		t.Run(each.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "film.mp4")
			if err := os.WriteFile(file, each.body, 0o644); err != nil {
				t.Fatal(err)
			}
			probe, err := readParityFilm(t, file)
			if err != nil {
				t.Fatal(err)
			}
			want := defaultParityChapters(t, file)
			got := parityFacts(t, probe.Chapters)
			if !reflect.DeepEqual(got, want) {
				t.Errorf("chapters:\n got %#v\nwant %#v", got, want)
			}
		})
	}
}

func TestMP4ChapterTracksAreHiddenOnlyWhenLinked(t *testing.T) {
	base := parityChapterFilm(t)
	for _, each := range []struct {
		name      string
		body      []byte
		subtitles int
	}{
		{"linked", base, 0},
		{"unlinked", bytes.ReplaceAll(base, []byte("chap"), []byte("free")), 1},
	} {
		t.Run(each.name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "film.mp4")
			if err := os.WriteFile(file, each.body, 0o644); err != nil {
				t.Fatal(err)
			}
			probe, err := readParityFilm(t, file)
			if err != nil {
				t.Fatal(err)
			}
			count := 0
			for _, track := range probe.Reading().Tracks {
				if track.Type == "Subtitle" {
					count++
				}
			}
			if count != each.subtitles {
				t.Errorf("%d subtitle tracks; want %d", count, each.subtitles)
			}
		})
	}
}

func TestMP4ReadingProbesIgnoreChapters(t *testing.T) {
	file := filepath.Join(t.TempDir(), "film.mp4")
	if err := os.WriteFile(file, parityChapterFilm(t), 0o644); err != nil {
		t.Fatal(err)
	}
	real, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "calls")
	bin := t.TempDir()
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >>'" + log + "'\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := readParityFilm(t, file); err != nil {
		t.Fatal(err)
	}
	calls := strings.Split(strings.TrimSpace(string(fileBytesForParity(t, log))), "\n")
	if len(calls) < 2 {
		t.Fatalf("only %d probes ran; want the description and video end", len(calls))
	}
	for _, call := range calls {
		if !strings.Contains(call, "-ignore_chapters 1") {
			t.Errorf("a reading probe did not ignore chapters: %s", call)
		}
	}
}

func TestMP4ChapterReadsNameTheRealPictureAfterAChapterTrack(t *testing.T) {
	testenv.FFmpeg(t)
	file := filepath.Join(t.TempDir(), "chapter-video.mp4")
	if err := testenv.MakeHDRFilm(file, testenv.HDRFilm{Base: "pq", HDR10Plus: true, Seconds: 2}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, parityVideoChapterFirst(t, fileBytesForParity(t, file)), 0o644); err != nil {
		t.Fatal(err)
	}
	probe, err := readParityFilm(t, file)
	if err != nil {
		t.Fatal(err)
	}
	if probe.Picture.Index != 1 || probe.PictureNumber != 1 || probe.Picture.Codec != "hevc" || probe.Picture.VideoRangeType != "HDR10Plus" {
		t.Errorf("the real picture is %+v, stream %d; want the second HEVC HDR10+ stream", probe.Picture, probe.PictureNumber)
	}
	for _, track := range probe.Reading().Tracks {
		if track.Type != "Audio" {
			t.Errorf("the video chapter track left a %s track", track.Type)
		}
	}
	if len(probe.Chapters) != 0 {
		t.Errorf("the video chapter track left chapters %v", probe.Chapters)
	}
	if len(probe.Keyframes) == 0 || probe.VideoEnd <= 0 {
		t.Errorf("the real picture has keyframes %v and end %d", probe.Keyframes, probe.VideoEnd)
	}
}

func readParityFilm(t *testing.T, file string) (Probe, error) {
	t.Helper()
	films := store.NewPosix(filepath.Dir(file))
	object, err := films.Stat(context.Background(), filepath.Base(file))
	if err != nil {
		t.Fatal(err)
	}
	return ReadFilm(context.Background(), films, object, slog.New(slog.DiscardHandler))
}

func defaultParityChapters(t *testing.T, file string) []namedChapter {
	t.Helper()
	output, err := exec.Command("ffprobe", "-v", "error", "-show_chapters", "-of", "json", file).Output()
	if err != nil {
		t.Fatal(err)
	}
	var parsed ffprobeOutput
	if err := json.Unmarshal(output, &parsed); err != nil {
		t.Fatal(err)
	}
	chapters := []namedChapter{}
	for _, chapter := range parsed.Chapters {
		start, err := strconv.ParseFloat(chapter.StartTime, 64)
		if err != nil {
			t.Fatalf("chapter start %q", chapter.StartTime)
		}
		chapters = append(chapters, namedChapter{startMs: int64(start * 1000), name: chapter.Tags["title"]})
	}
	return chapters
}

func parityFacts(t *testing.T, raw []map[string]any) []namedChapter {
	t.Helper()
	if raw == nil {
		t.Fatal("chapters are unread, not an empty list")
	}
	chapters := make([]namedChapter, 0, len(raw))
	for _, fact := range raw {
		start, ok := fact["StartMs"].(int64)
		if !ok {
			t.Fatalf("chapter start is %#v", fact["StartMs"])
		}
		name := ""
		if fact["Name"] != nil {
			pointer, named := fact["Name"].(*string)
			if !named {
				t.Fatalf("chapter name is %#v", fact["Name"])
			}
			if pointer != nil {
				name = *pointer
			}
		}
		chapters = append(chapters, namedChapter{startMs: start, name: name})
	}
	return chapters
}
