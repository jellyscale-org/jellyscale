package playback

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"jellyscale/internal/db"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// cause is what the operator's log says of a refused Play or a mid-play end:
// why, and what the operator can change ("" when the viewer's own action helps).
type cause struct{ why, fix string }

// The causes Making's refusals and a playback's ends are told by.
var (
	noRoleConverts     = cause{"this role was asked for a conversion it can't start", "run a worker beside the api role"}
	workersBusy        = cause{"every worker is busy", "add conversion capacity: another worker, or more cores for one"}
	capacityJoining    = cause{"the conversion's capacity is still joining", "wait for the worker, or add another"}
	tooSlow            = cause{"no machine, or pair of machines, makes it as fast as it is watched", "add a faster worker or a second one"}
	storeSlow          = cause{"the made location could not keep up", "restore the made location, or give it more throughput"}
	lastFailed         = cause{"its last conversion failed, and neither the film nor a worker was found at fault", "read the worker's log for the failed job"}
	noWorker           = cause{"no worker is running", "start a worker"}
	noWorkerTook       = cause{"no worker took its job", "start a worker, or add capacity"}
	jobFailed          = cause{"its job failed", "read the worker's log for the failed job"}
	storeKeptFailing   = cause{"the made location kept failing", "restore the made location"}
	indexChanged       = cause{"its film's keyframe index changed", ""}
	fellBehindMachines = cause{"the conversion fell behind real time: the machines could not keep up", "add a faster worker or a second one"}
	fellBehindStore    = cause{"the conversion fell behind real time: the made location could not keep up", "restore the made location, or give it more throughput"}
	databaseAway       = cause{"the database did not answer within the wait", "restore the database"}
	capTooLow          = cause{"the viewer's data cap is under the smallest re-encode with its sound and headroom", "none on the server: the viewer plays with a higher cap, or none"}
	capSoundNotPlayed  = cause{"the viewer asked for a data cap, which converts the sound to stereo AAC, and this device doesn't take that over HLS", "none on the server: the viewer plays without a cap"}
	capNotReencoded    = cause{"the viewer asked for a data cap, which only a re-encode holds, and this film is not re-encoded for this device", "none on the server: the viewer plays without a cap; an earlier line says when the film's re-encode failed"}
	lockWaitExpired    = cause{"a worker's lock was not retaken within the wait", ""}
	requestWaitRanOut  = cause{"the request's wait ran out", ""}
	timedOutStarting   = cause{"timed out while starting the playback", ""}
)

// admissionCause is why Making refused a conversion, by its reason.
func admissionCause(reason string) cause {
	switch reason {
	case spec.NoWorkerWithFreeCores, spec.WorkersAtCopyBound:
		return workersBusy
	case spec.NoWorkerHoldsIt:
		return tooSlow
	case spec.NoWorkerWithFreeMemory:
		return cause{"every worker's memory budget is taken by the conversions it runs", "add a worker, or give one a larger memory limit"}
	case spec.NoWorkerWithFreeScratch:
		return cause{"every worker's scratch space is taken by the conversions it runs", "add a worker, or give one more free space in its scratch folder"}
	case spec.NoWorkerHasTheMemory:
		return cause{"no worker's memory budget holds the conversion, even with nothing else on it", "give a worker a larger memory limit (a 4K conversion needs 1.9 GiB beside 800 MiB the worker keeps)"}
	case spec.NoWorkerHasTheScratch:
		return cause{"no worker's scratch space holds the conversion, even with nothing else on it", "give a worker more free space in its scratch folder"}
	case spec.JobNotPriced:
		return cause{"the conversion's memory or scratch can't be priced from what the scan read", "rescan the film"}
	case spec.StoreCannotKeepUp:
		return storeSlow
	case spec.RememberedFailure:
		return lastFailed
	case spec.NoWorkerRunning:
		return noWorker
	case spec.NoWorkerOfThisOutputVersion:
		return cause{"no worker runs this replica's version", "finish upgrading the workers"}
	case spec.TranscodeStoreMismatch:
		return cause{"the workers keep made films in another place than this replica", "give the workers and this replica the same made location"}
	case spec.NoTranscodeStore:
		return cause{"no made location is set", "set a made location"}
	}
	return cause{"no worker can make it (" + reason + ")", "read the worker logs"}
}

