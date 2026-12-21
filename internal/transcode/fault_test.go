package transcode

import (
	"errors"
	"fmt"
	"io/fs"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
)

// exited is the error of a tool that exited with status, or was ended by a signal it did not catch.
func exited(t *testing.T, script string) error {
	t.Helper()
	err := exec.Command("sh", "-c", script).Run()
	if err == nil {
		t.Fatalf("sh -c %q did not fail", script)
	}
	return err
}

// Whose a failed copy's failure is: the film's only on evidence of the film, the worker's on evidence of its
// machine, which outranks the film's, and nobody's otherwise. A fresh job is made for the request that waited
// on a worker's fault or a store's, never on the film's.
func TestWhoseAFailedCopysFailureIs(t *testing.T) {
	const scratch = "/var/lib/worker/scratch"
	ffmpeg := func(status int, said string) error {
		return ffmpegExit{exited(t, "exit "+strconv.Itoa(status)), said}
	}
	full := &fs.PathError{Op: "write", Path: scratch + "/job-1/0.mp4", Err: syscall.ENOSPC}
	for name, each := range map[string]struct {
		err       error
		wantFault string
		wantAgain bool
	}{
		"ffmpeg finds the film's data invalid":           {ffmpeg(183, "Invalid data found when processing input"), faultFilm, false},
		"ffmpeg finds a manifest, not a film":            {ffmpeg(234, "[dash @ 0x1] Format not on whitelist 'matroska,mov'"), faultFilm, false},
		"the film's input ends early":                    {fmt.Errorf("segment 3: %w", errEndedEarly), faultFilm, false},
		"the film's keyframe index is wrong":             {fmt.Errorf("segment 3: %w", errWrongIndex), faultFilm, false},
		"ffmpeg is ended by a signal it catches":         {ffmpeg(255, ""), faultWorker, true},
		"ffmpeg is ended by a signal it cannot catch":    {ffmpegExit{exited(t, "kill -KILL $$"), ""}, faultWorker, true},
		"ffmpeg's libraries are missing":                 {ffmpeg(127, "error while loading shared libraries: libavdevice.so.60"), faultWorker, true},
		"ffmpeg cannot be started":                       {&exec.Error{Name: "ffmpeg", Err: exec.ErrNotFound}, faultWorker, true},
		"ffmpeg is refused a thread":                     {ffmpeg(245, "pthread_create() failed: Resource temporarily unavailable"), faultWorker, true},
		"ffmpeg is refused memory":                       {ffmpeg(244, "Cannot allocate memory"), faultWorker, true},
		"ffmpeg is refused a file":                       {ffmpeg(232, "Too many open files"), faultWorker, true},
		"ffmpeg says the working folder is full":         {ffmpeg(228, "No space left on device"), faultWorker, true},
		"invalid data, and words about the machine":      {ffmpeg(183, "Error writing trailer: No space left on device"), faultWorker, true},
		"invalid data, and the working folder is named":  {ffmpeg(183, "Could not open "+scratch+"/job-1/g3.m4s"), faultWorker, true},
		"the working folder refuses a file":              {fmt.Errorf("joining segment 3: %w", full), faultWorker, true},
		"the working folder did not keep a piece":        {kept("g3.m4s", []byte{0, 0, 0, 24, 'm', 'o', 'o', 'f'}, "moof", "mdat"), faultWorker, true},
		"ffmpeg stands still, nothing says the film's":   {&stallFault{err: errors.New("ffmpeg made no segment in 1m0s")}, faultWorker, true},
		"ffmpeg stands still, the film's own":            {&stallFault{err: errors.New("ffmpeg made no segment in 1m0s"), counted: true}, "", false},
		"ffmpeg stands still again at the same place":    {&stallFault{err: errors.New("ffmpeg made no segment in 1m0s"), repeated: true}, "", false},
		"a store on a local disk is full":                {fromStore("file:///made", full), "", true},
		"ffmpeg exits with a status nobody knows":        {ffmpeg(1, "Conversion failed!"), "", false},
		"ffmpeg is given an argument it does not accept": {ffmpeg(234, "Invalid argument"), "", false},
	} {
		t.Run(name, func(t *testing.T) {
			fault, again := whose(filesOwn(each.err, nil, scratch), scratch)
			if fault != each.wantFault || again != each.wantAgain {
				t.Errorf("%v: fault %q, again %v; want %q, %v", each.err, fault, again, each.wantFault, each.wantAgain)
			}
		})
	}
	// A film that could not be read all through is no evidence of the film: the read failed, not its data.
	readFailed := errors.New("connection reset")
	if fault, _ := whose(filesOwn(fmt.Errorf("segment 3: %w", errEndedEarly), readFailed, scratch), scratch); fault != "" {
		t.Errorf("an input that ended early after a read of the film failed is held to be the %s's fault", fault)
	}
}

// A piece is whole when boxes fill it exactly and every kind it needs is among them.
func TestAPieceCutShortOrEmptyIsNotKept(t *testing.T) {
	box := func(kind string, size int) []byte {
		data := make([]byte, size)
		data[2], data[3] = byte(size>>8), byte(size)
		copy(data[4:], kind)
		return data
	}
	whole := append(append(box("styp", 24), box("moof", 600)...), box("mdat", 4096)...)
	for name, each := range map[string]struct {
		data []byte
		want bool
	}{
		"whole":                     {whole, true},
		"empty":                     {nil, false},
		"cut inside its last box":   {whole[:len(whole)-1], false},
		"cut at the end of a box":   {whole[:624], false},
		"cut inside a box's header": {whole[:628], false},
	} {
		t.Run(name, func(t *testing.T) {
			err := kept("g3.m4s", each.data, "moof", "mdat")
			var fault *workerFault
			if (err == nil) != each.want || (err != nil && !errors.As(err, &fault)) {
				t.Errorf("kept said %v, want whole %v and any fault the worker's", err, each.want)
			}
		})
	}
}
