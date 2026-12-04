package collection

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"jellyscale/internal/library"
	"jellyscale/internal/safelog"
	"jellyscale/internal/store"
)

// errReplaced is a copy whose file now holds other content. Matching it is the
// scan's, so the copy stays unchecked.
var errReplaced = errors.New("the file was replaced")

// errMovedOn is a copy being checked again, still in use, whose file has another
// version than the one it was checked at.
var errMovedOn = errors.New("another version of the file was seen")

// errOurFault is a fault of the server's own, such as its database failing a
// statement. It says nothing of the film.
var errOurFault = errors.New("the server failed during a check")

// examined is what an attempt found of the file as it is now.
type examined struct {
	token string
	size  int64
	// described says the fingerprint was taken, or found not to be possible.
	described bool
	// fingerprint is "" for a copy that has none: its reading is its own, for
	// this version of its file. ourLimit names ours when that is why.
	fingerprint, ourLimit string
	// read says the film was also read in full, which ended in probe or
	// readError.
	read      bool
	probe     library.Probe
	readError error
}

// check makes one attempt at a claimed copy, and records how it ended.
func (reader *Reader) check(ctx context.Context, job checkJob) {
	attempt, cancel := context.WithTimeout(ctx, readerAttempt)
	defer cancel()
	working, lost := context.WithCancelCause(attempt)
	defer lost(nil)
	if job.firstReading != "" {
		go reader.keep(working, lost, "readings", job.firstReading)
	} else {
		go reader.keep(working, lost, "media_sources", job.sourceID)
	}

	found, err := reader.examine(working, job)
	record := context.WithoutCancel(ctx)
	timedOut := errors.Is(attempt.Err(), context.DeadlineExceeded)
	switch {
	case ctx.Err() != nil:
		reader.releaseCheck(record, job)
	case errors.Is(context.Cause(working), errLeaseLost):
		// The copy may be another worker's now.
	case errors.Is(err, errOurFault):
		slog.Warn("checking a file failed", "location", job.location, "copy", job.sourceID, "error", causeOf(err), "detail", safelog.Detail(err))
		reader.abandonCheck(record, job)
	case errors.Is(err, errMovedOn):
		reader.uncheckMovedOn(record, job, found.token)
	case timedOut && found.read:
		found.readError = &library.Limit{What: "time"}
		reader.finishCheck(record, job, found)
	case timedOut:
		reader.finishCheckFault(record, job, "over-limit")
	case errors.Is(err, errCrashed) && (job.firstReading != "" || job.identity == "") && found.token != "":
		// Our own parsing of it fails the attempt at reading it.
		found.fingerprint, found.read, found.readError = "", true, err
		reader.finishCheck(record, job, found)
	case errors.Is(err, errReplaced):
		reader.leaveToScan(record, job, found.token)
	case errors.Is(err, store.ErrNotFound):
		reader.leaveMissingToScan(record, job)
	case storeReason(err) != "":
		reader.finishCheckFault(record, job, storeReason(err))
		reader.uncheckChanged(record, job.copyJob, found.token, err)
	case err != nil:
		slog.Warn("checking a file failed", "location", job.location, "copy", job.sourceID, "error", causeOf(err), "detail", safelog.Detail(err))
		reader.finishCheckFault(record, job, "read-failed")
	default:
		reader.finishCheck(record, job, found)
	}
}

// examine looks at the file as the store has it now. It reads the film in full
// only where no reading can stand for it: for content never seen, and for a
// copy that has no fingerprint.
func (reader *Reader) examine(ctx context.Context, job checkJob) (found examined, err error) {
	defer func() {
		if crashed := recover(); crashed != nil {
			slog.Error("checking a film crashed", "location", job.location, "copy", job.sourceID,
				"crash", safelog.PanicCause(crashed), "stack", safelog.CrashFrames(), "detail", panicDetail(crashed))
			err = errCrashed
		}
	}()
	film, err := reader.look(ctx, job, &found)
	if err != nil {
		return found, err
	}
	needed, err := reader.mustRead(ctx, job, found)
	if err != nil {
		return found, fmt.Errorf("%w: %w", errOurFault, err)
	}
	if !needed {
		return found, nil
	}
	found.read = true
	found.probe, found.readError = film.Read(ctx, slog.New(slog.DiscardHandler))
	if storeReason(found.readError) != "" {
		return found, found.readError
	}
	return found, nil
}

// look takes the file's version, makes sure it still holds the copy's content,
// and takes its description's fingerprint.
func (reader *Reader) look(ctx context.Context, job checkJob, found *examined) (*library.Film, error) {
	files := reader.films(job.location)
	object, err := files.Stat(ctx, job.key)
	if err != nil {
		return nil, err
	}
	found.token, found.size = object.ETag, object.Size
	// Another version unchecks the copy before anything else is done with it.
	if job.recheck && object.ETag != job.etag {
		return nil, errMovedOn
	}
	if object.ETag != job.etag || object.Size != job.size {
		identity, err := contentIdentity(ctx, files, video{Key: job.key, Size: object.Size, Token: object.ETag})
		if err != nil {
			return nil, err
		}
		if identity != job.identity {
			return nil, errReplaced
		}
	}
	film := library.Open(files, store.Object{Key: job.key, Size: object.Size, ETag: object.ETag})
	// A mostly blank file has no identity, so no other copy can share what is
	// read of it.
	if job.identity == "" {
		found.described = true
		return film, nil
	}
	fingerprint, err := film.Fingerprint(ctx)
	var undescribed *library.Unfingerprinted
	if errors.As(err, &undescribed) {
		found.described, found.ourLimit = true, undescribed.OurLimit
		return film, nil
	}
	if err != nil {
		return nil, err
	}
	found.described, found.fingerprint = true, fingerprint
	return film, nil
}

const (
	ownReadingSQL = `SELECT EXISTS (SELECT 1 FROM readings
		WHERE content_identity = '' AND kind = 'video' AND media_source_id = $1::uuid AND token = $2)`
	identitySeenSQL = `SELECT EXISTS (SELECT 1 FROM readings WHERE content_identity = $1 AND fingerprint <> '')`
	sharedSQL       = `SELECT EXISTS (SELECT 1 FROM readings WHERE content_identity = $1 AND fingerprint = $2)`
)

// mustRead says whether the check reads the film in full. A check of content
// already read never does: what it lacks is left waiting, as a first read, so
// that no check is held up by one.
func (reader *Reader) mustRead(ctx context.Context, job checkJob, found examined) (bool, error) {
	if job.firstReading == "" && !job.recheck && job.identity != "" {
		return false, nil
	}
	query, args := identitySeenSQL, []any{job.identity}
	switch {
	case found.fingerprint == "":
		query, args = ownReadingSQL, []any{job.sourceID, found.token}
	case job.recheck:
		// A checked copy keeps its facts until the new ones are there.
		query, args = sharedSQL, []any{job.identity, found.fingerprint}
	}
	var held bool
	err := reader.Pool.QueryRow(ctx, query, args...).Scan(&held)
	return !held, err
}

// uncheckChanged has a copy checked again after one of our reads of it, pinned
// to token, failed because the file changed. A fault is recorded first, so that
// the new check waits its turn.
func (reader *Reader) uncheckChanged(ctx context.Context, job copyJob, token string, err error) {
	if !errors.Is(err, store.ErrChanged) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	if err := Uncheck(ctx, reader.Pool, job.sourceID, token); err != nil {
		slog.Warn("unchecking a changed file failed", "location", job.location, "copy", job.sourceID, "error", causeOf(err), "detail", safelog.Detail(err))
	}
}
