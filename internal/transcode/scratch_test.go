package transcode

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// A working folder that could not be made is made at the next job, once it can
// be; one removed under the worker is made again; and the folders of workers
// whose process ended are removed whether or not the worker's own is there.
func TestAWorkingFolderIsMadeOnceItCanBeAndOthersAreReclaimedWithoutIt(t *testing.T) {
	root := t.TempDir()
	scratch := filepath.Join(root, "scratch")
	if err := os.WriteFile(scratch, nil, 0o644); err != nil { // A file where the folder goes.
		t.Fatal(err)
	}
	w := &Worker{Scratch: scratch}
	if _, err := w.workFolder(); err == nil {
		t.Fatal("a working folder was made where a file is")
	}
	if err := os.Remove(scratch); err != nil {
		t.Fatal(err)
	}
	first, err := w.workFolder()
	if err != nil {
		t.Fatalf("the next job's working folder: %v", err)
	}
	if err := os.RemoveAll(first); err != nil {
		t.Fatal(err)
	}
	ended := filepath.Join(scratch, "worker-ended")
	if err := os.Mkdir(ended, 0o755); err != nil {
		t.Fatal(err)
	}
	w.clearScratch()
	if _, err := os.Stat(ended); !os.IsNotExist(err) {
		t.Errorf("the folder of a worker whose process ended is still there: %v", err)
	}
	again, err := w.workFolder()
	if err != nil {
		t.Fatalf("the working folder made again: %v", err)
	}
	if _, err := os.Stat(again); err != nil {
		t.Fatal(err)
	}
	// Held, as a live worker's: another worker passes it over.
	lock, err := os.Open(again)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		t.Error("the working folder made again is not locked")
	}
}
