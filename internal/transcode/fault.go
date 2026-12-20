package transcode

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
)

// Whose a failed job's failure is, as its row keeps it. A failure is the
// film's or the worker's only on evidence of it; any other is nobody's, and
// refuses its spec for failureMemory as it always did.
const (
	// faultFilm: the film itself is at fault. A copy's is counted against the
	// film's file as it is now (copy_failures).
	faultFilm = "film"
	// faultWorker: the worker's own machine is: its working folder, its media
	// tools, its limits. It is never counted against a film, and never refuses a
	// Play.
	faultWorker = "worker"
)

const (
	// FilmAttempts is how many jobs must fail on a copy for the film's own
	// reason before Play refuses it: one failure may be a fault nobody
	// recognised, and a film at fault fails every time.
	FilmAttempts = 2
	// FilmRefusal is how long after the last of them the copy stays refused,
	// and how far apart two failures may be and still count together. A file
	// that changes is a new revision, tried at once.
	FilmRefusal = time.Hour
)

// errEndedEarly is a run whose input ended before its last segment.
var errEndedEarly = errors.New("the input ended early")

// invalidData is ffmpeg's exit status when it found the film's data invalid:
// the low byte of its AVERROR_INVALIDDATA.
const invalidData = 183

// notAFilm is what ffmpeg says of a file that turned out to be of a kind no film
// is read as, such as a manifest that names other files.
const notAFilm = "Format not on whitelist"

// ffmpegExit is the exit of the ffmpeg that read the film, with what it said.
type ffmpegExit struct {
	err  error
	said string
}

func (e ffmpegExit) Error() string { return "ffmpeg: " + e.err.Error() + ": " + e.said }
func (e ffmpegExit) Unwrap() error { return e.err }

// filesOwnError is a job's failure that is the film's own.
type filesOwnError struct{ err error }

func (e *filesOwnError) Error() string { return e.err.Error() }
func (e *filesOwnError) Unwrap() error { return e.err }

// workerFault is a failure that is the worker's own machine's. once says no
// fresh job is made for the request that waited: the fault took so long to show
// that the viewer is better told.
type workerFault struct {
	err  error
	once bool
}

func (e *workerFault) Error() string { return e.err.Error() }
func (e *workerFault) Unwrap() error { return e.err }

// filesOwn marks err as the film's own failure when there is evidence of it: its
// keyframe index proved wrong, its input ended early, or ffmpeg found its data
// invalid or of a kind no film is read as; each while every read of it succeeded, the working folder kept what
// ffmpeg wrote, and nothing says the machine was at fault. Anything else (a
// store, a stall, a signal, a tool that could not start or run, a run that made
// nothing, the film changed or gone) is left as it is.
func filesOwn(err, readFailure error, scratch string) error {
	if err == nil || readFailure != nil || notTheFiles(err) || IsStoreError(err) || machinesFault(err, scratch) {
		return err
	}
	var exit ffmpegExit
	invalid := errors.As(err, &exit) && (exitStatus(exit.err) == invalidData || strings.Contains(exit.said, notAFilm))
	if errors.Is(err, errWrongIndex) || errors.Is(err, errEndedEarly) || invalid {
		return &filesOwnError{err}
	}
	return err
}

// whose says whose a failed job's failure is (faultFilm, faultWorker or
// neither), and whether a fresh job is made for the request that waited on it.
func whose(err error, scratch string) (fault string, again bool) {
	var films *filesOwnError
	var workers *workerFault
	var stalled *stallFault
	switch {
	case errors.As(err, &stalled):
		// A stall is the film's only when it was counted, and then it is
		// remembered per place, not retried, and refused by its own count.
		// Any other is the machine's or the store's, and the request that
		// waited is given a fresh job, as for any fault of the worker's. A
		// stall at the place a job of the spec stood still at before has made
		// nothing since, so a fault that stays ends as nobody's: it is not
		// retried, and the spec is refused for failureMemory.
		if stalled.counted || stalled.repeated {
			return "", false
		}
		return faultWorker, true
	case errors.As(err, &films):
		return faultFilm, false
	case notTheFiles(err) && !machinesFault(err, scratch):
		return "", true // A store's.
	case errors.As(err, &workers):
		return faultWorker, !workers.once
	case machinesFault(err, scratch):
		return faultWorker, true
	}
	return "", false
}

// machineStatuses are the exit statuses of a tool the machine stopped or would
// not run: 126 and 127 are a tool that could not be run or found, or whose
// libraries could not be loaded; 255 is ffmpeg ended by a signal it caught; the
// rest are ffmpeg's for an error of the operating system (256 less the errno).
// A film is read over a connection, so none of them is about its data.
var machineStatuses = []int{126, 127, 255,
	256 - int(syscall.EIO), 256 - int(syscall.EAGAIN), 256 - int(syscall.ENOMEM), 256 - int(syscall.EACCES),
	256 - int(syscall.ENFILE), 256 - int(syscall.EMFILE), 256 - int(syscall.ENOSPC), 256 - int(syscall.EROFS),
	256 - int(syscall.EDQUOT)}

