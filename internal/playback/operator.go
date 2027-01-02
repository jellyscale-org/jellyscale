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
	"jellyscale/internal/people"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// cause is what the operator's log says of a refused Play or a mid-play end:
// why, and what the operator can change ("" when the viewer's own action helps).
// code is its stable short identifier for Prometheus labels.
type cause struct{ code, why, fix string }

// The causes Making's refusals and a playback's ends are told by.
var (
	noRoleConverts               = cause{"role_cannot_convert", "this role was asked for a conversion it can't start", "run a worker beside the api role"}
	workersBusy                  = cause{"workers_busy", "every worker is busy", "add conversion capacity: another worker, or more cores for one"}
	capacityJoining              = cause{"capacity_joining", "the conversion's capacity is still joining", "wait for the worker, or add another"}
	rehearsalUnconfirmed         = cause{"rehearsal_unconfirmed", "a worker's slow start-up rehearsal has not been confirmed yet", "wait for the idle confirmation rehearsal, or add capacity"}
	tooSlow                      = cause{"machines_too_slow", "no machine, or pair of machines, makes it as fast as it is watched", "add a faster worker or a second one, or enable location.<name>.prepare = 1080p"}
	storeSlow                    = cause{"store_slow", "the made location could not keep up", "restore the made location, or give it more throughput"}
	lastFailed                   = cause{"last_failed", "its last conversion failed, and neither the film nor a worker was found at fault", "read the worker's log for the failed job"}
	noWorker                     = cause{"no_worker", "no worker is running", "start a worker"}
	noWorkerTook                 = cause{"no_worker_took", "no worker took its job", "start a worker, or add capacity"}
	jobOutputVersionMismatch     = cause{"no_worker_of_output_version", "no worker runs the job's output version", "finish upgrading the workers"}
	jobFailed                    = cause{"job_failed", "its job failed", "read the worker's log for the failed job"}
	storeKeptFailing             = cause{"store_failing", "the made location kept failing", "restore the made location"}
	indexChanged                 = cause{"index_changed", "its film's keyframe index changed", ""}
	fellBehindMachines           = cause{"fell_behind_machine", "the conversion fell behind real time: the machines could not keep up", "add a faster worker or a second one"}
	fellBehindStore              = cause{"fell_behind_store", "the conversion fell behind real time: the made location could not keep up", "restore the made location, or give it more throughput"}
	fellBehindFilm               = cause{"fell_behind_film", "the conversion fell behind real time: the film could not be read fast enough", "give the film's storage more throughput, or see what else is reading it"}
	databaseAway                 = cause{"database_away", "the database did not answer within the wait", "restore the database"}
	capTooLow                    = cause{"cap_too_low", "the viewer's data cap is under the smallest re-encode with its sound and headroom", "none on the server: the viewer plays with a higher cap, or none"}
	capSoundNotPlayed            = cause{"cap_sound_not_played", "the viewer asked for a data cap, which converts the sound to stereo AAC, and this device doesn't take that over HLS", "none on the server: the viewer plays without a cap"}
	capNotReencoded              = cause{"cap_not_reencoded", "the viewer asked for a data cap, which the film's own picture was not shown to hold, and this film is not re-encoded for this device", "none on the server: the viewer plays without a cap; an earlier line says when the film's re-encode failed or why its own picture was not sent"}
	capRenditionNotMet           = cause{"cap_rendition_not_met", "the viewer chose a rendition that can't be held under their data cap", "none on the server: the viewer plays without a cap, or chooses a rendition the cap holds"}
	capOriginalUnmeasured        = cause{"cap_original_unmeasured", "the viewer chose the original under a data cap, and the film's peak bitrate was never measured", "none on the server until the film is read again, which measures it: the viewer plays without a cap, or chooses a rendition the cap holds"}
	capOriginalCounting          = cause{"cap_original_counting", "the viewer chose the original under a data cap, and the film's Cues bound its peak over the cap: its packets are being counted in the background", "none on the server: once the count is done a later Play sends the original if its peak holds the cap; meanwhile the viewer plays without a cap, or chooses a rendition the cap holds"}
	renditionUnavailable         = cause{"rendition_unavailable", "the chosen rendition is not available for this film on this device", "none on the server: the viewer chooses a rendition the version offers on this device"}
	renditionLockedUnsustainable = cause{"rendition_locked_unsustainable", "the explicitly chosen rendition could not be sustained and automatic downgrades are locked", "none on the server: the viewer can switch to automatic quality, or choose another rendition"}
	accountStreamLimit           = cause{"account_stream_limit", "the viewer's account already holds as many live playbacks as playback.accountLimit allows", "raise playback.accountLimit to allow more at once; otherwise the viewer stops a playback of the account or waits for one to end"}
	subtitleBitmapUnsupported    = cause{"subtitle_bitmap_unsupported", "the device does not declare bitmap-cues-png support, and a picture subtitle cannot be sent as WebVTT", "none on the server: the device must declare bitmap-cues-png support, or the viewer plays without this subtitle"}
	subtitleWebVTTUnsupported    = cause{"subtitle_webvtt_unsupported", "the device does not accept WebVTT subtitles over this delivery", "none on the server: the device must accept WebVTT, or the viewer plays without this subtitle"}
	subtitleUnreadable           = cause{"subtitle_unreadable", "the picked subtitle track could not be read from the film", "read the scan report, then replace or repair the file"}
	subtitleNotWebVTT            = cause{"subtitle_not_webvtt", "the picked subtitle cannot be delivered as WebVTT", ""}
	audioNotPlayedOverHLS        = cause{"audio_not_played_over_hls", "the picked audio track cannot be delivered in a format this device plays over HLS", ""}
	audioNotConverted            = cause{"audio_not_converted", "no conversion is available to deliver the picked audio track over HLS", ""}
	besideTrackNotDelivered      = cause{"beside_track_not_delivered", "a sound or picture subtitle file beside the film cannot be delivered yet", ""}
	trackMissingOnCopy           = cause{"track_missing_on_copy", "the picked track is not present on the checked copy of the film", "rescan the film"}
	lockWaitExpired              = cause{"lock_wait_expired", "a worker's lock was not retaken within the wait", ""}
	requestWaitRanOut            = cause{"request_wait_ran_out", "the request's wait ran out", ""}
	timedOutStarting             = cause{"timed_out_starting", "timed out while starting the playback", ""}
)

