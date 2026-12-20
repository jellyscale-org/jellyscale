package store

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestPosixReadRangesReadsManySparseRangesPinnedToVersion(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := NewPosix(dir)

	data := make([]byte, 256<<10)
	for i := range data {
		data[i] = byte((i*31 + i/197) & 0xFF)
	}
	const key = "films/sample.mkv"
	if err := st.Put(ctx, key, bytes.NewReader(data)); err != nil {
		t.Fatal(err)
	}
	obj, err := st.Stat(ctx, key)
	if err != nil {
		t.Fatal(err)
	}

	// Verify Posix implements RangeBatchReader and serves 1,200 sparse ranges accurately.
	var batch RangeBatchReader = st
	ranges := make([]ByteRange, 1200)
	for i := range ranges {
		from := int64((i * 211) % (len(data) - 64))
		length := int64(16 + (i % 48))
		ranges[i] = ByteRange{From: from, Length: length}
	}
	got, err := batch.ReadRanges(ctx, key, ranges, obj.ETag)
	if err != nil {
		t.Fatalf("ReadRanges: %v", err)
	}
	if len(got) != len(ranges) {
		t.Fatalf("got %d ranges, want %d", len(got), len(ranges))
	}
	for i, r := range ranges {
		want := data[r.From : r.From+r.Length]
		if !bytes.Equal(got[i], want) {
			t.Fatalf("range %d [%d+%d]: mismatch", i, r.From, r.Length)
		}
	}

	// Empty slice succeeds with no reads.
	empty, err := st.ReadRanges(ctx, key, nil, obj.ETag)
	if err != nil || len(empty) != 0 {
		t.Errorf("empty ReadRanges = (%v, %v), want (nil, nil)", empty, err)
	}

	// Zero-length range inside file returns empty slice.
	zero, err := st.ReadRanges(ctx, key, []ByteRange{{From: 10, Length: 0}}, obj.ETag)
	if err != nil || len(zero) != 1 || len(zero[0]) != 0 {
		t.Errorf("zero-length range = (%v, %v), want one empty slice", zero, err)
	}
}

func TestPosixReadRangesErrorsAndVersionPinning(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st := NewPosix(dir)

	const key = "films/sample.mkv"
	if err := st.Put(ctx, key, bytes.NewReader(bytes.Repeat([]byte("A"), 4096))); err != nil {
		t.Fatal(err)
	}
	obj, err := st.Stat(ctx, key)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := st.ReadRanges(ctx, "../escape", []ByteRange{{0, 4}}, ""); !errors.Is(err, ErrBadKey) {
		t.Errorf("bad key err = %v, want ErrBadKey", err)
	}
	if _, err := st.ReadRanges(ctx, "films/missing.mkv", []ByteRange{{0, 4}}, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing key err = %v, want ErrNotFound", err)
	}
	if _, err := st.ReadRanges(ctx, key, []ByteRange{{0, 4}}, "wrong-etag"); !errors.Is(err, ErrChanged) {
		t.Errorf("wrong etag err = %v, want ErrChanged", err)
	}
	if _, err := st.ReadRanges(ctx, key, []ByteRange{{4090, 16}}, obj.ETag); !errors.Is(err, ErrInterrupted) {
		t.Errorf("past-EOF range err = %v, want ErrInterrupted", err)
	}
	if _, err := st.ReadRanges(ctx, key, []ByteRange{{-1, 4}}, obj.ETag); !errors.Is(err, ErrInterrupted) {
		t.Errorf("negative offset err = %v, want ErrInterrupted", err)
	}

	// Replacing the file changes its ETag, so subsequent ReadRanges pinned to the old ETag fails.
	if err := os.WriteFile(filepath.Join(dir, key), bytes.Repeat([]byte("B"), 5000), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ReadRanges(ctx, key, []ByteRange{{0, 4}}, obj.ETag); !errors.Is(err, ErrChanged) {
		t.Errorf("replaced file err = %v, want ErrChanged", err)
	}
}

// A file replaced atomically or overwritten in-place after ReadRanges finishes
// its preads must still be caught by the post-read identity and ETag recheck.
func TestPosixReadRangesRecheckDetectsConcurrentReplacementAndOverwrite(t *testing.T) {
	ctx := context.Background()

	t.Run("atomic replacement between preads and recheck", func(t *testing.T) {
		dir := t.TempDir()
		st := NewPosix(dir)
		const key = "films/sample.mkv"
		if err := st.Put(ctx, key, bytes.NewReader(bytes.Repeat([]byte("A"), 4096))); err != nil {
			t.Fatal(err)
		}
		obj, err := st.Stat(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		st.beforeRangeRecheck = func() {
			// Replace via atomic Put (new inode + new content).
			if err := st.Put(ctx, key, bytes.NewReader(bytes.Repeat([]byte("B"), 4096))); err != nil {
				t.Errorf("concurrent Put: %v", err)
			}
		}
		if _, err := st.ReadRanges(ctx, key, []ByteRange{{0, 16}, {1024, 16}}, obj.ETag); !errors.Is(err, ErrChanged) {
			t.Fatalf("atomic replacement after preads err = %v, want ErrChanged", err)
		}
	})

	t.Run("in-place overwrite between preads and recheck", func(t *testing.T) {
		dir := t.TempDir()
		st := NewPosix(dir)
		const key = "films/sample.mkv"
		if err := st.Put(ctx, key, bytes.NewReader(bytes.Repeat([]byte("A"), 4096))); err != nil {
			t.Fatal(err)
		}
		obj, err := st.Stat(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		fullPath := filepath.Join(dir, key)
		st.beforeRangeRecheck = func() {
			// Overwrite the same inode in place and advance mtime so ETag changes deterministically.
			f, err := os.OpenFile(fullPath, os.O_WRONLY, 0)
			if err != nil {
				t.Errorf("open for in-place overwrite: %v", err)
				return
			}
			_, werr := f.WriteAt([]byte("ZZZZ"), 0)
			cerr := f.Close()
			if werr != nil || cerr != nil {
				t.Errorf("in-place overwrite: %v / %v", werr, cerr)
				return
			}
			later := time.Now().Add(2 * time.Second)
			if err := os.Chtimes(fullPath, later, later); err != nil {
				t.Errorf("chtimes: %v", err)
			}
		}
		if _, err := st.ReadRanges(ctx, key, []ByteRange{{0, 16}, {1024, 16}}, obj.ETag); !errors.Is(err, ErrChanged) {
			t.Fatalf("in-place overwrite after preads err = %v, want ErrChanged", err)
		}
	})
}
