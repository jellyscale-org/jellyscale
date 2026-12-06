package transcode

import (
	"os"
	"path/filepath"
	"syscall"
)

// A worker's jobs work in a folder of its own inside Scratch, which workers on
// one host may share. The worker holds a lock on its folder for as long as its
// process lives, and the kernel lets the lock go when the process ends however
// it ends; so a folder is another worker's to remove only once its lock can be
// taken. A job's folder is never judged by how long it went untouched: a job
// paused at its lead or waiting its turn keeps it.

// workFolder is the worker's own folder, made and locked on first use. One that
// could not be made is tried again at the next job, and one removed under the
// worker, as a cleaner of a host's temporary files may, is made again.
func (w *Worker) workFolder() (string, error) {
	w.folderMu.Lock()
	defer w.folderMu.Unlock()
	if w.folder != "" {
		if _, err := os.Stat(w.folder); err == nil {
			return w.folder, nil
		}
		w.folderLock.Close()
		w.folder, w.folderLock = "", nil
	}
	folder, lock, err := holdFolder(w.Scratch)
	if err != nil {
		return "", err
	}
	w.folder, w.folderLock = folder, lock
	return folder, nil
}

// holdFolder makes a folder in root and locks it. It is made under a name the
// sweep passes over, and given its own once locked, so no sweep can take it
// between the two.
func holdFolder(root string) (string, *os.File, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return "", nil, err
	}
	made, err := os.MkdirTemp(root, ".new-")
	if err != nil {
		return "", nil, err
	}
	lock, err := os.Open(made)
	if err == nil {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	}
	folder := filepath.Join(root, "worker-"+filepath.Base(made)[len(".new-"):])
	if err == nil {
		err = os.Rename(made, folder)
	}
	if err != nil {
		if lock != nil {
			lock.Close()
		}
		os.RemoveAll(made)
		return "", nil, err
	}
	return folder, lock, nil
}

// clearScratch removes the folders of workers on this host whose process has
// ended, and what their jobs left in them.
// The worker's own is passed over as every live worker's is: its lock is held.
func (w *Worker) clearScratch() {
	if w.Scratch == "" {
		return
	}
	folders, _ := filepath.Glob(filepath.Join(w.Scratch, "worker-*"))
	for _, folder := range folders {
		reclaim(folder)
	}
}

// reclaim removes a worker's folder if no process holds its lock.
func reclaim(folder string) {
	lock, err := os.Open(folder)
	if err != nil {
		return
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return // Its worker is alive.
	}
	os.RemoveAll(folder)
}