// admissionCause is why Making refused a conversion, by its reason. A reason
// not in this list gets a fixed cause: admission reasons are never interpolated
// into a metric label or log phrase.
func admissionCause(reason string) cause {
	switch reason {
	case spec.NoWorkerWithFreeCores, spec.WorkersAtCopyBound:
		return workersBusy
	case spec.NoWorkerHoldsIt:
		return tooSlow
	case spec.NoWorkerWithFreeMemory:
		return cause{"workers_memory_busy", "every worker's memory budget is taken by the conversions it runs", "add a worker, or give one a larger memory limit"}
	case spec.NoWorkerWithFreeScratch:
		return cause{"workers_scratch_busy", "every worker's scratch space is taken by the conversions it runs", "add a worker, or give one more free space in its scratch folder"}
	case spec.NoWorkerHasTheMemory:
		return cause{"no_worker_has_memory", "no worker's memory budget holds the conversion, even with nothing else on it", "give a worker a larger memory limit (a 4K-to-1080p conversion needs 1.9 GiB live or 2.6 GiB prepared, 1440p HDR 2.3 GiB live or 3.2 GiB prepared, and 4K HDR up to 3.7 GiB live or 5.0 GiB prepared beside 900 MiB the worker keeps)"}
	case spec.NoWorkerHasTheScratch:
		return cause{"no_worker_has_scratch", "no worker's scratch space holds the conversion, even with nothing else on it", "give a worker more free space in its scratch folder"}
	case spec.JobNotPriced:
		return cause{"job_not_priced", "the conversion's memory or scratch can't be priced from what the scan read", "rescan the film"}
	case spec.StoreCannotKeepUp:
		return storeSlow
	case spec.RememberedFailure:
		return lastFailed
	case spec.NoWorkerRunning:
		return noWorker
	case spec.NoWorkerOfThisOutputVersion:
		return cause{"no_worker_of_output_version", "no worker runs this replica's version", "finish upgrading the workers"}
	case spec.TranscodeStoreMismatch:
		return cause{"transcode_store_mismatch", "the workers keep made films in another place than this replica", "give the workers and this replica the same made location"}
	case spec.NoTranscodeStore:
		return cause{"no_transcode_store", "no made location is set", "set a made location"}
	}
	return cause{"admission_other", "no worker can make it for an admission reason this release does not name", "read the worker logs"}
}