// causeOf is the cause of a refusal or an end told by its reason alone.
func causeOf(refusal Refusal) cause {
	switch refusal {
	case FilmUnreadable:
		return cause{"the film's file couldn't be read", "read the scan report, then replace or repair the file"}
	case FilmGone:
		return cause{"the film's file can no longer be found", "put the file back, or rescan"}
	case FilmChanged:
		return cause{"the film's file was replaced or touched", ""}
	case CannotConvertNow:
		return noWorker
	}
	return cause{why: string(refusal)}
}

// logRefused writes the one line of a refused Play: its title, the version
// refused (the asked one first), the reason the app was given, the cause and
// the fix. Its time is the record's. A database that didn't answer is named
// though the app is told only to retry; a wait that ran out for another reason
// is told by a fixed phrase, never by the error's own text. A viewer who went
// away is no refusal.
func (service *Service) logRefused(ctx context.Context, request Request, all []candidate, err error) {
	var refusal Refusal
	if !errors.As(err, &refusal) {
		if db.IsAway(err) {
			service.logPlayRefused(request.TitleID, "", WaitAgain, databaseAway)
		} else if errors.Is(err, context.DeadlineExceeded) {
			service.logPlayRefused(request.TitleID, "", WaitAgain, timeoutCause(ctx, err))
		}
		return
	}
	at := slices.IndexFunc(all, func(each candidate) bool {
		return each.refusal == refusal && request.VersionID != "" && each.version.ID == request.VersionID
	})
	if at < 0 {
		at = slices.IndexFunc(all, func(each candidate) bool { return each.refusal == refusal })
	}
	// Only a version the server resolved is ever named: the asked-for id is
	// the device's own words, and a Play refused before any candidate was
	// resolved names none.
	version, why := "", causeOf(refusal)
	if at >= 0 {
		version = all[at].version.ID
		if all[at].cause.why != "" {
			why = all[at].cause
		}
	}
	service.logPlayRefused(request.TitleID, version, refusal, why)
}

// timeoutCause is the fixed cause of a wait that ran out, told by what kind
// of wait it was. The error's own text is never read into the log: it can
// carry hosts and wrapper detail.
func timeoutCause(ctx context.Context, err error) cause {
	switch {
	case connectionTimedOut(err):
		return databaseAway
	case errors.Is(err, transcode.ErrLockWaitExpired):
		return lockWaitExpired
	case ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded):
		return requestWaitRanOut
	}
	return timedOutStarting
}

// connectionTimedOut says whether err is a database connection error carrying
// the deadline. db.IsAway declines every error that wraps a deadline, so the
// connection shapes it names are looked for again here.
func connectionTimedOut(err error) bool {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return false // A file's error is never the database's, as in db.IsAway.
	}
	var connectErr *pgconn.ConnectError
	var opErr *net.OpError
	if errors.As(err, &connectErr) || errors.As(err, &opErr) {
		return true
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return strings.HasPrefix(pgErr.Code, "08") || (strings.HasPrefix(pgErr.Code, "57") && pgErr.Code != "57014")
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		strings.Contains(err.Error(), "conn closed")
}

func (service *Service) logPlayRefused(titleID, versionID string, refusal Refusal, why cause) {
	titleID, versionID = resolvedIDs(titleID, versionID)
	slog.Info("a Play was refused", "title", titleID, "version", versionID, "reason", string(refusal), "cause", why.why, "fix", why.fix)
	countPlayRefusal(refusal, why)
	service.recordFailure("refused", titleID, versionID, refusal, why)
}

// resolvedIDs blanks any id that is not an id the server issued, so no raw
// request value reaches a shared log line or a failure record.
func resolvedIDs(titleID, versionID string) (string, string) {
	if !idShape.MatchString(titleID) {
		titleID = ""
	}
	if !idShape.MatchString(versionID) {
		versionID = ""
	}
	return titleID, versionID
}

// logEnded writes the one line of a playback that ended mid-film: its title,
// version and position, the reason its next report is given, the cause and the
// fix. Its time is the record's.
func (service *Service) logEnded(playbackID, titleID, versionID string, positionMs int64, reason Refusal, why cause) {
	titleID, versionID = resolvedIDs(titleID, versionID)
	slog.Warn("a playback ended mid-film", "playback", playbackID, "title", titleID, "version", versionID,
		"position_ms", positionMs, "reason", string(reason), "cause", why.why, "fix", why.fix)
	countPlaybackEnded(reason, why)
	service.recordFailure("ended", titleID, versionID, reason, why)
}
