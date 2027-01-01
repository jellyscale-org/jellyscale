// Package store is the one way to the locations films and made things are kept
// in: a folder on disk, or a bucket of S3-compatible object storage.
package store

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"strings"
)

// Object describes one stored file.
type Object struct {
	Key  string
	Size int64
	ETag string // The version: equal while a file is unchanged, changed once its content is replaced.
}

// Skipped is an entry a listing could not give as a file.
type Skipped struct {
	Key  string
	Kind string // link, bad-key, folder-marker or unreadable
}

// Store is what both kinds of location do alike.
type Store interface {
	// List returns the files under folder ("" for all), sorted by key, and what
	// it skipped. A caller never takes a file under a skipped key for gone.
	List(ctx context.Context, folder string) ([]Object, []Skipped, error)
	// Stat returns a file's size and version without reading it. An empty file has size 0.
	Stat(ctx context.Context, key string) (Object, error)
	// Holds says whether the location lists anything. One that holds nothing may
	// only be away: a mount point whose disk is not mounted is there and empty.
	Holds(ctx context.Context) (bool, error)
	// Open reads a file from an offset to its end. An empty version means any.
	Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, Object, error)
	// ReadRange returns exactly length bytes from from, with Open's version rule
	// and faults. An answer with fewer bytes is ErrInterrupted.
	ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error)
	// Put writes a file, replacing any existing one.
	Put(ctx context.Context, key string, body io.Reader) error
	// Delete removes a file. A missing one is not an error, so a repeat or a
	// race between two sweepers is harmless.
	Delete(ctx context.Context, key string) error
}

// Each fault is a sentinel: the store's error wraps it with the location's name, and callers match it with errors.Is.
var (
	ErrNotFound    = errors.New("object not found")
	ErrBadKey      = errors.New("bad key")
	ErrUnreachable = errors.New("location unreachable")
	ErrTimeout     = errors.New("store timed out")
	ErrRefused     = errors.New("store refused access")
	ErrInterrupted = errors.New("read interrupted")
	ErrChanged     = errors.New("file changed")
	ErrFailed      = errors.New("store failed")
)

// validKey says whether key can name a file: it can't leave its location.
func validKey(key string) bool {
	return key != "." && fs.ValidPath(key) && !strings.ContainsRune(key, 0)
}
