package store_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"jellyscale/internal/store"
)

// Stat and List give the same version of a file, and a replaced file has a new
// one, on every backend.
func TestStatAndListGiveTheSameVersionOnEveryBackend(t *testing.T) {
	for name, backend := range backends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			putFile(t, backend, "films/a.mkv", "first version")
			objects, _, err := backend.List(ctx, "films")
			if err != nil || len(objects) != 1 {
				t.Fatalf("List: %+v, %v; want one object", objects, err)
			}
			stat, err := backend.Stat(ctx, "films/a.mkv")
			if err != nil {
				t.Fatal(err)
			}
			if stat.ETag == "" || stat.ETag != objects[0].ETag {
				t.Fatalf("Stat gave version %q, List gave %q; want the same, and not empty", stat.ETag, objects[0].ETag)
			}
			putFile(t, backend, "films/a.mkv", "second, longer version")
			replaced, err := backend.Stat(ctx, "films/a.mkv")
			if err != nil || replaced.ETag == stat.ETag {
				t.Fatalf("a replaced file has version %q (%v), the same as before; want a new one", replaced.ETag, err)
			}
		})
	}
}

// A read that asks for a version the file no longer has fails as changed, on
// every backend.
func TestAReadAskingForAStaleVersionFailsAsChanged(t *testing.T) {
	for name, backend := range backends(t) {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			putFile(t, backend, "a.mkv", "first version")
			first, err := backend.Stat(ctx, "a.mkv")
			if err != nil {
				t.Fatal(err)
			}
			putFile(t, backend, "a.mkv", "second, longer version")
			stream, _, err := backend.Open(ctx, "a.mkv", 0, first.ETag)
			if err == nil {
				stream.Close()
				t.Fatal("Open of the first version of a replaced file returned no error")
			}
			if !errors.Is(err, store.ErrChanged) {
				t.Fatalf("Open of a replaced version: %v; want ErrChanged", err)
			}
		})
	}
}

// A read cut short, and resumed after its file was replaced, fails as changed:
// the resume asks for the version the read started with, so one read never
// joins two versions of a file.
func TestAResumedReadAfterAReplaceFailsAsChanged(t *testing.T) {
	films := store.NewPosix(t.TempDir())
	first := strings.Repeat("1", 1000)
	second := strings.Repeat("2", 1200)
	putFile(t, films, "k", first)
	cut := &cutStore{Store: films, after: 300, onCut: func() { putFile(t, films, "k", second) }}
	reader := store.NewReader(context.Background(), cut, "k", int64(len(first)))
	defer reader.Close()
	got, err := io.ReadAll(reader)
	if !errors.Is(err, store.ErrChanged) {
		t.Fatalf("the resumed read: %v; want ErrChanged", err)
	}
	if strings.Contains(string(got), "2") {
		t.Fatalf("the read joined %d bytes of the replaced file", len(got))
	}
}

// cutStore is a store whose first read ends early, as a dropped connection
// does: after `after` bytes, the read runs onCut and reports the body cut short.
type cutStore struct {
	store.Store
	after int64
	onCut func()
	cut   bool
}

func (c *cutStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	stream, object, err := c.Store.Open(ctx, key, from, version)
	if err != nil || c.cut {
		return stream, object, err
	}
	c.cut = true
	return &cutBody{ReadCloser: stream, left: c.after, onCut: c.onCut}, object, nil
}

// cutBody delivers its first left bytes, then runs onCut and reports the body cut short.
type cutBody struct {
	io.ReadCloser
	left  int64
	onCut func()
}

func (b *cutBody) Read(p []byte) (int, error) {
	if b.left <= 0 {
		b.onCut()
		return 0, io.ErrUnexpectedEOF
	}
	if int64(len(p)) > b.left {
		p = p[:b.left]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	return n, err
}
