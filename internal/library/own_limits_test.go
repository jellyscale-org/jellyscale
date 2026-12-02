package library

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/store"
)

// written is one file in a store of its own.
func written(t *testing.T, key string, body []byte) (store.Store, store.Object) {
	t.Helper()
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, key), body, 0o644); err != nil {
		t.Fatal(err)
	}
	files := store.NewPosix(folder)
	object, err := files.Stat(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	return files, object
}

func TestMoreTopLevelBoxesThanAreWalkedAreOurLimit(t *testing.T) {
	body := append(testMP4Box("ftyp", []byte("isom")), bytes.Repeat(testMP4Box("free"), 1_100)...)
	files, object := written(t, "film.mp4", append(body, mp4WithSyncSamples(1)...))
	_, _, err := Open(files, object).mp4Description(context.Background())
	if limitName(err) != "top-level elements" {
		t.Errorf("a film with 1,100 boxes before its index: %v; want our limit on top-level elements", err)
	}
}

// An index left out because the attempt had read all it may is not said to hold
// too many entries.
func TestAnIndexLeftOutForWhatAReadingMayTakeSaysWhich(t *testing.T) {
	files, object := written(t, "film.mp4", mp4WithSyncSamples(3))
	file := Open(files, object).indexFile(context.Background())
	file.bounded.requests = maxDescriptionRequests
	probe := Probe{Container: "mp4"}
	err := fillIndexWith(context.Background(), file, "", &probe, slog.New(slog.DiscardHandler), &readingInput{})
	if err != nil || !probe.KeyframesOverLimit || probe.KeyframesLimit != "requests" {
		t.Errorf("the keyframe index: over limit %v on %q (%v); want over the limit on requests",
			probe.KeyframesOverLimit, probe.KeyframesLimit, err)
	}
}

// A line longer than a scanner takes by default is within the index's limit,
// and doesn't make the file a damaged one.
func TestALongLineInAVobSubIndexIsRead(t *testing.T) {
	index := "# " + strings.Repeat("x", 100_000) + "\nid: en, index: 0\n"
	files, object := written(t, "film.idx", []byte(index))
	found, err := ReadBeside(context.Background(), files, "film.mkv", Beside{File: object})
	if err != nil || len(found.Tracks) != 1 {
		t.Errorf("%d tracks and %v; want the one track the index names", len(found.Tracks), err)
	}
}

// Several tracks link to a film's one chapter track, as common tools write it.
func TestAChapterTrackSeveralTracksLinkToCountsOnceAgainstTheLimit(t *testing.T) {
	handled := func(id uint32, kind string, more ...[]byte) []byte {
		header, handler := make([]byte, 24), make([]byte, 12)
		binary.BigEndian.PutUint32(header[12:], id)
		copy(handler[8:], kind)
		return testMP4Box("trak", append(more, testMP4Box("tkhd", header), testMP4Box("mdia", testMP4Box("hdlr", handler)))...)
	}
	linked := testMP4Box("tref", testMP4Box("chap", binary.BigEndian.AppendUint32(nil, 3)))
	moov := testMP4Box("moov", handled(1, "vide", linked), handled(2, "soun", linked), handled(3, "text"))
	description, err := parseMP4Description(moov[8:])
	if err != nil || len(description.chapterText) != 1 {
		t.Errorf("a chapter track linked from two tracks is read %d times (%v); want once", len(description.chapterText), err)
	}
}
