package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

func TestAssetKindClassifiesValidAndMalformedKeys(t *testing.T) {
	id := uuid.NewString()
	cases := []struct {
		key  string
		want string
	}{
		// Valid keys
		{key: "subtitles/" + id + "/hash/0.json", want: "subtitles"},
		{key: "subtitles/" + id + "/hash/0.vtt", want: "subtitles"},
		{key: "subtitles/" + id + "/hash/0.sup", want: "sup"},
		{key: "subtitles/" + id + "/hash/0.mkv", want: "tracks"},
		{key: "subtitles/" + id + "/hash/0.bitmap.json", want: "bitmap"},
		{key: "subtitles/" + id + "/hash/2-fp.bitmap.json", want: "bitmap"},
		{key: "subtitles/" + id + "/hash/0.win.0.pack", want: "bitmap"},
		{key: "subtitles/" + id + "/hash/0.win.12.pack", want: "bitmap"},
		{key: "subtitles/" + id + "/hash/2-fp.win.3.pack", want: "bitmap"},
		{key: "attachments/" + id + "/hash.fonts", want: "manifests"},
		{key: "fonts/deadbeef", want: "fonts"},
		{key: "chapters/" + id + "/hash/0.jpg", want: "chapters"},
		{key: "metadata/stills/" + id + "/still.png", want: "stills"},
		{key: "metadata/posters/" + id + "/poster.png", want: "pictures"},
		{key: "metadata/backdrops/" + id + "/backdrop.jpg", want: "pictures"},

		// Short, empty, and malformed keys must classify as "" without panicking.
		{key: "", want: ""},
		{key: "/", want: ""},
		{key: "metadata", want: ""},
		{key: "metadata/", want: ""},
		{key: "metadata/stills", want: ""},
		{key: "metadata/stills/", want: ""},
		{key: "metadata/stills/" + id, want: ""},
		{key: "metadata/stills/" + id + "/", want: ""},
		{key: "metadata/stills/not-a-uuid/still.png", want: ""},
		{key: "metadata/stills/" + id + "/nested/still.png", want: ""},
		{key: "metadata/posters", want: ""},
		{key: "metadata/posters/", want: ""},
		{key: "metadata/posters/" + id, want: ""},
		{key: "metadata/posters/" + id + "/", want: ""},
		{key: "metadata/posters/not-a-uuid/poster.png", want: ""},
		{key: "metadata/backdrops", want: ""},
		{key: "metadata/backdrops/", want: ""},
		{key: "metadata/backdrops/" + id + "/", want: ""},
		{key: "metadata/notes/keep.txt", want: ""},
		{key: "fonts", want: ""},
		{key: "fonts/", want: ""},
		{key: "fonts/deadbeef/extra", want: ""},
		{key: "subtitles", want: ""},
		{key: "subtitles/", want: ""},
		{key: "subtitles/" + id, want: ""},
		{key: "subtitles/" + id + "/hash", want: ""},
		{key: "subtitles/" + id + "/hash/", want: ""},
		{key: "subtitles//hash/0.json", want: ""},
		{key: "subtitles/" + id + "//0.json", want: ""},
		{key: "subtitles/" + id + "/hash/.json", want: ""},
		{key: "subtitles/" + id + "/hash/.bitmap.json", want: ""},
		{key: "subtitles/" + id + "/hash/.pack", want: ""},
		{key: "subtitles/" + id + "/hash/0.win..pack", want: ""},
		{key: "subtitles/" + id + "/hash/0.win.01.pack", want: ""},
		{key: "subtitles/" + id + "/hash/0.win.abc.pack", want: ""},
		{key: "subtitles/" + id + "/hash/.win.0.pack", want: ""},
		{key: "attachments", want: ""},
		{key: "attachments/", want: ""},
		{key: "attachments//hash.fonts", want: ""},
		{key: "attachments/" + id + "/.fonts", want: ""},
		{key: "chapters", want: ""},
		{key: "chapters/", want: ""},
		{key: "chapters//hash/0.jpg", want: ""},
		{key: "chapters/" + id + "//0.jpg", want: ""},
		{key: "chapters/" + id + "/hash/.jpg", want: ""},
		{key: "unknown/key", want: ""},
	}
	for _, tc := range cases {
		if got := assetKind(tc.key); got != tc.want {
			t.Errorf("assetKind(%q) = %q, want %q", tc.key, got, tc.want)
		}
	}
}

// The text read from a picture subtitle is a subtitle object to the sweep, so
// the one of an older reader is judged and removed, not left for good.
func TestAssetKindOfTheTextReadFromAPictureSubtitle(t *testing.T) {
	src := media.Source{ID: uuid.NewString(), ETag: "etag"}
	if got := assetKind(subtitles.DerivedKey(src, 3)); got != "subtitles" {
		t.Errorf("assetKind of a derived subtitle = %q, want subtitles", got)
	}
}

