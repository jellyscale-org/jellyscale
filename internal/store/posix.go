package store

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	diskBound = 10 * time.Second
	// diskSlots bounds the calls in flight on one location, and so the threads a
	// folder that stops answering can strand.
	diskSlots = 512
	// tempPrefix names the file a Put writes before it renames it over its key.
	tempPrefix = ".put-"
	tempAge    = time.Hour
)

// Posix is a location that is a folder on disk. It reaches nothing outside the
// folder, and follows no link below it.
type Posix struct {
	Name string // The location's name, which the store's errors carry.
	// Made marks the location for what the server makes, the only one a listing
	// removes abandoned temporary files from.
	Made bool

	path     string
	resolved atomic.Pointer[string] // The folder, once a use of it has succeeded.
	slots    chan struct{}
	// pause waits out the time before a read is made again; a timer when nil.
	pause func(ctx context.Context, wait time.Duration)
}

// NewPosix returns a Store of the folder at root.
func NewPosix(root string) *Posix {
	if absolute, err := filepath.Abs(root); err == nil {
		root = absolute
	}
	return &Posix{path: root, slots: make(chan struct{}, diskSlots)}
}

// Check says in plain words why the location does not answer, or "" when it does.
func (location *Posix) Check(ctx context.Context) string {
	info, err := onDisk(ctx, location, func() (fs.FileInfo, error) { return readFolder(location.path) }, nil)
	var errno syscall.Errno
	switch {
	case errors.Is(err, ErrTimeout):
		return "it did not answer within 10 seconds"
	case errors.Is(err, fs.ErrNotExist):
		return "it does not exist"
	case errors.Is(err, fs.ErrPermission):
		return "permission is denied"
	case errors.As(err, &errno):
		return unix.ErrnoName(errno)
	case err != nil:
		return err.Error() // The caller gave up.
	case !info.IsDir():
		return "it is not a folder"
	}
	return ""
}

// readFolder describes what is at path and, if it is a folder, opens it as the
// store's calls do and reads from it, so that one they can't use is found.
func readFolder(path string) (fs.FileInfo, error) {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return info, err
	}
	root, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	folder, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	defer folder.Close()
	if _, err := folder.Readdirnames(1); err != nil && err != io.EOF {
		return nil, err
	}
	return info, nil
}

// onDisk makes one disk call in one of the location's slots. A call that is
// given up on keeps its slot until it returns; discard then closes what it made.
func onDisk[Result any](ctx context.Context, location *Posix, call func() (Result, error), discard func(Result)) (Result, error) {
	var none Result
	if err := ctx.Err(); err != nil {
		return none, err
	}
	select {
	case location.slots <- struct{}{}:
	default:
		return none, &fault{kind: ErrTimeout, location: location.Name, cause: "all slots in use"}
	}
	type result struct {
		value Result
		err   error
	}
	returned, abandoned := make(chan result), make(chan struct{})
	go func() {
		defer func() { <-location.slots }()
		value, err := call()
		select {
		case returned <- result{value, err}:
		case <-abandoned:
			if discard != nil && err == nil {
				discard(value)
			}
		}
	}()
	bound := time.NewTimer(diskBound)
	defer bound.Stop()
	select {
	case done := <-returned:
		return done.value, done.err
	case <-ctx.Done():
		close(abandoned)
		return none, ctx.Err()
	case <-bound.C:
		close(abandoned)
		return none, location.timedOut()
	}
}

// classify turns an error of a disk call into the location's fault without logging it.
func (location *Posix) classify(err error) error {
	var known *fault
	var errno syscall.Errno
	switch {
	case err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.As(err, &known):
		return known
	}
	cause := "an error with no errno"
	if errors.As(err, &errno) {
		cause = unix.ErrnoName(errno)
	}
	kind := ErrFailed
	switch {
	case errors.Is(err, fs.ErrPermission):
		kind = ErrRefused
	case errors.Is(err, syscall.EISDIR) || errors.Is(err, syscall.ENOTEMPTY):
		kind = ErrBadKey // A folder's key was written.
	}
	return &fault{kind: kind, location: location.Name, cause: cause}
}

// fail turns an error of a disk call into the location's fault, and logs it.
func (location *Posix) fail(err error) error {
	return reportErr(location.classify(err))
}

