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
}

// NewPosix returns a Store of the folder at root.
func NewPosix(root string) *Posix {
	if absolute, err := filepath.Abs(root); err == nil {
		root = absolute
	}
	return &Posix{path: root, slots: make(chan struct{}, diskSlots)}
}

// Check says in plain words why the location does not answer, or "" when it does.
func (p *Posix) Check(ctx context.Context) string {
	info, err := onDisk(ctx, p, func() (fs.FileInfo, error) { return os.Stat(p.path) }, nil)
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

// onDisk makes one disk call in one of the location's slots. A call that is
// given up on keeps its slot until it returns; discard then closes what it made.
func onDisk[T any](ctx context.Context, location *Posix, call func() (T, error), discard func(T)) (T, error) {
	var none T
	if err := ctx.Err(); err != nil {
		return none, err
	}
	select {
	case location.slots <- struct{}{}:
	default:
		return none, &fault{kind: ErrTimeout, location: location.Name, cause: "all slots in use"}
	}
	type result struct {
		value T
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
		return none, &fault{kind: ErrTimeout, location: location.Name, cause: "no answer in time"}
	}
}

// fail turns an error of a disk call into the location's fault, and logs it.
func (p *Posix) fail(err error) error {
	var known *fault
	var errno syscall.Errno
	switch {
	case err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded):
		return err
	case errors.As(err, &known):
		return report(known)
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
	return report(&fault{kind: kind, location: p.Name, cause: cause})
}

func (p *Posix) notFound() error { return &fault{kind: ErrNotFound, location: p.Name} }

func (p *Posix) badKey() error {
	return &fault{kind: ErrBadKey, location: p.Name, cause: "a key that breaks the key rules, or a folder's or a link's"}
}

// open opens the location's folder. One that is gone or can't be opened is
// unreachable, never empty.
func (p *Posix) open() (*os.Root, error) {
	resolved := p.resolved.Load()
	if resolved == nil {
		target, err := filepath.EvalSymlinks(p.path)
		if err != nil {
			return nil, p.unreachable(err)
		}
		resolved = &target
	}
	root, err := os.OpenRoot(*resolved)
	if err != nil {
		return nil, p.unreachable(err)
	}
	p.resolved.CompareAndSwap(nil, resolved)
	return root, nil
}

func (p *Posix) unreachable(err error) error {
	var errno syscall.Errno
	cause := "an error with no errno"
	if errors.As(err, &errno) {
		cause = unix.ErrnoName(errno)
	}
	return &fault{kind: ErrUnreachable, location: p.Name, cause: cause}
}

// onRoot makes a disk call on the location's folder.
func onRoot[T any](ctx context.Context, location *Posix, call func(*os.Root) (T, error), discard func(T)) (T, error) {
	value, err := onDisk(ctx, location, func() (T, error) {
		root, err := location.open()
		if err != nil {
			var none T
			return none, err
		}
		defer root.Close()
		return call(root)
	}, discard)
	return value, location.fail(err)
}

// lookup finds key without following a link: it stops at the first part that
// is one, and returns that part's key.
func lookup(root *os.Root, key string) (found string, info fs.FileInfo, err error) {
	parts := strings.Split(key, "/")
	for i := range parts {
		found = strings.Join(parts[:i+1], "/")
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
func (p *Posix) Stat(ctx context.Context, key string) (Object, error) {
	if !validKey(key) {
		return Object{}, p.fail(p.badKey())
	}
	return onRoot(ctx, p, func(root *os.Root) (Object, error) {
		_, info, err := lookup(root, key)
		if absent(err) || err == nil && !info.Mode().IsRegular() {
			return Object{}, p.notFound()
		}
		if err != nil {
			return Object{}, err
		}
		return diskObject(key, info), nil
	}, nil)
}

type openFile struct {
	file   *os.File
	object Object
}

// Open reads key from an offset to the end the file has when it is opened.
func (p *Posix) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, Object, error) {
	if !validKey(key) {
		return nil, Object{}, p.fail(p.badKey())
	}
	opened, err := onRoot(ctx, p, func(root *os.Root) (openFile, error) {
		return p.openAt(root, key, from, version)
	}, func(late openFile) { late.file.Close() })
	if err != nil {
		return nil, Object{}, err
	}
	body := &diskBody{ctx: ctx, location: p, file: opened.file}
	return &whole{ReadCloser: body, left: opened.object.Size - from, location: p.Name}, opened.object, nil
}

func (p *Posix) openAt(root *os.Root, key string, from int64, version string) (openFile, error) {
	_, info, err := lookup(root, key)
	if absent(err) || err == nil && !info.Mode().IsRegular() {
		return openFile{}, p.notFound()
	}
	if err != nil {
		return openFile{}, err
	}
	// Non-blocking, so that a pipe put where the file was can't hold the open.
	file, err := root.OpenFile(key, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if absent(err) {
		return openFile{}, p.notFound()
	}
	if err != nil {
		return openFile{}, err
	}
	opened, err := file.Stat()
	if err == nil && !opened.Mode().IsRegular() {
		err = p.notFound()
	}
	if err == nil && version != "" && version != diskObject(key, opened).ETag {
		err = &fault{kind: ErrChanged, location: p.Name, cause: "the file's size or time differs"}
	}
	if err == nil {
		_, err = file.Seek(from, io.SeekStart)
	}
	if err != nil {
		file.Close()
		return openFile{}, err
	}
	return openFile{file, diskObject(key, opened)}, nil
}

// diskBody reads an open file, each read bounded.
type diskBody struct {
	ctx      context.Context
	location *Posix
	file     *os.File
	buffer   []byte // Not the caller's: a read given up on may still write to it.
	failed   error  // After one, the buffer is not used again.
}

func (b *diskBody) Read(into []byte) (int, error) {
	if b.failed != nil {
		return 0, b.failed
	}
	if cap(b.buffer) < len(into) {
		b.buffer = make([]byte, len(into))
	}
	buffer := b.buffer[:len(into)]
	count, err := onDisk(b.ctx, b.location, func() (int, error) { return b.file.Read(buffer) }, nil)
	copy(into, buffer[:count])
	if err != nil && err != io.EOF {
		b.failed = b.location.fail(err)
		return count, b.failed
	}
	return count, err
}

func (b *diskBody) Close() error { return b.file.Close() }

// Put writes to a temporary file and renames it, so that a reader sees the old
// file or the new one, never part of either.
func (p *Posix) Put(ctx context.Context, key string, body io.Reader) error {
	if !validKey(key) {
		return p.fail(p.badKey())
	}
	// A folder never used yet is made. One that was there and is gone, such as an
	// unmounted volume, is not made again.
	if p.resolved.Load() == nil {
		if _, err := onDisk(ctx, p, func() (struct{}, error) { return struct{}{}, os.MkdirAll(p.path, 0o755) }, nil); err != nil {
			return p.fail(err)
		}
	}
	temp, err := onRoot(ctx, p, func(root *os.Root) (openFile, error) {
		found, info, err := lookup(root, key)
		if err == nil && (info.Mode()&fs.ModeSymlink != 0 || found == key && info.IsDir()) {
			return openFile{}, p.badKey()
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return openFile{}, err
		}
		return createInDir(ctx, root, path.Dir(key))
	}, func(late openFile) { late.file.Close() })
	if err != nil {
		return err
	}
	defer p.remove(context.WithoutCancel(ctx), temp.object.Key)
	defer temp.file.Close()
	if err := p.write(ctx, temp.file, body); err != nil {
		return err
	}
	_, err = onRoot(ctx, p, func(root *os.Root) (struct{}, error) {
		return struct{}{}, root.Rename(temp.object.Key, key)
	}, nil)
	return err
}

// write copies body into file. An error of body is the caller's, not the store's.
func (p *Posix) write(ctx context.Context, file *os.File, body io.Reader) error {
	buffer := make([]byte, 64<<10)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		count, readErr := body.Read(buffer)
		if count > 0 {
			if _, err := onDisk(ctx, p, func() (int, error) { return file.Write(buffer[:count]) }, nil); err != nil {
				return p.fail(err)
			}
		}
		if readErr == io.EOF {
			_, err := onDisk(ctx, p, func() (struct{}, error) { return struct{}{}, file.Close() }, nil)
			return p.fail(err)
		}
		if readErr != nil {
			return readErr
		}
	}
}

// remove deletes a temporary file that was not renamed, if it can.
func (p *Posix) remove(ctx context.Context, temp string) {
	onDisk(ctx, p, func() (struct{}, error) { //nolint:errcheck // A listing of the made location removes what stays.
		root, err := p.open()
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
				return openFile{file, Object{Key: name}}, nil
			}
		}
		if !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	return openFile{}, err
}

// Delete removes the file, and its folder if that leaves it empty, so swept
// transcode specs don't leave a folder each.
func (p *Posix) Delete(ctx context.Context, key string) error {
	if !validKey(key) {
		return p.fail(p.badKey())
	}
	_, err := onRoot(ctx, p, func(root *os.Root) (struct{}, error) {
		found, info, err := lookup(root, key)
		if absent(err) {
			return struct{}{}, nil
		}
		if err != nil {
			return struct{}{}, err
		}
		if info.Mode()&fs.ModeSymlink != 0 || found == key && info.IsDir() {
			return struct{}{}, p.badKey()
		}
		if err := root.Remove(key); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return struct{}{}, err
		}
		// Never the root itself, which is empty whenever its last file goes.
		if dir := path.Dir(key); dir != "." {
			root.Remove(dir) //nolint:errcheck // Fails, correctly, when the folder isn't empty.
		}
		return struct{}{}, nil
	}, nil)
	return err
}

// List walks the folder tree. The version is made of a file's size and time,
// which survive a rename, so a moved file can keep its title.
func (p *Posix) List(ctx context.Context, folder string) ([]Object, []Skipped, error) {
	folder = strings.TrimSuffix(folder, "/")
	if folder != "" && !validKey(folder) {
		return nil, nil, p.fail(p.badKey())
	}
	root, err := onDisk(ctx, p, p.open, func(late *os.Root) { late.Close() })
	if err != nil {
		return nil, nil, p.fail(err)
	}
	defer root.Close()
	walk := &diskWalk{ctx: ctx, location: p, root: root}
	if err := walk.start(folder); err != nil {
		return nil, nil, p.fail(err)
	}
	slices.SortFunc(walk.objects, func(a, b Object) int { return strings.Compare(a.Key, b.Key) })
	reportSkipped(p.Name, walk.skipped)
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
func (w *diskWalk) start(folder string) error {
	if folder == "" {
		entries, err := w.readDir(".")
		if gaveUp(err) {
			return err
		}
		if err != nil {
			return w.location.unreachable(err)
		}
		return w.walk(".", entries)
	}
	type part struct {
		key  string
		info fs.FileInfo
	}
	found, err := onDisk(w.ctx, w.location, func() (part, error) {
		key, info, err := lookup(w.root, folder)
		return part{key, info}, err
	}, nil)
	switch {
	case absent(err):
		return nil // A folder with nothing under it lists nothing.
	case gaveUp(err):
		return err
	case err != nil:
		w.skip(folder, "unreadable")
		return nil
	case found.info.Mode()&fs.ModeSymlink != 0:
		w.skip(found.key, "link")
		return nil
	case !found.info.IsDir():
		return nil
	}
	return w.enter(folder)
}

// gaveUp says that the folder stopped answering, or the caller stopped waiting.
func gaveUp(err error) bool {
	return errors.Is(err, ErrTimeout) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (w *diskWalk) skip(key, kind string) {
	w.skipped = append(w.skipped, Skipped{Key: key, Kind: kind})
}

func (w *diskWalk) readDir(dir string) ([]fs.DirEntry, error) {
	return onDisk(w.ctx, w.location, func() ([]fs.DirEntry, error) { return fs.ReadDir(w.root.FS(), dir) }, nil)
}

// enter walks a folder below the root; one it can't read is reported and passed by.
func (w *diskWalk) enter(dir string) error {
	entries, err := w.readDir(dir)
	if gaveUp(err) {
		return err
	}
	if err != nil {
		w.skip(dir, "unreadable")
		return nil
	}
	return w.walk(dir, entries)
}

func (w *diskWalk) walk(dir string, entries []fs.DirEntry) error {
	for _, entry := range entries {
		key := path.Join(dir, entry.Name())
		var err error
		switch {
		case !validKey(key):
			w.skip(key, "bad-key")
		case entry.Type()&fs.ModeSymlink != 0:
			w.skip(key, "link")
		case entry.IsDir():
			err = w.enter(key)
		case !entry.Type().IsRegular():
			w.skip(key, "unreadable")
		default:
			err = w.file(key)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (w *diskWalk) file(key string) error {
	info, err := onDisk(w.ctx, w.location, func() (fs.FileInfo, error) { return w.root.Lstat(key) }, nil)
	switch {
	case gaveUp(err):
		return err
	case absent(err): // Removed since the folder was read.
	case err != nil:
		w.skip(key, "unreadable")
	case !strings.HasPrefix(path.Base(key), tempPrefix):
		w.objects = append(w.objects, diskObject(key, info))
	case w.location.Made && time.Since(info.ModTime()) > tempAge:
		w.location.remove(w.ctx, key) // Left by a Put that never ended.
	}
	return nil
}