// causeOf is the cause of a refusal or an end told by its reason alone.
func causeOf(refusal Refusal) cause {
	switch refusal {
	case FilmUnreadable:
		return cause{"film_unreadable", "the film's file couldn't be read", "read the scan report, then replace or repair the file"}
	case FilmGone:
		return cause{"film_gone", "the film's file can no longer be found", "put the file back, or rescan"}
	case FilmChanged:
		return cause{"film_changed", "the film's file was replaced or touched", ""}
	case CannotConvertNow:
		return noWorker
	case RenditionUnavailable:
		return renditionUnavailable
	case AccountStreamLimit:
		return accountStreamLimit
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
			service.logPlayRefused(request.TitleID, "", WaitAgain, databaseAway, request.deviceID, request.App, nil)
		} else if errors.Is(err, context.DeadlineExceeded) {
			service.logPlayRefused(request.TitleID, "", WaitAgain, timeoutCause(ctx, err), request.deviceID, request.App, nil)
		}
		return
	}
	at := slices.IndexFunc(all, func(each candidate) bool {
		return each.refusal == refusal && request.VersionID != "" && each.version.ID == request.VersionID
	})
	if at < 0 {
		at = slices.IndexFunc(all, func(each candidate) bool { return each.refusal == refusal })
	}
	if at < 0 && (refusal == PictureLimitNotMet || refusal == ServerPictureLimitNotMet) {
		// Said in place of another refusal, so no version carries it: name the
		// one asked for, else the first.
		at = slices.IndexFunc(all, func(each candidate) bool {
			return request.VersionID == "" || strings.EqualFold(each.version.ID, request.VersionID)
		})
	}
	// Only a version the server resolved is ever named: the asked-for id is
	// the device's own words, and a Play refused before any candidate was
	// resolved names none.
	version, why := "", causeOf(refusal)
	var inputs any
	var attrs []any
	if at >= 0 {
		version = all[at].version.ID
		if all[at].inputs != nil {
			inputs = all[at].inputs
		}
		if all[at].cause.why != "" {
			why = all[at].cause
		}
		switch refusal {
		case TrackUnavailable:
			audio, sub := all[at].unavailableAudio, all[at].unavailableSubtitle
			if audio != "" {
				attrs = append(attrs, "audio_track", audio)
			}
			if sub != "" {
				attrs = append(attrs, "subtitle_track", sub)
			}
			if audio != "" || sub != "" {
				inputs = &trackInputs{AudioTrackID: audio, SubtitleTrackID: sub}
			}
		case TrackNotFound:
			if all[at].audioMissing || all[at].subtitleMissing {
				inputs = &trackInputs{AudioMissing: all[at].audioMissing, SubtitleMissing: all[at].subtitleMissing}
			}
		}
	} else if refusal == TrackNotFound && request.hasTrackPicks() {
		inputs = &trackInputs{
			AudioMissing:    request.AudioTrackID != nil,
			SubtitleMissing: request.SubtitleTrackID != nil,
		}
	}
	service.logPlayRefused(request.TitleID, version, refusal, why, request.deviceID, request.App, inputs, attrs...)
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

func (service *Service) logPlayRefused(titleID, versionID string, refusal Refusal, why cause, deviceID, app string, inputs any, attrs ...any) {
	titleID, versionID = resolvedIDs(titleID, versionID)
	line := append([]any{"device", deviceID, "app", people.AppKind(app), "title", titleID, "version", versionID,
		"reason", string(refusal), "cause", why.why, "fix", why.fix}, attrs...)
	slog.Info("a Play was refused", line...)
	countPlayRefusal(refusal, why, app)
	service.recordFailure("refused", titleID, versionID, refusal, why, inputs)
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
func (service *Service) logEnded(ended endedPlayback, app string, why cause) {
	titleID, versionID := resolvedIDs(ended.TitleID, ended.VersionID)
	reason := Refusal(ended.Reason)
	playbackLog(service.log(), ended.ID, ended.DeviceID, app).Warn("a playback ended mid-film", "title", titleID, "version", versionID,
		"position_ms", ended.PositionMs, "reason", ended.Reason, "cause", why.why, "fix", why.fix)
	countPlaybackEnded(reason, why, app)
	service.recordFailure("ended", titleID, versionID, reason, why, nil)
}
