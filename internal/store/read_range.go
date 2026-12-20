package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
)

// ByteRange is one closed slice of a stored object, Length bytes starting at From.
type ByteRange struct {
	From, Length int64
}

// RangeBatchReader is implemented by stores that can serve multiple closed ranges
// of one file without reopening it for each range.
type RangeBatchReader interface {
	ReadRanges(ctx context.Context, key string, ranges []ByteRange, version string) ([][]byte, error)
}

const maxPosixRangeConcurrency = 8

// ReadRange reads the range from a file opened as Open does.
func (location *Posix) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	body, _, err := location.Open(ctx, key, from, version)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return readExactly(body, length, location.Name)
}

// ReadRanges opens key once, reads every requested range with pread (bounded to
// 8 concurrent reads), and rechecks the file's identity and version before
// returning, so reading hundreds or thousands of sparse ranges avoids repeated
// open/close cycles while still catching concurrent modification or replacement.
func (location *Posix) ReadRanges(ctx context.Context, key string, ranges []ByteRange, version string) ([][]byte, error) {
	return location.readRanges(ctx, key, ranges, version, (*os.File).Stat)
}

func (location *Posix) readRanges(ctx context.Context, key string, ranges []ByteRange, version string, stat func(*os.File) (os.FileInfo, error)) (results [][]byte, err error) {
	defer func() { countRequest(location.Name, "get", err) }()
	if !validKey(key) {
		return nil, location.fail(location.badKey())
	}
	if len(ranges) == 0 {
		return nil, nil
	}
	opened, err := readRoot(ctx, location, func(root *os.Root) (openFile, error) {
		return location.openAt(root, key, 0, version)
	}, func(late openFile) { late.file.Close() })
	if err != nil {
		return nil, err
	}
	defer opened.file.Close()

	for _, r := range ranges {
		if r.From < 0 || r.Length < 0 || r.From > opened.object.Size || r.Length > opened.object.Size-r.From {
			return nil, report(cut(location.Name, io.ErrUnexpectedEOF))
		}
	}

	working, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	results = make([][]byte, len(ranges))
	var next atomic.Int64
	var workers sync.WaitGroup
	for range min(len(ranges), maxPosixRangeConcurrency) {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for working.Err() == nil {
				index := int(next.Add(1)) - 1
				if index >= len(ranges) {
					return
				}
				r := ranges[index]
				if r.Length == 0 {
					results[index] = []byte{}
					continue
				}
				buf := make([]byte, r.Length)
				n, readErr := onDisk(working, location, func() (int, error) {
					return opened.file.ReadAt(buf, r.From)
				}, nil)
				countBytes(location.Name, "get", int64(n))
				if readErr != nil {
					if errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF) {
						cancel(report(cut(location.Name, io.ErrUnexpectedEOF)))
					} else {
						cancel(location.fail(readErr))
					}
					return
				}
				results[index] = buf
			}
		}()
	}
	workers.Wait()
	if err := context.Cause(working); err != nil {
		return nil, err
	}

	// Recheck both the open descriptor (in-place overwrite) and the path
	// (atomic replacement or removal) against the version observed at open.
	wantETag := opened.object.ETag
	_, err = readRoot(ctx, location, func(root *os.Root) (struct{}, error) {
		currentFD, statErr := stat(opened.file)
		if statErr != nil {
			return struct{}{}, statErr
		}
		if diskObject(key, currentFD).ETag != wantETag {
			return struct{}{}, &fault{kind: ErrChanged, location: location.Name, cause: "the file changed while reading ranges"}
		}
		_, currentPath, lookupErr := lookup(root, key)
		if absent(lookupErr) {
			return struct{}{}, location.notFound()
		}
		if lookupErr != nil {
			return struct{}{}, lookupErr
		}
		if !currentPath.Mode().IsRegular() || !os.SameFile(opened.info, currentPath) || diskObject(key, currentPath).ETag != wantETag {
			return struct{}{}, &fault{kind: ErrChanged, location: location.Name, cause: "the file was replaced while reading ranges"}
		}
		return struct{}{}, nil
	}, nil)
	if err != nil {
		return nil, err
	}
	return results, nil
}

// ReadRange asks for a closed range, so that no read is dropped half way.
func (remote *S3) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	body, _, err := remote.get(ctx, key, from, fmt.Sprintf("bytes=%d-%d", from, from+length-1), version)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	return readExactly(body, length, remote.name)
}

func readExactly(body io.Reader, length int64, location string) ([]byte, error) {
	data := make([]byte, length)
	_, err := io.ReadFull(body, data)
	switch {
	case err == nil:
		return data, nil
	case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET):
		return nil, report(cut(location, io.ErrUnexpectedEOF))
	}
	return nil, err
}
