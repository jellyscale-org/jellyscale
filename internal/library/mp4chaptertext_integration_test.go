//go:build integration

package library

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"unicode/utf16"
)

func chaptersRead(t *testing.T, body []byte) (read, probed any) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "film.mp4")
	if err := os.WriteFile(file, body, 0o644); err != nil {
		t.Fatal(err)
	}
	probe, err := readParityFilm(t, file)
	if err != nil {
		t.Fatal(err)
	}
	return parityFacts(t, probe.Chapters), defaultParityChapters(t, file)
}

// An edit that starts after the first entry counts that entry back from the
// edit's start, and the entries inside it on from there.
func TestChaptersAfterAnEditThatSkipsEntriesKeepFFprobesTimes(t *testing.T) {
	body := bytes.ReplaceAll(parityChapterFilm(t), []byte("chpl"), []byte("free"))
	entry := parityTextLayout(t, body).elst + 16
	binary.BigEndian.PutUint32(body[entry:], 1_500)
	binary.BigEndian.PutUint32(body[entry+4:], 800)
	read, probed := chaptersRead(t, body)
	if !reflect.DeepEqual(read, probed) {
		t.Errorf("chapters:\n read  %#v\nffprobe %#v", read, probed)
	}
}

// quickTimeName is an entry as QuickTime writes UTF-16: its length counts the
// byte order mark.
func quickTimeName(name string, trailer []byte) []byte {
	words := utf16.Encode([]rune(name))
	entry := binary.BigEndian.AppendUint16(nil, uint16(2+2*len(words)))
	entry = append(entry, 0xfe, 0xff)
	for _, word := range words {
		entry = binary.BigEndian.AppendUint16(entry, word)
	}
	return append(entry, trailer...)
}

func chapterNames(t *testing.T, body []byte) []string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "film.mp4")
	if err := os.WriteFile(file, body, 0o644); err != nil {
		t.Fatal(err)
	}
	probe, err := readParityFilm(t, file)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, chapter := range probe.Chapters {
		name := ""
		if named, ok := chapter["Name"].(*string); ok && named != nil {
			name = *named
		}
		names = append(names, name)
	}
	return names
}

func TestUTF16ChapterNamesWhoseLengthCountsTheMarkAreRead(t *testing.T) {
	base := bytes.ReplaceAll(parityChapterFilm(t), []byte("chpl"), []byte("free"))
	// The "encd" box Apple's tools put after a name.
	encoding := []byte{0, 0, 0, 12, 'e', 'n', 'c', 'd', 0, 0, 1, 0}
	for _, each := range []struct {
		name    string
		trailer []byte
	}{{"with its encoding after it", encoding}, {"alone", nil}} {
		t.Run(each.name, func(t *testing.T) {
			entries := [][]byte{quickTimeName("A", each.trailer), quickTimeName("é", each.trailer), quickTimeName("C", each.trailer)}
			body := parityWriteSamples(t, base, entries)
			if got := chapterNames(t, body); !slices.Equal(got, []string{"A", "é", "C"}) {
				t.Errorf("chapter names %q; want A, é, C", got)
			}
			// Alone, ffprobe runs on into the next entry, which we don't follow.
			if each.trailer != nil {
				if read, probed := chaptersRead(t, body); !reflect.DeepEqual(read, probed) {
					t.Errorf("chapters:\n read  %#v\nffprobe %#v", read, probed)
				}
			}
		})
	}
}