func reportErr(err error) error {
	var known *fault
	if errors.As(err, &known) {
		return report(known)
	}
	return err
}

func (location *Posix) notFound() error { return &fault{kind: ErrNotFound, location: location.Name} }

func (location *Posix) badKey() error {
	return &fault{kind: ErrBadKey, location: location.Name, cause: "a key that breaks the key rules, or a folder's or a link's"}
}

// open opens the location's folder. One that is gone or can't be opened is
// unreachable, never empty.
func (location *Posix) open() (*os.Root, error) {
	resolved := location.resolved.Load()
	if resolved == nil {
		target, err := filepath.EvalSymlinks(location.path)
		if err != nil {
			return nil, location.unreachable(err)
		}
		resolved = &target
	}
	root, err := os.OpenRoot(*resolved)
	if err != nil {
		return nil, location.unreachable(err)
	}
	location.resolved.CompareAndSwap(nil, resolved)
	return root, nil
}

func (location *Posix) unreachable(err error) error {
	var errno syscall.Errno
	cause := "an error with no errno"
	if errors.As(err, &errno) {
		cause = unix.ErrnoName(errno)
	}
	return &fault{kind: ErrUnreachable, location: location.Name, cause: cause}
}

// readRoot is onRoot for a read of a file, made again after the pauses of an
// object store when the disk fails it as a mount that blinks does, failed or
// unreachable. A timeout is not made again: the call that timed out may still
// hold its slot and its thread. All the attempts are within one diskBound, and
// what comes back is the caller's own cancellation or the location's fault.
func readRoot[Result any](ctx context.Context, location *Posix, call func(*os.Root) (Result, error), discard func(Result)) (Result, error) {
	var none Result
	bounded, cancel := context.WithTimeout(ctx, diskBound)
	defer cancel()
	for attempt := 0; ; attempt++ {
		value, err := onRootAttempt(bounded, location, call, discard)
		switch {
		case err == nil:
			return value, nil
		case errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
			if ctx.Err() == nil {
				err = report(location.timedOut())
			} else {
				err = ctx.Err()
			}
			return none, err
		case attempt == len(pauses) || !errors.Is(err, ErrFailed) && !errors.Is(err, ErrUnreachable):
			return none, reportErr(err)
		}
		location.wait(bounded, pauses[attempt])
		// A pause that ended the call is no retry: the next pass returns its error.
		if bounded.Err() == nil {
			countRetry(location.Name)
		}
	}
}

// wait pauses before a read is made again, or until ctx ends.
func (location *Posix) wait(ctx context.Context, pause time.Duration) {
	if location.pause != nil {
		location.pause(ctx, pause)
		return
	}
	select {
	case <-time.After(pause):
	case <-ctx.Done():
	}
}

func (location *Posix) timedOut() *fault {
	return &fault{kind: ErrTimeout, location: location.Name, cause: "no answer in time"}
}

// onRootAttempt makes one disk call on the location's folder without logging
// its fault, so callers that retry only warn once retries are exhausted.
func onRootAttempt[Result any](ctx context.Context, location *Posix, call func(*os.Root) (Result, error), discard func(Result)) (Result, error) {
	value, err := onDisk(ctx, location, func() (Result, error) {
		root, err := location.open()
		if err != nil {
			var none Result
			return none, err
		}
		defer root.Close()
		return call(root)
	}, discard)
	return value, location.classify(err)
}

// onRoot makes a disk call on the location's folder.
func onRoot[Result any](ctx context.Context, location *Posix, call func(*os.Root) (Result, error), discard func(Result)) (Result, error) {
	value, err := onRootAttempt(ctx, location, call, discard)
	return value, reportErr(err)
}

// lookup finds key without following a link: it stops at the first part that
// is one, and returns that part's key.
func lookup(root *os.Root, key string) (found string, info fs.FileInfo, err error) {
	parts := strings.Split(key, "/")
	for end := range parts {
		found = strings.Join(parts[:end+1], "/")
		info, err = root.Lstat(found)
		if err != nil || info.Mode()&fs.ModeSymlink != 0 {
			break
		}
	}
	return found, info, err
}

// absent says that nothing is at a key: it is missing, or goes through a file.
func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func diskObject(key string, info fs.FileInfo) Object {
	return Object{Key: key, Size: info.Size(), ETag: fmt.Sprintf("%x-%x", info.Size(), info.ModTime().UnixNano())}
}

