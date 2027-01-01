// Package playback is one viewing from Play to its end: which version plays
// and why, the playback's stored plan, the link a player fetches it through,
// its reports and its end. It knows no HTTP and runs no media tool.
package playback

import (
	"context"
	"log/slog"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// Refusal is why a playback can't start or has ended, as the contract names
// its reason.
type Refusal string

func (refusal Refusal) Error() string { return string(refusal) }

const (
	NotReady         Refusal = "not-ready"
	CannotPlayYet    Refusal = "cannot-play-yet"
	DeviceCannotPlay Refusal = "device-cannot-play"
	FilmUnreadable   Refusal = "film-unreadable"
	VersionNotFound  Refusal = "version-not-found"
	TrackNotFound    Refusal = "track-not-found"
	TrackUnavailable Refusal = "track-unavailable"
	// RenditionUnavailable refuses an explicit rendition this version or device
	// cannot deliver as asked.
	RenditionUnavailable Refusal = "rendition-unavailable"
	// ServerPictureLimitNotMet refuses where the operator's largest picture size
	// is why nothing of what was asked for can be sent.
	ServerPictureLimitNotMet Refusal = "server-picture-limit-not-met"
	Ended                    Refusal = "playback-ended"
	FilmChanged              Refusal = "film-changed"
	FilmGone                 Refusal = "film-gone"
	Invalid                  Refusal = "invalid-request"
	// MachinesBusy, MachinesTooSlow and CannotConvertNow refuse a Play whose
	// conversion can't start now; ConversionStopped ends a playback whose
	// conversion stopped.
	MachinesBusy      Refusal = "machines-busy"
	MachinesTooSlow   Refusal = "machines-too-slow"
	CannotConvertNow  Refusal = "cannot-convert-now"
	ConversionStopped Refusal = "conversion-stopped"
	// DataCapNotMet refuses a capped Play that would play without its cap.
	DataCapNotMet Refusal = "data-cap-not-met"
	// PictureLimitNotMet refuses a Play that would play without its size limit.
	PictureLimitNotMet Refusal = "picture-limit-not-met"
	// AccountStreamLimit refuses a Play whose account already holds as many live playbacks as the operator allows.
	AccountStreamLimit Refusal = "account-stream-limit"
	// AccessChanged ends a live playback when a profile switch, shared-device
	// idle drop, protection enable, or limit change disallows it.
	AccessChanged Refusal = "access-changed"
	// NotOffered is a name the playback's plan doesn't hold, WaitAgain a wait
	// that will pass: the player asks again, and StreamMoved says a retired
	// stream was replaced by a new active stream on the same playback link.
	NotOffered  Refusal = "not-offered"
	WaitAgain   Refusal = "unavailable"
	StreamMoved Refusal = "stream-moved"
)

const (
	// ReportEvery is how often an app reports while its playback is open.
	ReportEvery = 10 * time.Second
	// Silence is how long a playback lasts without a report.
	Silence = 2 * time.Minute
	// Recheck is how often a running send asks again whether its playback lives.
	Recheck = 5 * time.Second
	// perDevice is how many live playbacks a device holds; another Play ends its
	// least recently reported.
	perDevice    = 8
	databaseWait = 5 * time.Second
	// furthest is past the film's first moment by more than any film lasts: a
	// report of a position beyond it is refused.
	furthest = 48 * time.Hour
	// moveMs is how far a report must be from the playback's last move to move
	// the place, so a paused or idle player's reports never do.
	moveMs = 1000
	// Hold is how long a segment request waits before it is answered to ask
	// again: under Media3's 8 s read timeout and hls.js's 10 s to a first byte.
	Hold = 7 * time.Second
	// StoreFailing is how long a fall-behind the made location caused refuses a
	// Play (transcode.Jobs.StoreFailing). How long a playback waits out that
	// location failing is RecoveryBudget.
	StoreFailing = 20 * time.Second
)

var idShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// Service starts, keeps and ends playbacks.
type Service struct {
	Pool *pgxpool.Pool
	// Look looks at the file of a copy that is about to be played, and says whether
	// it is now recorded as gone. Nil looks at nothing.
	Look func(ctx context.Context, copyID string) bool
	// LookBound is the most one Play waits for all its looks, a second when zero.
	LookBound time.Duration
	// Silence is how long a playback lasts without a report: Silence, unless a
	// check shortens it.
	Silence time.Duration
	// AccountLimit is the most live playbacks one account may hold at once, on any of its profiles and devices; a Play
	// past it is refused. Zero sets no limit.
	AccountLimit int
	// MaxPicture is the largest picture any Play may deliver, whatever it asks.
	// Zero sets no limit. A playback keeps the one in force at its Play.
	MaxPicture spec.Box
	// Making is asked whether a conversion can start, for its segments, and to
	// stop a playback's work. A role that converts nothing has none.
	Making *transcode.Jobs
	// Hold and Recovery are Hold and RecoveryBudget, unless a check shortens them.
	Hold, Recovery time.Duration
	// Log is where the operator reads why a playback converts; slog's default when nil.
	Log *slog.Logger
	// failCh and failOnce are the failure-record writer's queue, started on the
	// first failure this process records. failUnsaved counts every record that
	// may not have been saved: a full queue, a failed insert, or a commit whose
	// outcome is unknown. It is reset whenever a summary line is written.
	failMu      sync.Mutex
	failClosed  bool
	failDone    chan struct{}
	failOnce    sync.Once
	failCh      chan failureRecord
	failUnsaved atomic.Uint64
	// keeping holds the keep-aheads in flight (keepAhead), by playback and stream.
	keeping sync.Map
	// FailureRetry replaces the failure writer's backoff timer: after a failed
	// write it waits for one value from this channel before trying again. Nil
	// uses failureBackoff. FailureWriteWait bounds one write; zero uses
	// failWriteWait.
	FailureRetry     <-chan time.Time
	FailureWriteWait time.Duration
	// WorkerAlive replaces the check for a worker that can deliver a WebVTT
	// link; nil uses transcode.WorkerAlive against Pool.
	WorkerAlive func(context.Context) (bool, error)
	// Prepare names the films locations whose 1080p SDR renditions Play may make on demand when none is whole; empty means none
	// is opted in. It is read from the same config the worker's preparer uses (cfg.Prepared), so an unready rendition
	// asks for exactly the spec the preparer would make and is promoted into the same row; the shared made budget is
	// enforced by the sweep and the background preparer, not at Play.
	Prepare []string
	// PrepareHDR names the films locations whose 10-bit HDR renditions (up to 4K) Play may make on demand when none
	// is whole; empty means none is opted in (cfg.PreparedHDR).
	PrepareHDR []string
	// SubtitlePrepLocations describes declared films locations and their
	// prepareSubtitles policies for opportunistic next-episode preparation.
	// Empty disables next-episode preparation (zero-value default for roles
	// that do not start playbacks).
	SubtitlePrepLocations []collection.Location
	// MadeBudget is the made location's configured storage budget in bytes;
	// when positive, opportunistic next-episode preparation yields while
	// sweeps.store_bytes is at or above this cap.
	MadeBudget int64
	// JoinWait bounds a wait for capacity known to be joining; zero uses
	// joinWait. JoinTicks is the clock that wait polls on; nil uses a ticker at
	// joinPoll.
	JoinWait  time.Duration
	JoinTicks <-chan time.Time

	// nextEp* coordinate the bounded background worker that handles
	// opportunistic next-episode preparation without delaying Play or Report.
	nextEpMu     sync.Mutex
	nextEpClosed bool
	nextEpDone   chan struct{}
	nextEpOnce   sync.Once
	nextEpCh     chan nextEpisodeRequest
	nextEpCtx    context.Context
	nextEpCancel context.CancelFunc
}

func (service *Service) workerAlive(ctx context.Context) (bool, error) {
	if service.WorkerAlive != nil {
		return service.WorkerAlive(ctx)
	}
	return transcode.WorkerAlive(ctx, service.Pool)
}

// liveSQL is the one condition that says a playback is live: it has no end and
// its last report is newer than the silence limit, on the database's clock.
// silenceMs names the query parameter that holds the limit in milliseconds.
func liveSQL(silenceMs int) string {
	return "(ended_at IS NULL AND reported_at > now() - $" + strconv.Itoa(silenceMs) + "::bigint * interval '1 millisecond')"
}

// lockDevice serialises the reports and Plays of one device only: a report's
// refresh of reported_at cannot land between a Play's count and its eviction.
func lockDevice(ctx context.Context, tx pgx.Tx, deviceID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('playbacks of device ' || $1::uuid::text, 0))`, deviceID)
	return err
}

// liveAtSQL is liveSQL against a clock read after lockDevice, not the
// transaction's start: a transaction that waited for the lock judges the
// playback at the time it got the lock. clockMs and silenceMs name its params.
func liveAtSQL(clockMs, silenceMs int) string {
	return "(ended_at IS NULL AND reported_at > $" + strconv.Itoa(clockMs) + "::timestamptz - $" + strconv.Itoa(silenceMs) + "::bigint * interval '1 millisecond')"
}

// silentEndSQL is when a playback that fell silent ended: its last report and the limit.
func silentEndSQL(silenceMs int) string {
	return "reported_at + $" + strconv.Itoa(silenceMs) + "::bigint * interval '1 millisecond'"
}

func (service *Service) silenceMs() int64 {
	return service.Silence.Milliseconds()
}
