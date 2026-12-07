package transcode

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	playback "jellyscale/internal/spec"

	"jellyscale/internal/store"
)

func TestCheckLast(t *testing.T) {
	const ticks = 100 * 10_000_000 // 25 segments of 4 s
	write := func(extinf string) string {
		dir := t.TempDir()
		text := "#EXTM3U\n#EXTINF:4.000000,\n23.m4s\n#EXTINF:" + extinf + ",\n24.m4s\n#EXT-X-ENDLIST\n"
		if err := os.WriteFile(filepath.Join(dir, "index.m3u8"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	for _, c := range []struct {
		name      string
		n         int
		extinf    string
		estimated bool
		expected  bool
		failure   string
	}{
		{"the real last segment", 24, "4.000000", false, false, ""},
		{"a last segment a frame short", 24, "3.958333", false, false, ""},
		{"cut short by a failed read", 24, "0.750000", false, false, "the last segment is 0.75s"},
		{"stopped before the end", 3, "4.000000", false, false, "stopped after segment 3 of 25"},
		{"an estimated length ending 4 s early", 24, "0.000000", true, true, ""},
		{"an estimated length ending 16 s early", 20, "4.000000", true, false, "stopped after segment 20 of 25"},
	} {
		estimatedEnd, err := checkLast(write(c.extinf), c.n, playback.EncodedLayout(ticks), c.estimated)
		if c.failure == "" && err != nil || c.failure != "" && (err == nil || !strings.Contains(err.Error(), c.failure)) {
			t.Errorf("%s: got %v, want %q", c.name, err, c.failure)
		}
		if estimatedEnd != c.expected {
			t.Errorf("%s: estimated end %t, want %t", c.name, estimatedEnd, c.expected)
		}
	}
}

// bytesOf is what a viewer is sent of a segment found: its bytes, whole.
func bytesOf(seg *StoredSegment, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	defer seg.Close()
	rec := httptest.NewRecorder()
	if err := seg.Send(rec, false); err != nil {
		return nil, err
	}
	return rec.Body.Bytes(), nil
}

// readSegment is a stored segment's bytes, or an error if it is not there yet.
func readSegment(ctx context.Context, s store.Store, key string) ([]byte, error) {
	return bytesOf(openSegment(ctx, s, key))
}

// cutStore's objects end early however often they are reopened.
type cutStore struct{ store.Store }

func (cutStore) Stat(context.Context, string) (store.Object, error) {
	return store.Object{Size: 1000}, nil
}

func (cutStore) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)), store.Object{}, nil
}

// A segment still cut once the Reader gives up counts as not there yet, so the
// caller's wait reads it again rather than fail the request.
func TestCutSegmentIsNotThereYet(t *testing.T) {
	if _, err := readSegment(context.Background(), cutStore{}, "cut"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

// A segment is never empty, so an empty one is still being written, or was cut.
func TestEmptySegmentIsNotThereYet(t *testing.T) {
	ctx := context.Background()
	segments := store.NewPosix(t.TempDir())
	if err := segments.Put(ctx, "empty", strings.NewReader("")); err != nil {
		t.Fatal(err)
	}
	if _, err := readSegment(ctx, segments, "empty"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("got %v, want ErrNotFound", err)
	}
}

// eofStore's reader hands back an object's last bytes with io.EOF in the same
// call, as io.Reader allows and as a small object (an init segment) is read.
type eofStore struct {
	store.Store
	data []byte
}

func (s eofStore) Stat(context.Context, string) (store.Object, error) {
	return store.Object{Size: int64(len(s.data))}, nil
}

func (s eofStore) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return io.NopCloser(iotest.DataErrReader(bytes.NewReader(s.data))), store.Object{}, nil
}

// A segment whose bytes come with io.EOF in one read is whole, not missing:
// every init segment is smaller than a read, and a merge queue run once refused
// every transcode because the build took the init segment for one not stored yet.
func TestASegmentReadWithItsEndInOneCallIsWhole(t *testing.T) {
	for _, size := range []int{1, 900, chunk - 1, chunk, chunk + 1, 3*chunk + 7} {
		data := bytes.Repeat([]byte{'x'}, size)
		got, err := readSegment(context.Background(), eofStore{data: data}, "init")
		if err != nil || !bytes.Equal(got, data) {
			t.Errorf("%d bytes: got %d bytes, %v; want the %d bytes", size, len(got), err, size)
		}
	}
}
