package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"sync"
	"syscall"
	"time"
)

// Reader adapts a Store object to io.ReadSeeker. Seeking only records a
// position; the request happens on the next Read. So a HEAD or a client that
// seeks before reading never touches the store, provided the caller sets
// Content-Type, because http.ServeContent otherwise reads to sniff one.
type Reader struct {
	ctx   context.Context
	store Store
	key   string
	size  int64
	// version is the one asked for, or the one of the first answer: every resume
	// asks for it, so one read never joins two versions of a file.
	version string
	pos     int64
	stream  io.ReadCloser
	// resumes counts bodies that ended early since one last delivered bytes.
	resumes int
}

// maxResumes bounds how often a read reopens after a body ended early without
// progress, so a truncated object fails instead of looping.
const maxResumes = 3

// NewReader returns a Reader for an object of known size. math.MaxInt64 reads
// to the end of an object whose size isn't known, such as a segment.
func NewReader(ctx context.Context, s Store, key string, size int64) *Reader {
	return &Reader{ctx: ctx, store: s, key: key, size: size}
}

func (r *Reader) Read(p []byte) (int, error) {
	for {
		if r.pos >= r.size {
			return 0, io.EOF
		}
		if r.stream == nil {
			stream, object, err := r.store.Open(r.ctx, r.key, r.pos, r.version)
			if err != nil {
				return 0, err
			}
			r.stream = stream
			if r.version == "" {
				r.version = object.ETag
			}
		}
		n, err := r.stream.Read(p)
		r.pos += int64(n)
		if n > 0 {
			r.resumes = 0
		}
		// An empty 200 to a resumed GET ends cleanly, short of the size.
		if err == io.EOF && r.pos < r.size && r.size != math.MaxInt64 {
			err = io.ErrUnexpectedEOF
		}
		cut := errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
		if !cut || r.pos >= r.size {
			return n, err
		}
		// SeaweedFS cuts a GET when another GET of the object is dropped, and
		// S3.Open reports that as ErrUnexpectedEOF. A proxy resets one that
		// nobody reads for a while, as when ffmpeg is paused. Carry on from here.
		r.closeStream()
		if r.resumes++; r.resumes > maxResumes {
			return n, interrupted(err)
		}
		if n > 0 {
			return n, nil
		}
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}
	}
}

// interrupted is the end of a read that was cut and is not resumed.
func interrupted(err error) error {
	var cutShort *fault
	if errors.As(err, &cutShort) {
		return report(cutShort)
	}
	return fmt.Errorf("%w: %w", ErrInterrupted, err)
}

// Seek moves the position, dropping any open stream that no longer lines up.
func (r *Reader) Seek(offset int64, whence int) (int64, error) {
	var target int64
	switch whence {
	case io.SeekStart:
		target = offset
	case io.SeekCurrent:
		target = r.pos + offset
	case io.SeekEnd:
		target = r.size + offset
	default:
		return 0, errors.New("invalid whence")
	}
	if target < 0 {
		return 0, errors.New("negative position")
	}
	if target != r.pos {
		r.closeStream()
	}
	r.pos = target
	return target, nil
}

func (r *Reader) closeStream() {
	if r.stream != nil {
		r.stream.Close()
		r.stream = nil
	}
}

// Close releases any open stream.
func (r *Reader) Close() error {
	r.closeStream()
	return nil
}

// ReadWatcher is told when a read of the input starts and ends, so a caller can
// tell a tool that waits on a slow read from one that makes no progress of its
// own. It reports times as the caller's clock reads them.
type ReadWatcher interface {
	ReadStarted(time.Time)
	ReadFinished(time.Time, time.Duration)
}

type failureReader struct {
	io.ReadSeeker
	ctx       context.Context // The tool's request, which ends when it hangs up.
	onFailure func(error)
	watcher   ReadWatcher
}

func (r failureReader) Read(p []byte) (int, error) {
	var began time.Time
	if r.watcher != nil {
		began = time.Now()
		r.watcher.ReadStarted(began)
	}
	n, err := r.ReadSeeker.Read(p)
	if r.watcher != nil {
		r.watcher.ReadFinished(time.Now(), time.Since(began))
	}
	if err != nil && !errors.Is(err, io.EOF) && r.ctx.Err() == nil {
		r.onFailure(err)
	}
	return n, err
}

// Input gives ffmpeg and ffprobe one version of a file to open. It is served on
// a loopback port, which keeps credentials and paths out of argv and survives a
// long read, where a presigned URL would expire. The random path keeps other
// local processes out. An empty version means the one the first read finds.
func Input(ctx context.Context, files Store, key string, size int64, version string) (string, func(), error) {
	return InputWithFailure(ctx, files, key, size, version, nil)
}

// InputWithFailure is Input, and reports an error the Reader returns to the
// media tool. A body cut that Reader resumes is not reported: only a read it
// gives up on can be the cause of the tool's failure.
func InputWithFailure(ctx context.Context, files Store, key string, size int64, version string, onFailure func(error)) (string, func(), error) {
	return InputAdmitting(ctx, files, key, size, version, onFailure, nil)
}

// InputWatched is InputWithFailure with a watcher told about each read of the
// input: a job whose ffmpeg stands still can then say whether its input was
// waiting on a read when it stopped.
func InputWatched(ctx context.Context, files Store, key string, size int64, version string, onFailure func(error), watcher ReadWatcher) (string, func(), error) {
	return inputAdmitting(ctx, files, key, size, version, onFailure, nil, watcher)
}

// InputAdmitting is InputWithFailure for a tool whose requests are bounded:
// admit, unless nil, is asked about each, and one it refuses reads nothing.
func InputAdmitting(ctx context.Context, files Store, key string, size int64, version string, onFailure func(error), admit func() bool) (string, func(), error) {
	return inputAdmitting(ctx, files, key, size, version, onFailure, admit, nil)
}

// inputAdmitting is InputAdmitting with the read watcher a job may give.
func inputAdmitting(ctx context.Context, files Store, key string, size int64, version string, onFailure func(error), admit func() bool, watcher ReadWatcher) (string, func(), error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		listener.Close()
		return "", nil, err
	}
	path := "/" + hex.EncodeToString(token)
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != path {
				http.NotFound(w, r)
				return
			}
			if admit != nil && !admit() {
				http.Error(w, "too many requests", http.StatusServiceUnavailable)
				return
			}
			reader := NewReader(r.Context(), files, key, size)
			reader.version = version
			defer reader.Close()
			var content io.ReadSeeker = reader
			if onFailure != nil || watcher != nil {
				content = failureReader{ReadSeeker: reader, ctx: r.Context(), onFailure: onFailure, watcher: watcher}
			}
			// Set, or ServeContent reads the object to sniff a type.
			w.Header().Set("Content-Type", "application/octet-stream")
			http.ServeContent(w, r, "", time.Time{}, content)
		}),
	}
	var once sync.Once
	done := make(chan struct{})
	go server.Serve(listener) //nolint:errcheck
	closeInput := func() {
		once.Do(func() {
			close(done)
			server.Close()
		})
	}
	// ctx can outlive the input by far, so this must end when the input does.
	go func() {
		select {
		case <-ctx.Done():
			closeInput()
		case <-done:
		}
	}()
	return "http://" + listener.Addr().String() + path, closeInput, nil
}
