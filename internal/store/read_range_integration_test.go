//go:build integration

package store

import (
	"bytes"
	"context"
	"errors"
	"testing"
)

// rangeReader is the closed range read a store gives: exactly length bytes from
// from, or a fault. The method is asserted at run time so that the package's
// other tests still compile while it is missing.
type rangeReader interface {
	ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error)
}

// Every backend returns exactly the bytes asked for, a range past the end as an
// interruption (a read is never cut short unnoticed), and applies the version
// rule and the not-found fault of Open.
func TestReadRangeReturnsExactlyTheClosedRangeOnEveryBackend(t *testing.T) {
	for name, backend := range backends(t) {
		t.Run(name, func(t *testing.T) {
			ranged, ok := backend.(rangeReader)
			if !ok {
				t.Fatalf("%s has no ReadRange: a closed range read is not given yet", name)
			}
			ctx := context.Background()
			body := make([]byte, 200<<10)
			for index := range body {
				body[index] = byte(index*7 + index/251)
			}
			const key = "range/one.bin"
			if err := backend.Put(ctx, key, bytes.NewReader(body)); err != nil {
				t.Fatal(err)
			}
			object, err := backend.Stat(ctx, key)
			if err != nil {
				t.Fatal(err)
			}

			middle, err := ranged.ReadRange(ctx, key, 1000, 4096, "")
			if err != nil || !bytes.Equal(middle, body[1000:5096]) {
				t.Errorf("a range from 1000 of 4096 bytes: got %d bytes, err %v; want the bytes at 1000 to 5096", len(middle), err)
			}
			tail, err := ranged.ReadRange(ctx, key, int64(len(body))-100, 100, object.ETag)
			if err != nil || !bytes.Equal(tail, body[len(body)-100:]) {
				t.Errorf("the last 100 bytes with the file's own version: got %d bytes, err %v", len(tail), err)
			}
			_, err = ranged.ReadRange(ctx, key, int64(len(body))-10, 100, "")
			if !errors.Is(err, ErrInterrupted) {
				t.Errorf("a range that runs past the end: err %v, want ErrInterrupted", err)
			}
			_, err = ranged.ReadRange(ctx, key, 0, 10, "not-the-file's-version")
			if !errors.Is(err, ErrChanged) {
				t.Errorf("a range with another version: err %v, want ErrChanged", err)
			}
			_, err = ranged.ReadRange(ctx, "range/missing.bin", 0, 10, "")
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("a range of a missing key: err %v, want ErrNotFound", err)
			}

			if batch, ok := backend.(RangeBatchReader); ok {
				ranges := []ByteRange{{From: 0, Length: 64}, {From: 1000, Length: 4096}, {From: int64(len(body)) - 100, Length: 100}}
				chunks, err := batch.ReadRanges(ctx, key, ranges, object.ETag)
				if err != nil || len(chunks) != len(ranges) {
					t.Fatalf("ReadRanges: chunks=%d err=%v", len(chunks), err)
				}
				for i, r := range ranges {
					if !bytes.Equal(chunks[i], body[r.From:r.From+r.Length]) {
						t.Errorf("ReadRanges[%d] mismatch", i)
					}
				}
				if _, err := batch.ReadRanges(ctx, key, []ByteRange{{From: 0, Length: 10}}, "not-the-file's-version"); !errors.Is(err, ErrChanged) {
					t.Errorf("ReadRanges wrong version err = %v, want ErrChanged", err)
				}
			}
		})
	}
}