// Stat describes the file at key. A folder or a link is not a file.
func (location *Posix) Stat(ctx context.Context, key string) (object Object, err error) {
	defer func() { countRequest(location.Name, "stat", err) }()
	if !validKey(key) {
		return Object{}, location.fail(location.badKey())
	}
	return readRoot(ctx, location, func(root *os.Root) (Object, error) {
		_, info, err := lookup(root, key)
		if absent(err) || err == nil && !info.Mode().IsRegular() {
			return Object{}, location.notFound()
		}
		if err != nil {
			return Object{}, err
		}
		return diskObject(key, info), nil
	}, nil)
}

// Holds says whether the location's folder has anything in it but system folders.
func (location *Posix) Holds(ctx context.Context) (holds bool, err error) {
	defer func() { countRequest(location.Name, "list", err) }()
	return readRoot(ctx, location, func(root *os.Root) (bool, error) {
		folder, err := root.Open(".")
		if err != nil {
			return false, err
		}
		defer folder.Close()
		for {
			names, err := folder.Readdirnames(16)
			if slices.ContainsFunc(names, func(name string) bool { return !InSystemFolder(name) }) {
				return true, nil
			}
			if err == io.EOF {
				return false, nil
			}
			if err != nil {
				return false, err
			}
		}
	}, nil)
}

type openFile struct {
	file   *os.File
	object Object
	info   fs.FileInfo
}

// Open reads key from an offset to the end the file has when it is opened.
func (location *Posix) Open(ctx context.Context, key string, from int64, version string) (reader io.ReadCloser, object Object, err error) {
	defer func() { countRequest(location.Name, "get", err) }()
	if !validKey(key) {
		return nil, Object{}, location.fail(location.badKey())
	}
	opened, err := readRoot(ctx, location, func(root *os.Root) (openFile, error) {
		return location.openAt(root, key, from, version)
	}, func(late openFile) { late.file.Close() })
	if err != nil {
		return nil, Object{}, err
	}
	body := &diskBody{ctx: ctx, location: location, file: opened.file}
	return &whole{ReadCloser: body, left: opened.object.Size - from, location: location.Name}, opened.object, nil
}