// uuid.Parse also reads an id written urn:uuid:<id>, in braces, in capitals, with
// no hyphens, and any 38 bytes whose middle 36 are an id. The server writes none
// of them: its folders are named by lower-case hyphenated ids, so a folder
// spelled any other way is not one the sweep may judge.
func TestAssetKindLeavesAnOwnerNotSpelledAsAnIDAlone(t *testing.T) {
	const id = "6f1c2b4e-8a3d-4c7e-9b0a-5d2e1f3a4b6c"
	shapes := []struct{ key, want string }{
		{"subtitles/%s/hash/0.json", "subtitles"},
		{"subtitles/%s/hash/0.vtt", "subtitles"},
		{"subtitles/%s/hash/0.sup", "sup"},
		{"subtitles/%s/hash/0.mkv", "tracks"},
		{"subtitles/%s/hash/0.bitmap.json", "bitmap"},
		{"subtitles/%s/hash/0.win.0.pack", "bitmap"},
		{"attachments/%s/hash.fonts", "manifests"},
		{"chapters/%s/hash/0.jpg", "chapters"},
		{"metadata/stills/%s/still.png", "stills"},
		{"metadata/posters/%s/poster.png", "pictures"},
		{"metadata/backdrops/%s/backdrop.jpg", "pictures"},
	}
	others := []string{"urn:uuid:" + id, "{" + id + "}", "[" + id + "]", strings.ToUpper(id), strings.ReplaceAll(id, "-", ""), "backup"}
	for _, shape := range shapes {
		if got := assetKind(fmt.Sprintf(shape.key, id)); got != shape.want {
			t.Errorf("assetKind(%q) = %q, want %q", fmt.Sprintf(shape.key, id), got, shape.want)
		}
		for _, owner := range others {
			if key := fmt.Sprintf(shape.key, owner); assetKind(key) != "" {
				t.Errorf("assetKind(%q) = %q, want \"\": an owner that is not an id as the server writes it", key, assetKind(key))
			}
		}
	}
}

func TestAssetOwnerAndLockNameHandleShortAndMalformedKeys(t *testing.T) {
	id := uuid.NewString()
	cases := []struct {
		key  string
		kind string
		want string
	}{
		{key: "subtitles/" + id + "/hash/0.json", kind: "subtitles", want: id},
		{key: "subtitles/" + id + "/hash/0.sup", kind: "sup", want: id},
		{key: "subtitles/" + id + "/hash/0.mkv", kind: "tracks", want: id},
		{key: "subtitles/" + id + "/hash/0.bitmap.json", kind: "bitmap", want: id},
		{key: "subtitles/" + id + "/hash/0.win.0.pack", kind: "bitmap", want: id},
		{key: "attachments/" + id + "/hash.fonts", kind: "manifests", want: id},
		{key: "fonts/deadbeef", kind: "fonts", want: "fonts"},
		{key: "chapters/" + id + "/hash/0.jpg", kind: "chapters", want: id},
		{key: "metadata/stills/" + id + "/still.png", kind: "stills", want: id},
		{key: "metadata/posters/" + id + "/poster.png", kind: "pictures", want: id},
		{key: "metadata/backdrops/" + id + "/backdrop.jpg", kind: "pictures", want: id},

		// Short, empty, or mismatched kind/key pairs must never panic.
		{key: "", kind: "", want: ""},
		{key: "metadata", kind: "", want: ""},
		{key: "metadata/", kind: "", want: ""},
		{key: "metadata/posters", kind: "", want: ""},
		{key: "metadata/posters/", kind: "", want: ""},
		{key: "metadata", kind: "stills", want: ""},
		{key: "metadata/", kind: "stills", want: ""},
		{key: "metadata/posters", kind: "pictures", want: ""},
		{key: "metadata/posters/", kind: "pictures", want: ""},
		{key: "subtitles", kind: "subtitles", want: ""},
		{key: "", kind: "chapters", want: ""},
		{key: "fonts", kind: "fonts", want: "fonts"},
	}
	for _, tc := range cases {
		if got := assetOwner(tc.key, tc.kind); got != tc.want {
			t.Errorf("assetOwner(%q, %q) = %q, want %q", tc.key, tc.kind, got, tc.want)
		}
	}

	for _, key := range []string{"", "metadata", "metadata/", "metadata/posters", "metadata/posters/"} {
		if got := assetLockName(key); got != "asset:" {
			t.Errorf("assetLockName(%q) = %q, want %q", key, got, "asset:")
		}
	}
	if got := assetLockName("metadata/posters/" + id + "/poster.png"); got != "asset:"+id {
		t.Errorf("assetLockName(valid picture) = %q, want %q", got, "asset:"+id)
	}
}

