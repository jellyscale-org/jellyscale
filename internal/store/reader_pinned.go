package store

import "context"

// NewPinnedReader is NewReader for one version of the object: a read that finds
// the file at another version fails with ErrChanged instead of joining the two.
func NewPinnedReader(ctx context.Context, s Store, key string, size int64, version string) *Reader {
	reader := NewReader(ctx, s, key, size)
	reader.version = version
	return reader
}