// localTrouble are what a tool says when the worker's own machine, not the
// film, stopped it.
var localTrouble = []string{"No space left on device", "Read-only file system", "Permission denied",
	"Disk quota exceeded", "Too many open files", "Cannot allocate memory", "Input/output error",
	"Resource temporarily unavailable", "error while loading shared libraries"}

// machinesFault says whether there is evidence that err is the worker's own
// machine's: it was marked so where it arose, a local file could not be made,
// read or written, a tool could not be started, was ended by a signal or exited
// as the machine makes it, or its words are about the machine.
func machinesFault(err error, scratch string) bool {
	if IsStoreError(err) {
		return false // A store on a local disk fails with the same errors, and is not the worker's.
	}
	var marked *workerFault
	var file *fs.PathError
	var link *os.LinkError
	var start *exec.Error
	if errors.As(err, &marked) || errors.As(err, &file) || errors.As(err, &link) || errors.As(err, &start) {
		return true
	}
	var exited *exec.ExitError
	if errors.As(err, &exited) {
		status, ok := exited.Sys().(syscall.WaitStatus)
		if (ok && status.Signaled()) || slices.Contains(machineStatuses, exited.ExitCode()) {
			return true
		}
	}
	return aboutTheMachine(err.Error(), scratch)
}

// exitStatus is the status a tool exited with, or -1 if err is no exit.
func exitStatus(err error) int {
	var exited *exec.ExitError
	if !errors.As(err, &exited) {
		return -1
	}
	return exited.ExitCode()
}

// aboutTheMachine says whether a tool's words are about the worker's own
// machine: its working folder, or a fault of the machine.
func aboutTheMachine(text, scratch string) bool {
	if folder, err := filepath.Abs(scratch); err == nil && scratch != "" && strings.Contains(text, folder) {
		return true
	}
	for _, trouble := range localTrouble {
		if strings.Contains(text, trouble) {
			return true
		}
	}
	return false
}

// kept says whether a file a tool wrote into the working folder is whole: boxes
// that fill it exactly, with each of the kinds named among them. ffmpeg ignores
// a write its muxer could not make, so a full disk leaves a file cut short or
// empty and an exit like any other; such a file is never stored. Bytes changed
// within a whole file are not found.
func kept(name string, data []byte, kinds ...string) error {
	seen := map[string]bool{}
	for rest := data; len(rest) > 0; {
		kind, _, after, ok := nextBox(rest)
		if !ok {
			return notKept(name, fmt.Sprintf("its %d bytes end inside a box", len(data)))
		}
		seen[kind], rest = true, after
	}
	for _, kind := range kinds {
		if !seen[kind] {
			return notKept(name, fmt.Sprintf("its %d bytes hold no %s box", len(data), kind))
		}
	}
	return nil
}

// notKept is the fault of a working folder that did not keep what a tool wrote.
func notKept(name, how string) error {
	return &workerFault{err: fmt.Errorf("the worker's working folder did not keep %s as ffmpeg wrote it (%s): it may be full", filepath.Base(name), how)}
}

// keptFile is kept for a file in the working folder.
func keptFile(name string, kinds ...string) error {
	data, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	return kept(name, data, kinds...)
}

// CopyFailed says why Play refuses a copy whose film is at fault at this version
// of the file, or "" if it does not: FilmAttempts jobs failed for the film's own
// reason, each within FilmRefusal of the one before and the last within it of
// now. A new version is tried again at once.
func CopyFailed(ctx context.Context, conn rowQuerier, copyID, token string) (why string, err error) {
	err = conn.QueryRow(ctx, `SELECT failure FROM copy_failures WHERE copy_id = $1::uuid AND token = $2
		AND attempts >= $3 AND failed_at > now() - make_interval(secs => $4)`,
		copyID, token, FilmAttempts, FilmRefusal.Seconds()).Scan(&why)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return why, err
}

// rememberCopyFailure counts one more job of the copy that failed for the
// film's own reason; a failure older than FilmRefusal is forgotten first. The
// copy may have gone since; then there is nothing to remember.
func rememberCopyFailure(ctx context.Context, conn execer, job claimed, reason string) error {
	_, err := conn.Exec(ctx, `INSERT INTO copy_failures (copy_id, token, failure)
		SELECT id, $2, $3 FROM media_sources WHERE id = $1::uuid
		ON CONFLICT (copy_id, token) DO UPDATE SET failure = EXCLUDED.failure, failed_at = now(),
			attempts = CASE WHEN copy_failures.failed_at > now() - make_interval(secs => $4)
				THEN copy_failures.attempts + 1 ELSE 1 END`,
		job.Spec.Source, job.Spec.ETag, reason, FilmRefusal.Seconds())
	return err
}

// IsStoreError says whether a segment could not be had because the store
// failed, rather than Postgres or a job.
func IsStoreError(err error) bool {
	var stored *storeError
	return errors.As(err, &stored)
}