func (location *Posix) openAt(root *os.Root, key string, from int64, version string) (openFile, error) {
	_, info, err := lookup(root, key)
	if absent(err) || err == nil && !info.Mode().IsRegular() {
		return openFile{}, location.notFound()
	}
	if err != nil {
		return openFile{}, err
	}
	// Non-blocking, so that a pipe put where the file was can't hold the open.
	file, err := root.OpenFile(key, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if absent(err) {
		return openFile{}, location.notFound()
	}
	if err != nil {
		return openFile{}, err
	}
	opened, err := file.Stat()
	if err == nil && !opened.Mode().IsRegular() {
		err = location.notFound()
	}
	if err == nil && version != "" && version != diskObject(key, opened).ETag {
		err = &fault{kind: ErrChanged, location: location.Name, cause: "the file's size or time differs"}
	}
	if err == nil {
		_, err = file.Seek(from, io.SeekStart)
	}
	if err != nil {
		file.Close()
		return openFile{}, err
	}
	return openFile{file, diskObject(key, opened), opened}, nil
}

// diskBody reads an open file, each read bounded.
type diskBody struct {
	ctx      context.Context
	location *Posix
	file     *os.File
	buffer   []byte // Not the caller's: a read given up on may still write to it.
	failed   error  // After one, the buffer is not used again.
}

func (body *diskBody) Read(into []byte) (int, error) {
	if body.failed != nil {
		return 0, body.failed
	}
	if cap(body.buffer) < len(into) {
		body.buffer = make([]byte, len(into))
	}
	buffer := body.buffer[:len(into)]
	count, err := onDisk(body.ctx, body.location, func() (int, error) { return body.file.Read(buffer) }, nil)
	copy(into, buffer[:count])
	countBytes(body.location.Name, "get", int64(count))
	if err != nil && err != io.EOF {
		body.failed = body.location.fail(err)
		return count, body.failed
	}
	return count, err
}

func (body *diskBody) Close() error { return body.file.Close() }

// Put writes to a temporary file and renames it, so that a reader sees the old
// file or the new one, never part of either.
func (location *Posix) Put(ctx context.Context, key string, body io.Reader) (err error) {
	defer func() { countRequest(location.Name, "put", err) }()
	if !validKey(key) {
		return location.fail(location.badKey())
	}
	temp, err := onRoot(ctx, location, func(root *os.Root) (openFile, error) {
		found, info, err := lookup(root, key)
		if err == nil && (info.Mode()&fs.ModeSymlink != 0 || found == key && info.IsDir()) {
			return openFile{}, location.badKey()
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return openFile{}, err
		}
		return createInDir(ctx, root, path.Dir(key))
	}, func(late openFile) { late.file.Close() })
	if err != nil {
		return err
	}
	defer location.remove(context.WithoutCancel(ctx), temp.object.Key)
	defer temp.file.Close()
	if err = location.write(ctx, temp.file, body); err != nil {
		return err
	}
	_, err = onRoot(ctx, location, func(root *os.Root) (struct{}, error) {
		return struct{}{}, root.Rename(temp.object.Key, key)
	}, nil)
	return err
}

// write copies body into file. An error of body is the caller's, not the store's.
func (location *Posix) write(ctx context.Context, file *os.File, body io.Reader) error {
	buffer := make([]byte, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		count, readErr := body.Read(buffer)
		if count > 0 {
			written, err := onDisk(ctx, location, func() (int, error) { return file.Write(buffer[:count]) }, nil)
			countBytes(location.Name, "put", int64(written))
			if err != nil {
				return location.fail(err)
			}
		}
		if readErr == io.EOF {
			_, err := onDisk(ctx, location, func() (struct{}, error) { return struct{}{}, file.Close() }, nil)
			return location.fail(err)
		}
		if readErr != nil {
			return readErr
		}
	}
}

// remove deletes a temporary file that was not renamed, if it can.
func (location *Posix) remove(ctx context.Context, temp string) {
	onDisk(ctx, location, func() (struct{}, error) { //nolint:errcheck // A listing of the made location removes what stays.
		root, err := location.open()
		if err != nil {
			return struct{}{}, err
		}
		defer root.Close()
		return struct{}{}, root.Remove(temp)
	}, nil)
}

// createInDir makes the folder and a temporary file in it. A Delete that
// empties the folder can remove it between the two steps (a sweep removing an
// item's old image as the scan puts its new one), so it tries again: once the
// file is in the folder, nothing can remove the folder. Each try that loses the
// race costs two system calls, so the bound is only for a failure that is not a
// race. The object's key is the temporary file's.
func createInDir(ctx context.Context, root *os.Root, dir string) (openFile, error) {
	var err error
	for range 100000 {
		if err = ctx.Err(); err != nil {
			return openFile{}, err
		}
		if err = root.MkdirAll(dir, 0o755); err == nil {
			name := path.Join(dir, tempPrefix+rand.Text())
			var file *os.File
			if file, err = root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); err == nil {
				return openFile{file: file, object: Object{Key: name}}, nil
			}
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	return openFile{}, err
}

// Delete removes the file, and each folder above it that leaves empty, so swept
// transcode specs and their generations don't leave a folder each.
func (location *Posix) Delete(ctx context.Context, key string) (err error) {
	defer func() { countRequest(location.Name, "delete", err) }()
	if !validKey(key) {
		return location.fail(location.badKey())
	}
	_, err = onRoot(ctx, location, func(root *os.Root) (struct{}, error) {
		found, info, err := lookup(root, key)
		if absent(err) {
			return struct{}{}, nil
		}
		if err != nil {
			return struct{}{}, err
		}
		if info.Mode()&fs.ModeSymlink != 0 || found == key && info.IsDir() {
			return struct{}{}, location.badKey()
		}
		if err := root.Remove(key); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return struct{}{}, err
		}
		// Each folder the delete leaves empty, up to but never the root itself, which is empty whenever its last
		// file goes. Remove fails, correctly, at the first folder that isn't empty.
		for dir := path.Dir(key); dir != "."; dir = path.Dir(dir) {
			if root.Remove(dir) != nil {
				break
			}
		}
		return struct{}{}, nil
	}, nil)
	return err
}

// List walks the folder tree. The version is made of a file's size and time,
// which survive a rename, so a moved file can keep its title.
func (location *Posix) List(ctx context.Context, folder string) (objects []Object, skipped []Skipped, err error) {
	defer func() { countRequest(location.Name, "list", err) }()
	folder = strings.TrimSuffix(folder, "/")
	if folder != "" && !validKey(folder) {
		return nil, nil, location.fail(location.badKey())
	}
	if InSystemFolder(folder) {
		return nil, nil, nil
	}
	root, err := onDisk(ctx, location, location.open, func(late *os.Root) { late.Close() })
	if err != nil {
		return nil, nil, location.fail(err)
	}
	defer root.Close()
	walk := &diskWalk{ctx: ctx, location: location, root: root}
	if err = walk.start(folder); err != nil {
		return nil, nil, location.fail(err)
	}
	slices.SortFunc(walk.objects, func(first, second Object) int { return strings.Compare(first.Key, second.Key) })
	reportSkipped(location.Name, walk.skipped)
	return walk.objects, walk.skipped, nil
}

type diskWalk struct {
	ctx      context.Context
	location *Posix
	root     *os.Root
	objects  []Object
	skipped  []Skipped
}

// start lists folder. Only a root it can't read is an error.
func (walker *diskWalk) start(folder string) error {
	if folder == "" {
		entries, err := walker.readDir(".")
		if gaveUp(err) {
			return err
		}
		if err != nil {
			return walker.location.unreachable(err)
		}
		return walker.walk(".", entries)
	}
	type part struct {
		key  string
		info fs.FileInfo
	}
	found, err := onDisk(walker.ctx, walker.location, func() (part, error) {
		key, info, err := lookup(walker.root, folder)
		return part{key, info}, err
	}, nil)
	switch {
	case absent(err):
		return nil // A folder with nothing under it lists nothing.
	case gaveUp(err):
		return err
	case err != nil:
		walker.skip(folder, "unreadable")
		return nil
	case found.info.Mode()&fs.ModeSymlink != 0:
		walker.skip(found.key, "link")
		return nil
	case !found.info.IsDir():
		return nil
	}
	return walker.enter(folder)
}

// gaveUp says that the folder stopped answering, or the caller stopped waiting.
func gaveUp(err error) bool {
	return errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (walker *diskWalk) skip(key, kind string) {
	walker.skipped = append(walker.skipped, Skipped{Key: key, Kind: kind})
}

func (walker *diskWalk) readDir(dir string) ([]fs.DirEntry, error) {
	return onDisk(walker.ctx, walker.location, func() ([]fs.DirEntry, error) { return fs.ReadDir(walker.root.FS(), dir) }, nil)
}

// enter walks a folder below the root; one it can't read is reported and passed by.
func (walker *diskWalk) enter(dir string) error {
	entries, err := walker.readDir(dir)
	if gaveUp(err) {
		return err
	}
	if err != nil {
		walker.skip(dir, "unreadable")
		return nil
	}
	return walker.walk(dir, entries)
}

func (walker *diskWalk) walk(dir string, entries []fs.DirEntry) error {
	for _, entry := range entries {
		key := path.Join(dir, entry.Name())
		var err error
		switch {
		case InSystemFolder(entry.Name()): // Not entered, and no fault of it reported.
		case !validKey(key):
			walker.skip(key, "bad-key")
		case entry.Type()&fs.ModeSymlink != 0:
			walker.skip(key, "link")
		case entry.IsDir():
			err = walker.enter(key)
		case !entry.Type().IsRegular():
			walker.skip(key, "unreadable")
		default:
			err = walker.file(key)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (walker *diskWalk) file(key string) error {
	info, err := onDisk(walker.ctx, walker.location, func() (fs.FileInfo, error) { return walker.root.Lstat(key) }, nil)
	switch {
	case gaveUp(err):
		return err
	case absent(err): // Removed since the folder was read.
	case err != nil:
		walker.skip(key, "unreadable")
	case !strings.HasPrefix(path.Base(key), tempPrefix):
		walker.objects = append(walker.objects, diskObject(key, info))
	case walker.location.Made && time.Since(info.ModTime()) > tempAge:
		walker.location.remove(walker.ctx, key) // Left by a Put that never ended.
	}
	return nil
}