func TestSweepAssetStoreSkipsUnknownKeysLogsAndContinues(t *testing.T) {
	ctx := context.Background()
	st := store.NewPosix(t.TempDir())
	id := uuid.NewString()

	manifestKey := "attachments/" + id + "/hash.fonts"
	fontKey := "fonts/deadbeef"
	subKey := "subtitles/" + id + "/hash/0.json"
	stillKey := "metadata/stills/" + id + "/still.png"
	posterKey := "metadata/posters/" + id + "/poster.png"
	operatorKey := "metadata/notes/keep.txt"

	manifestBody, err := json.Marshal(map[int]string{0: "deadbeef"})
	if err != nil {
		t.Fatal(err)
	}
	for key, body := range map[string]string{
		manifestKey: string(manifestBody),
		fontKey:     "font",
		subKey:      "{}",
		stillKey:    "still",
		posterKey:   "poster",
		operatorKey: "keep",
	} {
		if err := st.Put(ctx, key, strings.NewReader(body)); err != nil {
			t.Fatalf("put %s: %v", key, err)
		}
	}

	objects := []store.Object{
		{Key: ""},
		{Key: "metadata"},
		{Key: "metadata/"},
		{Key: "metadata/posters"},
		{Key: "metadata/posters/"},
		{Key: "metadata/stills"},
		{Key: "fonts/"},
		{Key: operatorKey},
		{Key: manifestKey},
		{Key: fontKey},
		{Key: subKey},
		{Key: stillKey},
		{Key: posterKey},
	}
	state := assetState{
		keep: map[string]bool{
			manifestKey: true,
			subKey:      true,
			stillKey:    true,
			posterKey:   true,
		},
	}

	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	w := &Worker{Log: log}
	if err := w.sweepAssetStore(ctx, &assetLocks{}, "posix://test", st, listing{objects: objects}, state); err != nil {
		t.Fatalf("sweepAssetStore returned error: %v", err)
	}

	logged := buf.String()
	if !strings.Contains(logged, "swept an asset store") {
		t.Errorf("expected summary log after continuing past unknown keys, got:\n%s", logged)
	}
	for _, unknown := range []string{"metadata", "metadata/", "metadata/posters", "metadata/posters/", "fonts/", operatorKey} {
		if !strings.Contains(logged, unknown) {
			t.Errorf("expected log to record skipped unknown key %q, got:\n%s", unknown, logged)
		}
	}
	for _, kept := range []string{manifestKey, fontKey, subKey, stillKey, posterKey, operatorKey} {
		if _, err := st.Stat(ctx, kept); err != nil {
			t.Errorf("expected kept object %q to remain after sweep: %v", kept, err)
		}
	}

	// Nil logger must also not panic.
	if err := (&Worker{}).sweepAssetStore(ctx, &assetLocks{}, "posix://test", st, listing{objects: objects}, state); err != nil {
		t.Fatalf("sweepAssetStore with nil logger returned error: %v", err)
	}
}

// An object whose shape the sweep does not know stays where it is, and the
// summary of the sweep counts it, so that an operator can tell the sweep passed
// it by.
func TestSweepAssetStoreCountsTheObjectsItDoesNotKnow(t *testing.T) {
	id := uuid.NewString()
	current := "subtitles/" + id + "/hash/0.json"
	strays := []string{
		"metadata/posters/urn:uuid:" + id + "/poster.png",
		"metadata/stills/" + strings.ToUpper(id) + "/still.png",
		"subtitles/backup/old/0.json",
		"attachments/backup/old.fonts",
	}
	objects := []store.Object{{Key: current}}
	keep := map[string]bool{current: true}
	for _, key := range strays {
		objects = append(objects, store.Object{Key: key})
		// Current too, so that a sweep that took a stray for a known object would leave
		// it and fail on the count, instead of asking a Postgres this test has not got.
		keep[key] = true
	}

	var buf bytes.Buffer
	w := &Worker{Log: slog.New(slog.NewTextHandler(&buf, nil))}
	err := w.sweepAssetStore(context.Background(), &assetLocks{}, "posix://test", store.NewPosix(t.TempDir()), listing{objects: objects}, assetState{keep: keep})
	if err != nil {
		t.Fatalf("sweepAssetStore returned error: %v", err)
	}
	if want := fmt.Sprintf("unknown=%d", len(strays)); !strings.Contains(buf.String(), want) {
		t.Errorf("the summary of the sweep does not say %q:\n%s", want, buf.String())
	}
}

// An owner that is no id names no source, and the sweep keeps what it cannot
// place: it once took such an object for an orphan.
func TestAssetWantedKeepsAnObjectWhoseOwnerIsNoID(t *testing.T) {
	wanted, err := (&Worker{}).assetWanted(context.Background(), "subtitles", "backup", "subtitles/backup/old/0.json", time.Time{})
	if err != nil || !wanted {
		t.Errorf("assetWanted of an owner that is no id = %v, %v, want true, nil", wanted, err)
	}
}
