package transcode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

// Worker claims jobs and runs ffmpeg for them.
type Worker struct {
	Pool     *pgxpool.Pool
	Sources  *library.Sources
	Segments store.Store
	// SegmentsURI is the name of Segments' location, for an error to name.
	SegmentsURI string
	Hub         *Hub
	Log         *slog.Logger
	Media       func(uri string) (store.Store, error)
	// ChapterLocations names the films locations whose films are to have a picture
	// of each chapter.
	ChapterLocations []string

	// Scratch holds ffmpeg's output until it is uploaded.
	Scratch string
	// Cores is an optional ceiling on what the worker has to give its jobs, in the unit of
	// playback.Spec.Cost: the worker starts from the CPUs it may use, or Cores if that is
	// fewer, and learns what it holds from the jobs it runs (speed.go, capacity_sampler.go).
	// Slots, if set instead, stands for as many cores.
	Cores float64
	Slots int
	// MemoryBudget and ScratchBudget are the bytes of memory and scratch space the worker's transcodes may hold; zero
	// reads them from the machine (budgets.go).
	MemoryBudget, ScratchBudget int64
	budgetOnce                  sync.Once
	memory, scratch             int64
	// GPU is the decode capability discovered at start. Its zero value is the
	// CPU path, so a worker with no usable device behaves as before.
	GPU *GPUDecode
	// Kernel is what the worker reads of the machine's CPU; nil is the kernel's own.
	Kernel Kernel
	// Extracting is whether another tool ran within the window, as capacity sampling asks; nil is mediatool.Extracting.
	Extracting func(window time.Duration) bool
	// Idle is how long a spec may go without a request before its jobs stop.
	Idle time.Duration
	// Lead is how far, in film time, a job may get ahead of the furthest
	// segment a viewer has asked for (default 60 seconds). It then pauses its
	// ffmpeg until requests come within the lead again.
	Lead time.Duration
	// ChunkSegments is how many segments one ffmpeg makes before the next
	// begins (default 4); every worker must use the same, since it decides which
	// encoder run makes a segment. HelpBelow is the encode speed, in film
	// seconds per second, under which a job gets helpers on other workers
	// (default 1.2). See helpers.go.
	ChunkSegments int
	HelpBelow     float64
	// unhelped counts the jobs that said they get no helper, by reason and by the source of the
	// worker's capacity when the job was counted, which a later move of the figure does not change.
	unhelpedMu sync.Mutex
	unhelped   map[unhelpedKey]int
	// NoHelpers stops this worker's jobs from asking for helpers. It does not
	// stop it from running helpers other workers asked for.
	NoHelpers bool
	// Locations is the fingerprint of the films locations the worker declares,
	// kept on its row so that workers that declare different ones are seen.
	Locations string
	// NoSweep keeps everything made: the sweep removes nothing.
	NoSweep bool
	// NoAssetSweep keeps every asset (fonts, pictures, extracted tracks): the sweep removes only segments and rows.
	NoAssetSweep bool
	// Retention is how long a spec's segments stay after its last request.
	Retention time.Duration
	// PreparedKeep is how long a prepared rendition stays after it was made or last selected; zero is 30 days.
	PreparedKeep time.Duration
	// Prepare names the films locations whose 4K versions are prepared ahead as 1080p SDR renditions
	// (prepared.go); none by default.
	Prepare []string
	// PrepareHDR names the films locations whose HDR versions are prepared ahead as 10-bit HDR renditions up to
	// 4K (prepared.go); none by default.
	PrepareHDR []string
	// Budget is the most bytes the transcode store may hold, and 0 is no budget
	// (sweep.go). SweepEvery is the sweep period; zero is a minute.
	Budget     int64
	SweepEvery time.Duration
	// preparing holds the preparer's passes one at a time: the sweep and a subtitle
	// claim both run it, and both write what it remembers between passes.
	preparing sync.Mutex
	// shortOfRoom is the rendition last said to have no room, so that is not said every pass.
	shortOfRoom string
	// copiesNeed is the made.budget that would hold every permanent copy, as the preparer's last pass found.
	copiesNeed int64
	// ID names this worker in transcode_nodes and on the jobs it claims. It
	// defaults to one made from the process ID.
	ID string
	// Lease and Heartbeat default to 10 and 3 seconds. A job waits QueueTimeout
	// (default 6) for a worker; an unfetched Play reservation waits
	// ReserveTimeout (default 30) for its first media request or live report.
	Lease, Heartbeat, QueueTimeout, ReserveTimeout time.Duration
	// RiseGap, CapacityWriteEvery, ReprobeEvery, and ReprobeConfirmEvery are
	// optional test seams for timed capacity rises, row updates, and idle
	// reprobe intervals; zero uses production defaults (30 * lease, 15 s, 1 h, 90 s).
	RiseGap, CapacityWriteEvery, ReprobeEvery, ReprobeConfirmEvery time.Duration
	// Stall is how long ffmpeg may go without finishing a segment before the
	// job fails (default 30 seconds). The lease alone can't tell a hung ffmpeg
	// from a working one, and viewers would wait on it for good.
	Stall time.Duration
	// SubtitleTimeout bounds one subtitle extraction; zero is an hour.
	SubtitleTimeout time.Duration
	// SubtitleStall is how long a text-track extraction may make no progress
	// before it is ended; zero is a minute.
	SubtitleStall time.Duration
	// StorageClasses maps each declared films location name to its storage class
	// ("local", "nas", or "s3"). A NAS location, and one with a read limit, has
	// one background read of a whole film at a time, cluster-wide. NAS is also
	// left alone while viewers play from the server, limit or none.
	StorageClasses map[string]string
	// ReadLimits is how many bytes a second background work may read whole films
	// from a location at; a location not in it has no limit.
	ReadLimits map[string]int64
	// NoEmbeddedPrep and NoBesidePrep are the locations whose prepareSubtitles
	// setting allows no speculative pass over a film, or over the files beside it.
	NoEmbeddedPrep, NoBesidePrep []string
	// Pictures reads the text of a picture subtitle track's cues; nil is Tesseract, which
	// the worker image holds.
	Pictures subtitles.PictureReader
	// LivenessConfig connects the liveness lock (Present). It defaults to the
	// pool's own, which is right except in a test that wants the lock's
	// connection to go through something else.
	LivenessConfig *pgx.ConnConfig
	// KeeperConfig connects the lease keeper (lease_keeper.go), apart from the
	// liveness lock's connection. It defaults to the pool's own.
	KeeperConfig *pgx.ConnConfig
	// InitContext bounds start-up CPU probing and rehearsal (initCapacity).
	// Zero defaults to context.Background().
	InitContext context.Context

	// live is what the worker runs now, for /metrics and the capacity sampler; endedAt is when a job last ended.
	liveMu  sync.Mutex
	live    map[int64]liveJob
	endedAt time.Time
	// probeCache caches invariant per-(source, etag) probe results across chunk restarts.
	probeCache probeCache
	// capacity is what the worker has learned of its own (capacity_sampler.go).
	capacity capacityLearning
	// freed wakes Run when a job ends, which frees cores for the next claim.
	freed chan struct{}
	// faultedAt is when a job of the worker last failed for the worker's own fault, in Unix nanoseconds.
	faultedAt atomic.Int64
	// lockEpoch rises each time the liveness lock ends and is taken again, so a
	// job can say whether its worker held the lock throughout.
	lockEpoch atomic.Int64
	// stallMu guards the stall record: the worker's previous stall of any
	// film, when it last stored a segment, and where each spec's stream has
	// been made, so a stall can be told from the machine's from the film's.
	stallMu    sync.Mutex
	lastStall  time.Time
	lastMadeAt time.Time
	made       map[string]map[int]time.Time

	// idOnce initializes ID; warnedMu guards warnedMismatch so a queued job
	// with a mismatched spec hash is logged once while it stays queued.
	idOnce         sync.Once
	warnedMu       sync.Mutex
	warnedMismatch map[int64]struct{}
	// folder is the worker's own in Scratch, and folderLock its lock, held while the process lives (scratch.go).
	folderMu   sync.Mutex
	folder     string
	folderLock *os.File
	// held ends when the worker's row is found gone, and is nil before the first
	// lock; lock is the liveness lock while it is held, and nil while it is
	// being taken again, when the jobs go on but none is claimed.
	heldMu sync.Mutex
	held   context.Context
	lock   *liveness

	// lockGone is when this worker's looks first found each node's lock gone,
	// and lockLost when this worker's own lock last ended; only the liveness
	// loop reads and writes them (keepRow, lookForTheDead).
	lockGone map[string]time.Time
	lockLost time.Time

	// state is the liveness state (heldMu). Its zero value is locked, so a
	// worker the loop has not touched is judged by its lock alone.
	state liveState

	// leases keeps the lease of every job the worker runs (lease_keeper.go).
	keeperOnce sync.Once
	leases     *leaseKeeper

	// drainOnce/drainCloseOnce manage drainCh, closed when BeginDrain runs.
	drainOnce       sync.Once
	drainCloseOnce  sync.Once
	drainCh         chan struct{}
	draining        atomic.Bool
	runActive       bool
	liveEmpty       chan struct{}
	liveEmptyClosed bool

	// regOnce/regCloseOnce manage regCh, closed once Present has inserted the
	// worker's transcode_nodes row.
	regOnce      sync.Once
	regCloseOnce sync.Once
	regCh        chan struct{}

	// proactiveMu guards cancel functions for running speculative subtitle
	// preparation jobs (priority > 0) so drain or live playback can yield them.
	proactiveMu      sync.Mutex
	proactiveCancels map[string]context.CancelCauseFunc
	proactivePeers   map[string]string
}

func (w *Worker) initRegisteredCh() chan struct{} {
	w.regOnce.Do(func() {
		w.regCh = make(chan struct{})
	})
	return w.regCh
}

// Registered returns a channel that closes once Present has registered this
// worker's row in transcode_nodes with its lock and published capacity.
func (w *Worker) Registered() <-chan struct{} {
	return w.initRegisteredCh()
}

func (w *Worker) markRegistered() {
	ch := w.initRegisteredCh()
	w.regCloseOnce.Do(func() { close(ch) })
}

// withDrainCancel returns a context derived from ctx that cancels with
// errDraining as soon as BeginDrain runs. Once the returned stop function
// returns, BeginDrain can no longer cancel the setup context.
func (w *Worker) withDrainCancel(ctx context.Context) (context.Context, func()) {
	setupCtx, cancel := context.WithCancelCause(ctx)
	if w.isDraining() {
		cancel(errDraining)
		return setupCtx, func() {}
	}
	var mu sync.Mutex
	stopped := false
	done := make(chan struct{})
	drainCh := w.drainChan()
	go func() {
		select {
		case <-drainCh:
			mu.Lock()
			if !stopped {
				cancel(errDraining)
			}
			mu.Unlock()
		case <-setupCtx.Done():
		case <-done:
		}
	}()
	return setupCtx, func() {
		mu.Lock()
		if !stopped {
			stopped = true
			close(done)
		}
		mu.Unlock()
	}
}

// errDraining marks a job stopped because the worker is draining after SIGTERM
// or SIGINT. It wraps errInterrupted so endState records state = 'cancelled'
// (never 'failed') and notifies waiters for seamless handoff to a peer worker.
var errDraining = fmt.Errorf("%w: worker is draining", errInterrupted)

func (w *Worker) initDrainCh() chan struct{} {
	w.drainOnce.Do(func() {
		w.drainCh = make(chan struct{})
	})
	return w.drainCh
}

func (w *Worker) drainChan() <-chan struct{} {
	return w.initDrainCh()
}

func (w *Worker) isDraining() bool {
	return w.draining.Load()
}

func (w *Worker) checkLiveEmptyLocked() {
	if !w.draining.Load() || w.runActive || len(w.live) > 0 || w.liveEmptyClosed {
		return
	}
	if w.liveEmpty == nil {
		w.liveEmpty = make(chan struct{})
	}
	close(w.liveEmpty)
	w.liveEmptyClosed = true
}

func (w *Worker) markRunStarted() {
	w.liveMu.Lock()
	w.runActive = true
	w.liveMu.Unlock()
}

func (w *Worker) markClaimStopped() {
	w.liveMu.Lock()
	w.runActive = false
	w.checkLiveEmptyLocked()
	w.liveMu.Unlock()
}

func (w *Worker) setJobCancel(id int64, cancel context.CancelCauseFunc) {
	w.liveMu.Lock()
	job, ok := w.live[id]
	if ok {
		job.cancel = cancel
		w.live[id] = job
	}
	cancelNow := ok && job.prepare && w.draining.Load()
	w.liveMu.Unlock()
	if cancelNow {
		cancel(errDraining)
	}
}

// BeginDrain stops this worker from claiming new work, cancels all running
// prepare jobs immediately, and marks its transcode_nodes row draining = true
// so admission and autoscaling stop counting it as available capacity while
// active live viewer jobs finish their current segment(s) for handoff.
func (w *Worker) BeginDrain(ctx context.Context) error {
	ch := w.initDrainCh()
	w.draining.Store(true)
	w.drainCloseOnce.Do(func() { close(ch) })
	var cancels []context.CancelCauseFunc
	w.liveMu.Lock()
	for _, job := range w.live {
		if job.prepare && job.cancel != nil {
			cancels = append(cancels, job.cancel)
		}
	}
	w.checkLiveEmptyLocked()
	w.liveMu.Unlock()
	for _, cancel := range cancels {
		cancel(errDraining)
	}
	w.yieldProactive(errDraining)
	if w.Pool == nil {
		return nil
	}
	w.setID()
	_, err := w.Pool.Exec(ctx, "UPDATE transcode_nodes SET draining = true WHERE id = $1", w.ID)
	return err
}

// WaitDrain blocks until no non-prepare live jobs remain (and Run's claim loop
// has stopped, if Run was started) or ctx ends.
func (w *Worker) WaitDrain(ctx context.Context) {
	w.liveMu.Lock()
	w.checkLiveEmptyLocked()
	if w.liveEmptyClosed {
		w.liveMu.Unlock()
		return
	}
	if w.liveEmpty == nil {
		w.liveEmpty = make(chan struct{})
	}
	ch := w.liveEmpty
	w.liveMu.Unlock()
	select {
	case <-ch:
	case <-ctx.Done():
	}
}

// Run claims and runs jobs until ctx ends, then waits for ffmpeg to be gone.
// It claims only while Present holds the liveness lock, and a job runs in a
// context that ends when the lock is lost.
func (w *Worker) Run(ctx context.Context) {
	w.setID()
	w.freed = make(chan struct{}, 1)
	var running sync.WaitGroup
	w.markRunStarted()
	defer running.Wait()
	defer w.markClaimStopped()
	w.clearScratch()
	if !w.NoSweep {
		running.Add(1)
		go func() {
			defer running.Done()
			w.sweepLoop(ctx)
		}()
	}
	running.Add(1)
	go func() {
		defer running.Done()
		w.learnCapacity(ctx)
	}()

	drainCh := w.drainChan()
	wake, unsubscribe := w.Hub.Subscribe(jobHint)
	defer unsubscribe()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		if w.isDraining() {
			return
		}
		jobCtx, held := w.jobContext()
		// A worker whose own fault has just failed a job leaves the next to another worker, which takes it at
		// once; with no other, it takes it itself after the rest, when a fault that passes may have passed.
		if held && time.Since(time.Unix(0, w.faultedAt.Load())) >= faultRest {
			job, ok, err := w.claimIn(ctx, sessionOf(jobCtx))
			if err != nil && ctx.Err() == nil {
				w.Log.Error("claiming a transcode job failed", "error", err)
			}
			if ok {
				job.progress = w.track(job)
				running.Add(1)
				go func() {
					defer running.Done()
					defer w.freeCores()
					defer w.untrack(job.ID)
					w.run(jobCtx, job)
				}()
				continue // There may be more queued.
			}
		}
		select {
		case <-wake:
		case <-w.freed:
		case <-ticker.C:
		case <-drainCh:
			return
		case <-ctx.Done():
			return
		}
	}
}

// faultRest is how long a worker claims nothing after a job of its own failed for the worker's own fault. It is
// well under the queue's wait, so the fresh job of a lone worker is still taken.
const faultRest = 2 * time.Second

// freeCores tells Run that a job has ended.
func (w *Worker) freeCores() {
	select {
	case w.freed <- struct{}{}:
	default:
	}
}

type claimed struct {
	ID    int64
	Hash  string
	Spec  playback.Spec
	Start int
	// Generation is the spec's when the job was made, the only one it writes into (spec_generations).
	Generation int
	// OutputVersion is the plan's output version from the job row; helpers carry it too.
	OutputVersion int
	// Kind is the rendition kind recorded in transcode_jobs.kind.
	Kind string
	// Helper says the job is a helper (helpers.go): it belongs to all the
	// spec's viewers, and its limit follows the furthest of them.
	Helper bool
	// Prepare says the job makes a prepared rendition (prepared.go). It is a helper no viewer bounds: it runs to the
	// film's end at the lowest priority, and gives way to every viewer's job as a helper does.
	Prepare bool
	// Shared says the helper is charged only its share of its cost, as admission counts it.
	Shared bool
	// sharedPair is true when a non-helper viewer job was claimed via the shared-pair branch.
	sharedPair bool
	// handoff records the next segment/layout when a shared chunk finishes so run queues the next helper after marking done.
	handoff *chunkHandoff
	// Admitted is the unchanged-worker capacity baseline carried by a replacement job.
	Admitted *AdmittedBasis
	// lockEpoch is the worker's liveness-lock epoch when the job began, so a
	// stall can tell a worker that held its lock throughout from one that lost
	// it while its job went on.
	lockEpoch int64

	progress *progress    // How fast ffmpeg goes; set by Run.
	uploads  *uploadWatch // Made-store Put activity; set by run.
	lease    *leasedJob   // Keeps the job's lease; set by run.
}

func (c claimed) outputVersion() int {
	if c.OutputVersion > 0 {
		return c.OutputVersion
	}
	return playback.OutputVersion
}

type chunkHandoff struct {
	ready  bool
	next   int
	layout playback.Layout
}

// defaultLease is the lease a job gets unless the worker is told another, and
// the one every liveness timing is written for (livenessTable).
const defaultLease = 10 * time.Second

func (w *Worker) lease() time.Duration     { return orDefault(w.Lease, defaultLease) }
func (w *Worker) heartbeat() time.Duration { return orDefault(w.Heartbeat, liveTiming("heartbeat")) }
func (w *Worker) idle() time.Duration      { return orDefault(w.Idle, defaultIdle) }
func (w *Worker) lead() time.Duration      { return orDefault(w.Lead, defaultLead) }

// defaultLead is 15 segments of 4 seconds. The bound is the furthest segment
// asked for plus the lead, not the playback position, so whatever the player
// asks for is always inside it, and the player's own buffer does not enter. The
// lead only has to cover what a resume takes: the worker's look every
// leadCheck, ffmpeg making the next segment (a re-encode slower than real time
// makes a 4 second one in over 4), and the beat of a viewer that asks one
// segment at a time.
const defaultLead = 60 * time.Second

// leadCheck is how often a job at its limit asks the database whether the
// viewers have moved on. A job well short of its limit does not ask.
const leadCheck = 500 * time.Millisecond

// limitFor is the first segment a job may not store yet: the first that starts
// lead or more of film after segment from. It is the layout's count if the
// film ends sooner.
func limitFor(layout playback.Layout, from int, lead time.Duration) int {
	if from < 0 || from >= layout.Count() {
		return layout.Count() // encode ends a job that starts past the end before it gets here.
	}
	start, _ := layout.Segment(from)
	for n := from + 1; n < layout.Count(); n++ {
		if at, _ := layout.Segment(n); at-start >= int64(lead.Seconds()*ticksPerSecond) {
			return n
		}
	}
	return layout.Count()
}

// furthest is the segment the viewers a job serves asked for last, the furthest
// of them, or the job's start if none did; served says whether any did. A viewer's own segment counts if it
// is one the job has made or is about to (the window ensure joins a job by); a
// viewer far past it has its own job, and one before its start is not served by
// it, so neither holds this job open. free is true if a viewer of the spec has
// asked for no segment at all: an api or stream replica from before the column
// writes none, and the job then runs unbounded, as it did before the bound
// existed, rather than stop for good where no request can move it. A viewer
// that has only fetched a playlist does the same until its first segment.
func (w *Worker) furthest(ctx context.Context, job claimed, next int) (n int, served, free bool, err error) {
	from, to := job.Start, next+catchUpSegments
	if job.Helper {
		// A helper is ahead of the viewers, so none is within its window; the
		// viewers at or before its chunk are its, and so are those a request
		// would join it for (past its chunk, within catchUpSegments of its next
		// segment, DOMAINS 37). The furthest of them bounds it, not its start. A
		// viewer far past that has a job of its own, and the helpers of that
		// one: its lead is not this helper's to fill.
		from, to = 0, max(job.Start+w.chunkSize(), next+catchUpSegments)
	}
	err = w.Pool.QueryRow(ctx, `SELECT
			COALESCE(max(segment) FILTER (WHERE segment >= $3 AND segment < $4), -1),
			COALESCE(bool_or(segment < 0), false)
		FROM transcode_viewers
		WHERE spec_hash = $1 AND NOT stopped AND last_seen_at > now() - make_interval(secs => $2)`,
		job.Hash, w.idle().Seconds(), from, to).Scan(&n, &free)
	if job.Helper {
		return n, n >= 0, free, err
	}
	return max(n, job.Start), n >= 0, free, err
}

// registeredAs is SQL true while the worker's row is in transcode_nodes. Reap
// deletes the row of a worker whose liveness lock is gone, and the worker puts
// it back only once it holds the lock again, so a worker without its row may
// not claim a job, renew a lease or store a segment: the cheap check that
// keeps a reaped worker from extending the grace Reap gave its jobs.
func registeredAs(idExpr string) string {
	return `EXISTS (SELECT 1 FROM transcode_nodes WHERE id = ` + idExpr + `)`
}

// registeredIn is registeredAs for a claim: the row must also be of the session
// the claim was sent in, unless it names none (a worker with no Present), and
// must not be draining.
func registeredIn(idExpr, sessionExpr string) string {
	return `EXISTS (SELECT 1 FROM transcode_nodes WHERE id = ` + idExpr + ` AND NOT draining AND (` + sessionExpr + ` = '' OR session = ` + sessionExpr + `))`
}

// startup is extra lease for a claimed job, which is not heartbeating until
// ffmpeg is running.
const startup = 20 * time.Second

// psiSomeAvg10Limit is the most CPU contention a worker with only a CPU request takes a new job under: PSI's
// "some avg10" is the percentage of the last ten seconds in which at least one task waited for a CPU. A pod with
// no CPU limit shares its node, so pressure above 10 says neighbours hold CPUs its request does not reserve.
const psiSomeAvg10Limit = 10

// admissionGuard says whether a worker whose capacity is only a CPU request may take another job. Its running jobs
// must be at or above real time; where cgroup v2's cpu.pressure can be read, its "some avg10" may not pass the limit.
// shortcut: where PSI is missing the jobs' speeds are the only guard, which cannot see an idle neighbour's load; give
// the worker a CPU limit when the node needs that distinction.
func (w *Worker) admissionGuard() bool {
	if !w.jobsAtRealTime() {
		return false
	}
	if avg10, ok := w.kernel().CPUPressure(); ok {
		return avg10 <= psiSomeAvg10Limit
	}
	return true
}

// jobsAtRealTime says whether every running job with a measured speed makes at least one film-second a second.
// Copies and prepare jobs are not CPU-bound: a slow one must not lock out a transcode claim.
func (w *Worker) jobsAtRealTime() bool {
	w.liveMu.Lock()
	defer w.liveMu.Unlock()
	for _, job := range w.live {
		if job.progress == nil || job.copied || job.prepare || job.audio {
			continue
		}
		if speed, ok := job.progress.speed(); ok && speed < 1 {
			return false
		}
	}
	return true
}

// claimIn claims a job for the session the worker's context is of. The statement
// is sent while the worker holds its row and commits later, and in between the
// worker may have been forgotten, stopped its jobs and put its row back: the job
// would then be taken under a context that is cancelled. It commits only while
// the row is still of the session it was sent in, so it is left for the new one.
func (w *Worker) claimIn(ctx context.Context, session string) (claimed, bool, error) {
	var job claimed
	queue, reserve := orDefault(w.QueueTimeout, queueTimeout), orDefault(w.ReserveTimeout, reserveTimeout)
	// Most looks find nothing queued, and read one indexed row to say so.
	var waiting bool
	if err := w.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM transcode_jobs WHERE state = 'queued' AND NOT reserved AND output_version = $1
		AND kind = ANY($3)
		AND created_at > now() - make_interval(secs => $2))`, playback.OutputVersion, queue.Seconds(), knownJobKinds).Scan(&waiting); err != nil || !waiting {
		return job, false, err
	}
	// A pod with only a request has no reserved CPUs: while they are wanted, leave each queued job for a worker with
	// room, but for the sound of a picture this worker already makes, which Play admitted with it and is not new work.
	_, from := declaredCPU(w.kernel().Allotment())
	held := from == "request" && w.kernel().Bound() == boundNone && !w.admissionGuard()
	nodes, jobs, err := readCapacity(ctx, w.Pool, capQuery{Filter: "true", Queue: queue, Reserve: reserve, Self: w.ID})
	if err != nil {
		return job, false, err
	}
	// Our own row may still advertise a profile that failed since the last
	// refresh. Use what is usable now for our own price, so an ordinary job we
	// will run on the CPU is not claimed at the GPU price (a replacement job
	// carrying an admitted baseline still uses its admitted price on an
	// otherwise-empty unchanged worker).
	w.liveGPUProfiles(nodes)
	// Queued jobs whose stored spec_hash disagrees with Spec.Hash() belong to
	// another build. Exclude them from this worker's claim view so they never
	// block helpers, prepare claims, or valid viewer jobs; admission
	// readCapacity stays conservative so mixed rollouts do not over-admit.
	mismatched := []int64{}
	var mismatchedJobs []capJob
	jobs = slices.DeleteFunc(jobs, func(j capJob) bool {
		if j.Worker == "" && j.HashMismatch {
			mismatched = append(mismatched, j.ID)
			mismatchedJobs = append(mismatchedJobs, j)
			return true
		}
		return false
	})
	w.warnMismatched(mismatchedJobs)
	// What the worker holds is what its rows say, and what it still runs: a job
	// someone cancelled keeps its cores until ffmpeg is gone.
	mine := newLedger(nodes, jobs, func(j capJob) bool { return j.Worker == w.ID })
	if _, registered := mine.free[w.ID]; !registered {
		return job, false, nil
	}
	local, copies, audio, gpuEnc, gpuDec, memory, scratch, live := w.holding()
	mine.used[w.ID] = max(mine.used[w.ID], local)
	mine.free[w.ID] = mine.cores[w.ID] - mine.used[w.ID]
	mine.copies[w.ID] = max(mine.copies[w.ID], copies)
	mine.audio[w.ID] = max(mine.audio[w.ID], audio)
	mine.gpuEnc[w.ID] = max(mine.gpuEnc[w.ID], gpuEnc)
	mine.gpuDec[w.ID] = max(mine.gpuDec[w.ID], gpuDec)
	mine.busy[w.ID] = max(mine.busy[w.ID], live)
	var budgetMemory, budgetScratch int64 // As its row says, which every replica reads.
	var selfNode capNode
	for _, n := range nodes {
		if n.ID == w.ID {
			budgetMemory, budgetScratch, selfNode = n.Memory, n.Scratch, n
		}
	}
	mine.memory[w.ID] = min(mine.memory[w.ID], budgetMemory-memory)
	mine.scratch[w.ID] = min(mine.scratch[w.ID], budgetScratch-scratch)
	// A helper goes to a worker that has no job of its spec, or after a second
	// to one that has only helpers of it, if none took it (a dead helper's
	// replacement, with the other workers busy); never to one running a job of
	// its spec that is not a helper. No room is kept for a viewer who has not asked;
	// one who has goes before any helper. A job of another output version is not
	// here, as if it were not there; one that does not fit is left for a worker
	// that has the cores, and a later one that fits goes first.
	// A prepared rendition waits behind the helpers too: no viewer waits on it. Of the helpers, the one whose
	// viewers have the least film ahead goes first.
	sort.SliceStable(jobs, func(i, j int) bool { return claimsBefore(jobs[i], jobs[j]) })
	// Build a waiver-aware ledger for a replacement job that excludes the
	// asker's own unshared running audio jobs on this worker, matching
	// admission's viewerJobs filter so a quality or audio switch beside the
	// viewer's own audio is not admitted and then stranded at claim (including
	// when the worker is at audioBound).
	// A viewer's picture never waits for a sound beside a picture, which may be running here already.
	mineFor := func(queued capJob) *ledger {
		return waiveOwnAudio(mine, w.ID, jobs, queued, !queued.Audio && !queued.Helper && !queued.Prepare)
	}
	canTakeAudio := mine.audio[w.ID] < audioBound
	ownPicture := func(queued capJob) bool {
		return slices.ContainsFunc(jobs, func(j capJob) bool { return j.Worker == w.ID && besidePicture(j, queued) })
	}
	// Play let a sound in without free cores on any worker, so where its picture's worker cannot hold it (memory,
	// scratch, an audio place), another takes it whatever cores it has free.
	var all *ledger
	stranded := func(queued capJob) bool {
		queued.BesidePicture = true
		found := false
		for _, j := range jobs {
			if j.Worker == "" || !besidePicture(j, queued) {
				continue
			}
			if all == nil {
				all = newLedger(nodes, jobs, func(capJob) bool { return true })
			}
			if all.fits(j.Worker, queued) {
				return false // That picture's worker takes it.
			}
			found = true
		}
		return found
	}
	selfCaps := selfNode.GPUCapabilities()
	encModes := eligibleEncodeModes(selfCaps)
	// Exclude queued jobs that this worker cannot claim (incompatible GPU
	// capabilities or exceeding its GPU encode session budget) from the SQL
	// priority NOT EXISTS checks so CPU-only workers never starve behind queued
	// GPU viewer jobs.
	ineligible := slices.Clone(mismatched)
	for _, q := range jobs {
		if q.Worker != "" {
			continue
		}
		if !selfNode.satisfiesGPU(q) || !mine.gpuRoomFor(w.ID, q) || q.cooledDown(w.ID) || held && !ownPicture(q) {
			ineligible = append(ineligible, q.ID)
		}
	}
	// Each queued job's guard threshold is this worker's rating for its own
	// class, not the claimed job's class; a job inserted after the read falls
	// back to the overall figure, the highest a classed job can be admitted at.
	thresholds := map[string]float64{}
	for _, queued := range jobs {
		if queued.Worker != "" {
			continue
		}
		threshold := selfNode.admits(queued.Class)
		m := mineFor(queued)
		cost := queued.costFor(selfNode)
		if m.waiverApplies(w.ID, queued) {
			threshold = m.emptyLimit(w.ID, queued)
			cost = queued.admittedCostFor(selfNode)
		}
		if cost > 0 && cost < queued.Cost {
			threshold = threshold * queued.Cost / cost
		}
		thresholds[strconv.FormatInt(queued.ID, 10)] = threshold
	}
	thresholdJSON, err := json.Marshal(thresholds)
	if err != nil {
		return job, false, err
	}
	fallbackRating := selfNode.admits("")
	for _, queued := range jobs {
		if queued.Worker != "" || queued.Reserved {
			continue
		}
		// The worker that runs a playback's picture takes its sound whatever cores it has free, as admission did.
		own := ownPicture(queued)
		if held && !own {
			continue
		}
		queued.BesidePicture = own || stranded(queued)
		take, claimedShared := w.claimDecision(mineFor(queued), nodes, jobs, queued)
		if !take {
			continue
		}
		var raw, admittedRaw []byte
		err := w.Pool.QueryRow(ctx, `UPDATE transcode_jobs SET state = 'running', worker = $1,
				lease_expires_at = now() + make_interval(secs => $2)
			WHERE `+registeredIn("$1", "$5::text")+` AND id = $3 AND state = 'queued' AND NOT reserved AND kind = ANY($11) AND created_at > now() - make_interval(secs => $4)
				AND (NOT helper OR (NOT EXISTS (SELECT 1 FROM transcode_jobs v WHERE v.spec_hash = transcode_jobs.spec_hash AND v.worker = $1 AND v.state = 'running' AND NOT v.helper)
					AND (created_at < now() - make_interval(secs => 1)
						OR NOT EXISTS (SELECT 1 FROM transcode_jobs o WHERE o.spec_hash = transcode_jobs.spec_hash AND o.worker = $1 AND o.state = 'running'))))
				-- A helper waits while a claimable viewer's job is queued that this worker could take: the viewer who has asked goes first,
				-- whatever this worker read earlier. Reserved rows are already protected on the capacity ledger in mayClaim, so they do not
				-- delay a live playback's helper on a worker that has room for both.
				-- Queued audio jobs do not hold back muxed helpers when this worker is already at audioBound.
				-- Queued jobs whose GPU encode/entrypoint/RC/VPP requirements this worker does not meet never hold it back.
				AND (NOT helper OR NOT EXISTS (SELECT 1 FROM transcode_jobs q WHERE NOT q.helper AND NOT q.reserved AND q.state = 'queued' AND q.output_version = transcode_jobs.output_version
					AND q.kind = ANY($11) AND (q.kind <> 'audio' OR $13) AND NOT q.id = ANY($12)
					AND (COALESCE(q.spec->>'Encoder', '') = ''
						OR ((COALESCE(q.spec->>'Encoder', '') || ':' || COALESCE(NULLIF(q.spec->>'EncodeEntrypoint', ''), 'full') || ':' || COALESCE(NULLIF(q.spec->>'EncodeRC', ''), 'vbr')) = ANY($14)
							AND (NOT COALESCE((q.spec->>'GPUVPPScale')::boolean, false) OR $15)
							AND (NOT COALESCE((q.spec->>'GPUToneMap')::boolean, false) OR $16)))
					AND q.created_at > now() - make_interval(secs => $4)
					AND (q.cost IS NULL OR q.cost <= COALESCE(($6::jsonb ->> q.id::text)::float8, $10)
						OR (COALESCE(q.spec->>'Copy', 'false') <> 'true' AND COALESCE(q.spec->>'Recode', '') = '' AND q.cost * $7 <= COALESCE(($6::jsonb ->> q.id::text)::float8, $10)))
					AND q.memory <= $8 AND q.scratch <= $9))
				-- An independent audio job waits while a claimable muxed viewer job is queued so audio never delays video startup.
				AND (kind <> 'audio' OR NOT EXISTS (SELECT 1 FROM transcode_jobs q WHERE NOT q.helper AND NOT q.reserved AND q.state = 'queued' AND q.output_version = transcode_jobs.output_version
					AND q.kind = 'muxed' AND NOT q.id = ANY($12)
					AND (COALESCE(q.spec->>'Encoder', '') = ''
						OR ((COALESCE(q.spec->>'Encoder', '') || ':' || COALESCE(NULLIF(q.spec->>'EncodeEntrypoint', ''), 'full') || ':' || COALESCE(NULLIF(q.spec->>'EncodeRC', ''), 'vbr')) = ANY($14)
							AND (NOT COALESCE((q.spec->>'GPUVPPScale')::boolean, false) OR $15)
							AND (NOT COALESCE((q.spec->>'GPUToneMap')::boolean, false) OR $16)))
					AND q.created_at > now() - make_interval(secs => $4)
					AND (q.cost IS NULL OR q.cost <= COALESCE(($6::jsonb ->> q.id::text)::float8, $10)
						OR (COALESCE(q.spec->>'Copy', 'false') <> 'true' AND COALESCE(q.spec->>'Recode', '') = '' AND q.cost * $7 <= COALESCE(($6::jsonb ->> q.id::text)::float8, $10)))
					AND q.memory <= $8 AND q.scratch <= $9))
				-- A prepare job runs only on an idle worker and waits behind queued helpers and chapter pictures too.
				AND (NOT prepare OR (NOT EXISTS (SELECT 1 FROM subtitle_jobs c WHERE c.kind = 'chapters' AND c.state = 'queued')
					AND NOT EXISTS (SELECT 1 FROM transcode_jobs o WHERE o.worker = $1 AND o.state = 'running' AND o.lease_expires_at > now())
					AND NOT EXISTS (SELECT 1 FROM transcode_jobs q WHERE q.helper AND NOT q.prepare AND q.state = 'queued' AND q.output_version = transcode_jobs.output_version
						AND q.kind = ANY($11) AND NOT q.id = ANY($12)
						AND (COALESCE(q.spec->>'Encoder', '') = ''
							OR ((COALESCE(q.spec->>'Encoder', '') || ':' || COALESCE(NULLIF(q.spec->>'EncodeEntrypoint', ''), 'full') || ':' || COALESCE(NULLIF(q.spec->>'EncodeRC', ''), 'vbr')) = ANY($14)
								AND (NOT COALESCE((q.spec->>'GPUVPPScale')::boolean, false) OR $15)
								AND (NOT COALESCE((q.spec->>'GPUToneMap')::boolean, false) OR $16)))
						AND q.created_at > now() - make_interval(secs => $4)
						AND (q.cost IS NULL OR q.cost <= COALESCE(($6::jsonb ->> q.id::text)::float8, $10) OR q.cost * $7 <= COALESCE(($6::jsonb ->> q.id::text)::float8, $10))
						AND q.memory <= $8 AND q.scratch <= $9)))
			RETURNING id, spec_hash, spec, start_segment, helper, generation, output_version, prepare, admitted, kind`, w.ID, (w.lease()+startup).Seconds(), queued.ID, queue.Seconds(), session, string(thresholdJSON), shareFraction,
			budgetMemory, budgetScratch, fallbackRating, knownJobKinds, ineligible, canTakeAudio, encModes, selfCaps.VPPScale, selfCaps.VPPToneMap).
			Scan(&job.ID, &job.Hash, &raw, &job.Start, &job.Helper, &job.Generation, &job.OutputVersion, &job.Prepare, &admittedRaw, &job.Kind)
		if errors.Is(err, pgx.ErrNoRows) {
			continue // Another worker took it first.
		}
		if err != nil {
			return job, false, err
		}
		job.Shared = queued.Share && job.Helper
		job.sharedPair = !job.Helper && (claimedShared || queued.Shared)
		job.Admitted = unmarshalAdmittedBasis(admittedRaw)
		if err := json.Unmarshal(raw, &job.Spec); err != nil {
			// No worker could run it, and its lease would only lapse: end it here, and go on to the next.
			w.failUndecodable(ctx, job.ID, err)
			job = claimed{}
			continue
		}
		if !knownJobKind(job.Kind) || job.Kind != jobKindOf(job.Spec) || job.Spec.Hash() != job.Hash {
			w.releaseUnknown(ctx, job.ID, job.OutputVersion, job.Kind, job.Hash, job.Spec.Hash())
			job = claimed{}
			continue
		}
		if queued.Audio && queued.Replaces != "" {
			// Cancel any unshared running audio job owned by the replaced
			// playback on this worker so claiming its replacement does not
			// exceed audioBound. Non-replacement in-session audio jobs are
			// never cancelled so concurrent two-audio overlap works cleanly.
			if _, err := w.Pool.Exec(ctx, `UPDATE transcode_jobs SET state = 'cancelled', error = 'replaced', ended_at = now()
				WHERE state = 'running' AND kind = 'audio' AND worker = $1 AND id <> $2 AND owner = $3
					AND NOT EXISTS (SELECT 1 FROM transcode_viewers v
						WHERE v.spec_hash = transcode_jobs.spec_hash AND NOT v.stopped
							AND v.last_seen_at > now() - make_interval(secs => $4)
							AND v.play_session_id <> $3 AND v.play_session_id <> $5)`,
				w.ID, job.ID, queued.Replaces, defaultIdle.Seconds(), queued.Owner); err != nil {
				w.Log.Warn("stopping replaced audio job at claim failed", "job", job.ID, "replaces", queued.Replaces, "error", err)
			}
		}
		return job, true, nil
	}
	return job, false, nil
}

// doubtedOnAny reports whether a rehearsal or unproven-start hold speaks
// against job on any worker in nodes.
func doubtedOnAny(nodes []capNode, job capJob) bool {
	return slices.ContainsFunc(nodes, func(n capNode) bool {
		return n.tooSlowAt(job, !job.Helper) || (!job.Copy && n.Classes[unconfirmedKey] > 0)
	})
}

// waiveOwnAudio returns l with running independent audio jobs belonging solely
// to queued's viewer or replaced playback removed from workerID's usage and
// audio count, matching admission's viewerJobs filter. For a viewer's picture it
// also removes the cores of every sound that is beside a picture, anyone's: Play
// let that sound in without cores, so it keeps no picture from starting.
func waiveOwnAudio(l *ledger, workerID string, jobs []capJob, queued capJob, includeAll bool) *ledger {
	if l == nil || (!includeAll && !queued.Audio && queued.Admitted == nil) {
		return l
	}
	ownAudioCount := 0
	var ownAudioCores float64
	picture := !queued.Audio && !queued.Helper && !queued.Prepare
	for _, j := range jobs {
		letIn := picture && slices.ContainsFunc(jobs, func(p capJob) bool { return besidePicture(p, j) })
		if j.Worker == workerID && (sameViewerAudio(j, queued) || letIn) {
			ownAudioCount++
			ownAudioCores += l.realNeed(workerID, j)
		}
	}
	if ownAudioCount == 0 {
		return l
	}
	adjusted := *l
	adjusted.used = make(map[string]float64, len(l.used))
	adjusted.free = make(map[string]float64, len(l.free))
	for id, v := range l.used {
		adjusted.used[id] = v
	}
	for id, v := range l.free {
		adjusted.free[id] = v
	}
	adjusted.used[workerID] = max(0, adjusted.used[workerID]-ownAudioCores)
	adjusted.free[workerID] = adjusted.cores[workerID] - adjusted.used[workerID]
	if queued.Audio {
		adjusted.audio = make(map[string]int, len(l.audio))
		for id, v := range l.audio {
			adjusted.audio[id] = v
		}
		adjusted.audio[workerID] = max(0, adjusted.audio[workerID]-ownAudioCount)
	}
	return &adjusted
}

// reservedProtects reports whether queued must respect the queued reservation j.
// Helpers yield to every reservation; viewer jobs yield to earlier reservations,
// and in the cautious pass also to newer reservations that any worker doubts so
// an older small job cannot claim the healthy worker out from under them.
func reservedProtects(nodes []capNode, queued, j capJob, withDoubted bool) bool {
	// A picture waits for nothing reserved for its own sound. A sound waits for its picture's reservation whichever
	// came first, though for its memory and scratch and not its cores (reservedLedger).
	return j.Worker == "" && j.Reserved && !besidePicture(queued, j) &&
		(queued.Helper || j.ID < queued.ID || besidePicture(j, queued) || (withDoubted && doubtedOnAny(nodes, j)))
}

// reservedLedger places queued reservations that take precedence over queued on
// the cluster ledger so claiming queued cannot steal room a reserved Play
// depends on. Nil when none exists.
func (w *Worker) reservedLedger(nodes []capNode, jobs []capJob, queued capJob, withDoubted bool) *ledger {
	protects := func(j capJob) bool { return reservedProtects(nodes, queued, j, withDoubted) }
	if !slices.ContainsFunc(jobs, protects) {
		return nil
	}
	jobs = slices.Clone(jobs)
	for i := range jobs {
		jobs[i].noCores = jobs[i].Worker == "" && besidePicture(jobs[i], queued)
	}
	l := newLedger(nodes, jobs, func(j capJob) bool { return j.Kept || !j.Helper })
	l.placeQueued(jobs, protects)
	return l
}

// claimOthers holds the running jobs that count against another worker when
// checking whether a queued viewer job can share a pair: the play's own helpers
// are excluded (a seek's new job has them beside it).
func (w *Worker) claimOthers(nodes []capNode, jobs []capJob, queued capJob, withReserved, withDoubted bool) *ledger {
	others := newLedger(nodes, jobs, func(j capJob) bool { return !(j.Helper && j.Spec == queued.Spec) })
	if withReserved {
		others.placeQueued(jobs, func(j capJob) bool { return reservedProtects(nodes, queued, j, withDoubted) })
	}
	return others
}

// mayClaim says whether this worker takes the queued job. A helper goes where its cost, or its share of it when its play
// runs on more than one worker, is free. A viewer's job goes to a worker that holds it alone; and only where none has
// room to, to one that asks for helpers and has its share free beside a second worker with the same for the helpers.
// A worker that cannot hold a job never takes it from one that can, whichever looks first. What rehearsals and unproven
// starts say against a job comes first (cautiousClaim).
func (w *Worker) mayClaim(mine *ledger, nodes []capNode, jobs []capJob, queued capJob) bool {
	take, _ := w.claimDecision(mine, nodes, jobs, queued)
	return take
}

func (w *Worker) claimDecision(mine *ledger, nodes []capNode, jobs []capJob, queued capJob) (take, shared bool) {
	if queued.cooledDown(w.ID) {
		return false, false
	}
	if queued.Prepare {
		if !mine.fits(w.ID, queued) {
			return false, false
		}
		// A prepare job runs only on an idle worker: if placing queued viewer
		// jobs (reserved included) or helpers uses this worker, leave it for them.
		others := newLedger(nodes, jobs, func(capJob) bool { return true })
		others.placeQueued(jobs, func(j capJob) bool { return !j.Prepare })
		return others.fits(w.ID, queued), false
	}
	if take, shared, held := w.cautiousClaim(mine, nodes, jobs, queued); held {
		return take, shared
	}
	// No worker or pair has room without that doubt: the figures alone say who has, so no admitted job is stranded.
	reserved := w.reservedLedger(nodes, jobs, queued, false)
	if reserved != nil {
		reserved = waiveOwnAudio(reserved, w.ID, jobs, queued, true)
	}
	if mine.fits(w.ID, queued) && (reserved == nil || reserved.fits(w.ID, queued)) {
		return true, false
	}
	if queued.Helper || !queued.shareable() || w.NoHelpers {
		return false, false
	}
	share, helper := sharedPair(queued)
	if !mine.fits(w.ID, share) || (reserved != nil && !reserved.fits(w.ID, share)) {
		return false, false
	}
	others := w.claimOthers(nodes, jobs, queued, reserved != nil, false)
	if slices.ContainsFunc(nodes, func(n capNode) bool { return n.ID != w.ID && others.fits(n.ID, queued) }) {
		return false, false // That worker holds the job alone.
	}
	return slices.ContainsFunc(nodes, func(n capNode) bool { return n.ID != w.ID && others.fits(n.ID, helper) }), true
}

// cautiousClaim is mayClaim with what rehearsals and unproven starts say counted: held, a worker or a pair of workers
// still has room for the job; take, this worker is the one; shared, whether it claimed a viewer job as a shared pair.
// Each worker is read as it reads itself, with every job it runs, so held leaves no job to a worker that will not take
// it, and with nothing doubted take is as mayClaim's own.
func (w *Worker) cautiousClaim(mine *ledger, nodes []capNode, jobs []capJob, queued capJob) (take, shared, held bool) {
	cautious := func(l *ledger) *ledger {
		c := *l
		c.cautious = true
		// Match Play's judgeAt for viewer jobs so a worker too slow for
		// one_worker under restart pricing never claims start=0 solo.
		c.rehearseRestart = !queued.Helper
		return &c
	}
	own := cautious(mine)
	all := cautious(newLedger(nodes, jobs, func(capJob) bool { return true }))
	reserved := w.reservedLedger(nodes, jobs, queued, true)
	others := w.claimOthers(nodes, jobs, queued, reserved != nil, true)
	if reserved != nil {
		reserved = cautious(waiveOwnAudio(reserved, w.ID, jobs, queued, true))
	}
	others = cautious(others)
	room := func(id string, job capJob) bool {
		l := all
		if id == w.ID {
			l = own
		}
		return l.fits(id, job) && (reserved == nil || reserved.fits(id, job))
	}
	alone := func(id string) bool {
		// The worker making the spec's own job never claims its helper.
		barred := queued.Helper && slices.ContainsFunc(jobs, func(j capJob) bool {
			return j.Worker == id && !j.Helper && j.Spec == queued.Spec
		})
		return !barred && room(id, queued)
	}
	if alone(w.ID) {
		return true, false, true
	}
	held = slices.ContainsFunc(nodes, func(n capNode) bool { return alone(n.ID) })
	if queued.Helper || !queued.shareable() {
		return false, false, held
	}
	share, helper := sharedPair(queued)
	partnered := func(host string) bool {
		return slices.ContainsFunc(nodes, func(n capNode) bool { return n.ID != host && others.fits(n.ID, helper) })
	}
	held = held || hasPair(nodes, func(n capNode) bool { return room(n.ID, share) }, func(n capNode) bool { return others.fits(n.ID, helper) })
	// A host yields to a worker that holds the job alone beside the play's own helpers, as mayClaim does.
	yields := slices.ContainsFunc(nodes, func(n capNode) bool { return n.ID != w.ID && others.fits(n.ID, queued) })
	return !w.NoHelpers && !yields && room(w.ID, share) && partnered(w.ID), true, held
}

// warnMismatched logs each newly observed queued job whose spec hash disagrees
// with Spec.Hash() once while it remains queued, pruning IDs that have left.
func (w *Worker) warnMismatched(mismatched []capJob) {
	w.warnedMu.Lock()
	defer w.warnedMu.Unlock()
	if len(mismatched) == 0 {
		clear(w.warnedMismatch)
		return
	}
	log := w.logger()
	keep := make(map[int64]struct{}, len(mismatched))
	for _, j := range mismatched {
		keep[j.ID] = struct{}{}
		if _, seen := w.warnedMismatch[j.ID]; !seen {
			log.Warn("skipping queued transcode job whose spec hash does not match",
				"job", j.ID, "spec", j.Spec, "job_output_version", j.OutputVersion,
				"worker_output_version", playback.OutputVersion, "reason", "spec_hash mismatch")
		}
	}
	w.warnedMismatch = keep
}

// releaseUnknown returns a job this worker cannot understand (unknown kind or
// mismatched spec hash) to the queue without failing it or recording an error.
func (w *Worker) releaseUnknown(ctx context.Context, id int64, jobVersion int, kind, stored, computed string) {
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	log := w.logger()
	log.Warn("releasing a claimed transcode job this worker does not understand",
		"job", id, "kind", kind, "stored_hash", stored, "computed_hash", computed,
		"job_output_version", jobVersion, "worker_output_version", playback.OutputVersion)
	if _, err := w.Pool.Exec(finish, `UPDATE transcode_jobs SET state = 'queued', worker = NULL, lease_expires_at = NULL
		WHERE id = $1 AND state = 'running' AND worker = $2`, id, w.ID); err != nil {
		log.Error("releasing an unsupported transcode job failed", "job", id, "error", err)
	}
}

// failUndecodable ends the job this worker has just claimed, whose spec it cannot read.
func (w *Worker) failUndecodable(ctx context.Context, id int64, cause error) {
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	reason := "the job's spec could not be decoded: " + cause.Error()
	w.Log.Error("a claimed transcode job's spec could not be decoded", "job", id, "error", cause)
	if _, err := w.Pool.Exec(finish, `UPDATE transcode_jobs SET state = 'failed', error = $2, ended_at = now()
		WHERE id = $1 AND state = 'running' AND worker = $3`, id, reason, w.ID); err != nil {
		w.Log.Error("recording the end of a transcode job failed", "job", id, "error", err)
	}
}

// run runs one job and records how it ended. A job someone else already
// cancelled or replaced keeps that state.
func (w *Worker) run(ctx context.Context, job claimed) {
	log := w.Log.With("job", job.ID, "worker", w.ID, "spec", job.Hash, "item", job.Spec.Item, "source", job.Spec.Source, "start", job.Start)
	log.Info("transcode started", "state", "active", "copy", job.Spec.Copy, "helper", job.Helper, "prepare", job.Prepare, "output_version", job.outputVersion())
	// A helper cancelled for a new viewer (preemptHelper) renews at once, so it
	// gives its cores back now rather than at its next heartbeat. The first
	// renewal is at once too, for a cancel that came before the job listened (a
	// helper is often the newest job, cancelled as it starts).
	var preempted <-chan struct{}
	if job.Helper {
		wake, unsubscribe := w.Hub.Subscribe(preemptHint)
		defer unsubscribe()
		preempted = wake
	}
	// From here the keeper cancels ctx when the job is no longer to be run, and
	// the job's every stage, a fetch or a call that hangs included, ends with it.
	job.lockEpoch = w.lockEpoch.Load()
	job.uploads = newUploadWatch()
	job.handoff = &chunkHandoff{}
	jobCtx, cancelJob := context.WithCancelCause(ctx)
	defer cancelJob(nil)
	w.setJobCancel(job.ID, cancelJob)
	if job.Prepare {
		go w.yieldCopy(jobCtx, cancelJob, job.Spec.Source)
	}
	ctx, job.lease = w.keepJobLease(jobCtx, job, preempted)
	ctx = withTurn(ctx, job.lease)
	defer job.lease.stop()
	began := time.Now()
	jobsStarted.Inc()
	err := w.encode(ctx, job, log)
	// Read before cause: the keeper may have cancelled ctx on seeing the row cancelled.
	left := errors.Is(err, errHelperLeft)
	var stalled *stallFault
	starved := (job.Prepare || job.Spec.Prepared) && errors.As(err, &stalled)
	err = cause(ctx, err)
	if errors.Is(err, errNoViewer) {
		// Nobody watches: the slot is given back and the job is no failure.
		w.cancelUnwanted(ctx, job)
		err = nil
	}
	// Only this error says the index is wrong; a cancelled or failed run says
	// nothing of it. The next PlaybackInfo re-encodes the film.
	if errors.Is(err, errWrongIndex) && ctx.Err() == nil && job.Spec.Recode == "" {
		if dropped, dropErr := w.Sources.DropKeyframes(ctx, job.Spec.Source, job.Spec.ETag); dropErr != nil {
			log.Error("dropping the wrong keyframe index failed", "source", job.Spec.Source, "error", dropErr)
		} else if !dropped {
			log.Warn("the keyframe index was wrong, but the file changed during the job; its new index stays", "source", job.Spec.Source, "error", err)
		} else {
			log.Error("the film's keyframe index is wrong; it is re-encoded from now on", "source", job.Spec.Source, "error", err)
		}
	}
	state, reason, fault, again := "done", "", "", false
	result := ""
	switch {
	case left:
		// Its row was written cancelled before its ffmpeg was ended, and what it stored stays.
		state, result = "cancelled", resultHelperLeft
		if job.Prepare {
			preparedOutcomes.WithLabelValues("preempted").Inc()
		}
		log.Info("transcode ended", "reason", resultHelperLeft, "elapsed", time.Since(began).Round(time.Millisecond))
	case starved:
		// A prepared rendition runs at the lowest priority, so the viewers' jobs beside it may take every core it
		// had: a stall is no evidence of the film or the machine. What it stored stays, and the next pass goes on.
		state, reason, result = "cancelled", "the viewers' jobs beside it took its cores", "interrupted"
		if job.Prepare {
			preparedOutcomes.WithLabelValues("preempted").Inc()
		}
		log.Info("transcode interrupted", "reason", reason)
	case err == nil:
		result = "done"
		log.Info("transcode ended", "elapsed", time.Since(began).Round(time.Millisecond))
		if job.Prepare {
			log.Info("a prepare job reached the film's end; Play selects its rendition in place of a re-encode while it is kept")
		}
	default:
		// A job cut short is cancelled, not failed: viewers restart it, and the spec isn't refused.
		if state, reason = endState(ctx, err); state == "cancelled" {
			result = "interrupted"
			if job.Prepare && (errors.Is(err, errDraining) || errors.Is(err, errViewerPlaysCopy) || errors.Is(err, errScanReadsCopy) || errors.Is(err, errViewerReadsCopy)) {
				preparedOutcomes.WithLabelValues("preempted").Inc()
			}
			log.Info("transcode interrupted", "reason", reason)
		} else {
			result = "failed"
			fault, again = whose(err, w.Scratch)
			// A film's own failure is counted against its revision, for a copy and
			// a re-encode alike; a helper's stays the spec's, as it is no viewer's
			// own job.
			if fault == faultFilm && (job.Helper || job.Spec.AudioOnly || job.Kind == jobKindAudio) {
				fault = ""
			}
			if fault == faultWorker {
				w.faultedAt.Store(time.Now().UnixNano())
			}
			w.logFailure(log, err, fault, again)
		}
	}
	// A fresh context: ctx may be why we stopped.
	finish, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	slow := ""
	var storedErr *storeError
	if (errors.As(err, &storedErr) && storedErr.uri == w.SegmentsURI) || job.uploads.isStoreSlow(job.progress) {
		slow = "store"
	} else if state == "failed" {
		slow = "machine"
		if job.progress != nil && job.progress.waitingOnFilm() {
			slow = "film"
		}
	}
	jobsEnded.WithLabelValues(result, jobEndCause(ctx, err, result, fault, slow, starved)).Inc()
	// The end of a job is a sign of life: a worker that was stopped past the lease and ends its job is seen in the
	// same statement, so no viewer's question finds the job's row ended and its worker not counted.
	tag, recorded := w.Pool.Exec(finish, `WITH seen AS (UPDATE transcode_nodes SET seen_at = now() WHERE $4 = id)
		UPDATE transcode_jobs SET state = $2, error = NULLIF($3, ''), ended_at = now(), again = $5, fault = NULLIF($6, ''),
			slow_cause = CASE WHEN $7 <> '' THEN $7 ELSE slow_cause END
		WHERE id = $1 AND state = 'running' AND worker = $4`, job.ID, state, reason, w.ID, again, fault, slow)
	if recorded != nil {
		log.Error("recording the end of a transcode job failed", "error", recorded)
	}
	// An on-demand prepared job promotes only after its successful completion is recorded: failed, cancelled or
	// still-running work never makes a rendition selectable, while the union of completed runs may finish it.
	if err == nil && state == "done" && tag.RowsAffected() > 0 && job.Spec.Prepared && !job.Prepare {
		segments := playback.EncodedLayout(job.Spec.LengthMs * (ticksPerSecond / 1000)).Count()
		if promoteErr := promotePrepared(finish, w.Pool, job, segments); promoteErr != nil {
			log.Warn("promoting a rendition made during playback failed; the preparer finishes it on a later pass", "error", promoteErr)
		}
	}
	// A copy or re-encode that fails for the film's own reason is counted against
	// this version of the film, and refused at Play from FilmAttempts. Any other
	// failure is never the film's.
	if fault == faultFilm && !job.Spec.AudioOnly && job.Kind != jobKindAudio {
		if err := rememberCopyFailure(finish, w.Pool, job, reason); err != nil {
			log.Error("remembering a film's failure failed", "error", err)
		}
	}
	Notify(finish, w.Pool, segmentHint(job.Hash)) // Waiters should see the new state now.
	// A failed on-demand prepared job counts toward its rendition's attempts just as a background prepare job does,
	// so repeated viewer failures stop the preparer retrying a film its file has not changed. Cancelled and stalled
	// work never reaches this branch, and neither does a job that could not read its film.
	if state == "failed" && (job.Prepare || job.Spec.Prepared) && !w.filmUnread(ctx, time.Now().Add(10*time.Second), job.Spec.Item, job.Spec.Source, job.Spec.ETag, err) {
		counting, counted := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer counted()
		w.preparationFailed(counting, job, reason, log)
	}
	// On a shared pair's chunk finish, release local tracking and queue the next
	// chunk on its own bounded context so slow store checks or lock contention
	// never starve promotePrepared/Notify(segmentHint), and this worker's own
	// jobHint wakeup sees its cores free immediately.
	if err == nil && state == "done" && tag.RowsAffected() > 0 && job.handoff.ready && !w.NoHelpers && !w.isDraining() && jobCtx.Err() == nil {
		w.untrack(job.ID)
		handoffCtx, cancelHandoff := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancelHandoff()
		if _, _, _, hErr := w.startHelperFrom(handoffCtx, job, job.handoff.next, job.handoff.next/w.chunkSize(), job.handoff.layout); hErr != nil && handoffCtx.Err() == nil {
			log.Warn("starting the next shared helper chunk failed", "next", job.handoff.next, "error", hErr)
		}
	}
}

// fetchImageFile copies the PGS file, or the .idx and .sub of a VobSub pair,
// out of the media store into dir, each at the version it was listed at where
// that is known, and gives the path ffmpeg opens. The pair keeps one name, which
// is how ffmpeg finds the .sub beside the .idx.
func fetchImageFile(ctx context.Context, films store.Store, uri, dir string, track playback.Stream) (string, error) {
	type wanted struct{ key, version string }
	files := map[string]wanted{filepath.Join(dir, "track.sup"): {track.Path, track.FileETag}}
	input := filepath.Join(dir, "track.sup")
	if track.SubPath != "" {
		input = filepath.Join(dir, "track.idx")
		files = map[string]wanted{input: {track.Path, track.FileETag}, filepath.Join(dir, "track.sub"): {track.SubPath, track.SubETag}}
	}
	for local, file := range files {
		body, _, err := films.Open(ctx, file.key, 0, file.version)
		if err != nil {
			return "", &library.BesideReadError{Path: file.key, Version: file.version, Err: fromStore(uri, err)}
		}
		err = writeFile(local, turning(ctx, storeBody{uri, body}))
		body.Close()
		if err != nil {
			return "", &library.BesideReadError{Path: file.key, Version: file.version, Err: err}
		}
	}
	return input, nil
}

// checkImageFile reads the copied image track on its own before the burn, so a
// file ffmpeg refuses, or holds no picture at all (a .sub of noise reads as
// nothing and would stall the burn), is found out at once. Such a file is
// hidden from the film until it changes, as an unreadable text file is
// (library.MarkUnreadable). Only ffprobe's own answer counts: it exited with
// an error status, or read the file and found no packets. A probe that was
// killed by a signal, timed out or could not start says nothing about the file,
// so the burn goes on and ffmpeg judges it.
func (w *Worker) checkImageFile(ctx context.Context, job claimed, source media.Source, track playback.Stream, log *slog.Logger) error {
	probed, stopProbe := context.WithTimeout(ctx, 10*time.Second)
	defer stopProbe()
	defer w.turnWhile(ctx)() // The probe is bounded by its own timeout; a long one is no stall.
	// The file is whatever somebody put beside the film, so this gate before the
	// burn keeps ffprobe from every format that names other files.
	out, err := ffprobe(probed, append(mediatool.Confined(track.File, mediatool.ImageSubtitleFormats),
		"-count_packets", "-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", track.File)...)
	var exited *exec.ExitError
	switch {
	case err == nil:
		if packets, _ := strconv.Atoi(strings.TrimSpace(string(out))); packets != 0 {
			return nil
		}
		err = errors.New("it holds no subtitle packets")
	case errors.As(err, &exited) && exited.ExitCode() > 0 && probed.Err() == nil:
	default:
		return nil
	}
	log.Warn("subtitle file not listed: it can't be read", "file", track.Path, "error", err)
	// Not the job's context, which ends with the job.
	marked, stopMark := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stopMark()
	if markErr := library.MarkUnreadable(marked, w.Pool, source, *job.Spec.Subtitle, track.Fingerprint); markErr != nil {
		err = errors.Join(err, markErr)
	}
	return err
}

func writeFile(path string, body io.Reader) error {
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := io.Copy(file, body); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

// errInterrupted marks a job that stopped before its work was done, because
// the worker was going away or no longer owned the job.
var errInterrupted = errors.New("interrupted")

// errHelperLeft is how a helper's run ends when no viewer is left for it. It is no failure and no
// interruption, so it is counted under a reason of its own.
var errHelperLeft = errors.New("the helper's viewers have left it behind")

// errWaiting says a finished segment could not be stored because Postgres is
// away. The job is not over: the segment is kept and tried again.
var errWaiting = errors.New("waiting for Postgres")

// encode runs ffmpeg and uploads segments as they finish. It returns nil when
// the job is over for a good reason: the file ended, it caught up with stored
// segments, or it was stopped because nobody needs it. No ffmpeg outlives it.
func (w *Worker) encode(ctx context.Context, job claimed, log *slog.Logger) (ended error) {
	if w.isDraining() {
		return errDraining
	}
	if job.Kind == jobKindAudio || job.Spec.AudioOnly {
		return w.encodeAudio(ctx, job, log)
	}
	setupCtx, stopSetup := w.withDrainCancel(ctx)
	defer stopSetup()
	defer func() {
		if errors.Is(context.Cause(setupCtx), errDraining) {
			ended = errDraining
		}
	}()
	source, found, err := w.Sources.Source(setupCtx, job.Spec.Item, job.Spec.Source)
	if err != nil {
		return fromPool(err)
	}
	if !found || source.ETag != job.Spec.ETag {
		return errors.New("the source file has changed or is gone")
	}
	film := playback.Source{RunTimeTicks: source.RunTimeTicks, Streams: source.Streams}
	if job.Spec.LengthMs > 0 {
		// A re-encode's layout is the picture's own length, as the plan cut it,
		// not the file's runtime: the sound may outlast the picture.
		film.RunTimeTicks = job.Spec.LengthMs * (ticksPerSecond / 1000)
	}
	if job.Spec.Subtitle != nil && film.SubtitleFingerprint(*job.Spec.Subtitle) != job.Spec.SubtitleFingerprint {
		return errors.New("the subtitle file has changed or is gone")
	}
	if !job.Spec.Copy && !job.Spec.AudioOnly && film.HasNoBaseLayerDolbyVision() {
		return errors.New("Dolby Vision picture has no base layer and cannot be re-encoded")
	}
	// A copy, and the encode that stands in for a copy whose index was found wrong, are cut on the index.
	fragments := job.Spec.Copy || job.Spec.Recode != ""
	switch {
	case job.Spec.Copy:
		film.Keyframes, film.VideoEnd, err = w.Sources.Keyframes(setupCtx, source.ID)
	case job.Spec.Recode != "":
		film.Keyframes, film.VideoEnd, err = w.Sources.DroppedKeyframes(setupCtx, source.ID)
	}
	if err != nil {
		return fromPool(err)
	}
	layout := film.Layout(fragments)
	if layout.Count() == 0 {
		return errors.New("the file has no keyframe index to copy from")
	}
	if job.Start >= layout.Count() {
		// Nothing is left to make: a job taken over or queued at the film's end. It
		// ends done, not failed (a failed job refuses the film to every viewer for
		// failureMemory), and a copy never reaches copyStart, which indexes the layout.
		log.Info("transcode has nothing left to make", "start", job.Start, "segments", layout.Count())
		return nil
	}
	films, err := w.Media(source.StoreURI)
	if err != nil {
		return fromStore(source.StoreURI, err)
	}
	films = w.filmsFor(job, source.StoreURI, films)
	read := &readWatch{}
	job.progress.watch(read)
	// However the job ends: ffmpeg may take a refused read for the film's end.
	defer func() {
		w.fileChanged(ctx, source.ID, source.ETag, errors.Join(ended, read.failure()))
		ended = withRead(filesOwn(ended, read.failure(), w.Scratch), read.failure())
	}()
	input, closeInput, err := store.InputWatched(setupCtx, films, source.Key, source.Size, source.ETag, read.fail, read)
	if err != nil {
		return fromStore(source.StoreURI, err)
	}
	defer closeInput()
	// Absolute, because ffmpeg runs in the directory when it burns subtitles.
	scratch, err := w.workFolder()
	if err != nil {
		return err
	}
	// An image track is read by the transcode itself, in the same pass as the
	// video, so there is nothing to extract first.
	var image *playback.Stream
	if job.Spec.Subtitle != nil && film.ImageSubtitle(*job.Spec.Subtitle) {
		image = film.Stream(*job.Spec.Subtitle)
	}
	// The first burn of a text track reads the whole file, here, before ffmpeg
	// starts; it is cached for every job after.
	var ass string
	var assets store.Store
	if job.Spec.Subtitle != nil && image == nil {
		if assets, err = w.Media(source.AssetStoreURI); err != nil {
			return err
		}
		if ass, err = w.extractSubtitle(setupCtx, job, log, source, assets); err != nil {
			return fmt.Errorf("subtitle track %d: %w", *job.Spec.Subtitle, err)
		}
	}
	dir, err := os.MkdirTemp(scratch, "job-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	// An image track beside the film is copied to the scratch directory, where
	// ffmpeg reads it as a second input.
	if image != nil && image.Fingerprint != "" {
		local := *image
		if local.File, err = fetchImageFile(setupCtx, films, source.StoreURI, dir, local); err != nil {
			var beside *library.BesideReadError
			if errors.As(err, &beside) {
				beside.Source = source.ID
			}
			return fmt.Errorf("subtitle track %d: %w", *job.Spec.Subtitle, err)
		}
		image = &local
		if err := w.checkImageFile(setupCtx, job, source, local, log); err != nil {
			return fmt.Errorf("subtitle track %d: %w", *job.Spec.Subtitle, err)
		}
	}
	// Only ASS and SSA name fonts; the others are drawn in the default one.
	if job.Spec.Subtitle != nil && (film.SubtitleCodec(*job.Spec.Subtitle) == "ass" || film.SubtitleCodec(*job.Spec.Subtitle) == "ssa") {
		// The segments are kept under a hash that doesn't name the fonts, so a
		// burn drawn without them is what every viewer gets for 24 hours. Any
		// failure here (a store error, a signal, a full disk, a lost lease, no
		// worker) may pass, so it fails this job, to be asked for again. A film
		// whose fonts can never be taken out is not a failure: the fonts job
		// records it as having none (subtitles.FillFonts), and the burn goes on.
		if err := w.putFonts(setupCtx, job, log, source, assets, filepath.Join(dir, "fonts")); err != nil {
			return fmt.Errorf("fonts of the film: %w", err)
		}
	}
	// limit is the first segment this job may not store yet. It, and the lead
	// state beside it, outlive one ffmpeg: a job goes on into the next chunk
	// with a new one.
	prepareLimit := func(from int) int {
		// Keep a prepare job's scratch within the priced scratch budget (at most
		// defaultLead = 60 s ahead of the next unuploaded segment, inside the 90 s
		// price), leaving at least two segments of headroom so segment `from`
		// finishes before ffmpeg pauses on `(limit-1).m4s`.
		return min(max(limitFor(layout, from, min(w.lead(), defaultLead)), from+2), layout.Count())
	}
	limit := limitFor(layout, job.Start, w.lead())
	switch {
	case job.Prepare:
		limit = prepareLimit(job.Start)
	case job.Helper:
		// Ahead of its viewers, a helper is bounded by the furthest of them.
		switch at, served, free, err := w.furthest(setupCtx, job, job.Start); {
		case err == nil && free:
			limit = layout.Count()
		case err == nil && served:
			limit = limitFor(layout, at, w.lead())
		default:
			limit = job.Start // Nothing may be stored until the gate has looked.
		}
	}
	// freed is set while a viewer that has asked for no segment lifts the
	// limit, which is looked at again until it is gone.
	freed := false
	// unbounded is set when the film ends within the lead, or ffmpeg can't be
	// paused here.
	unbounded := limit >= layout.Count()
	limitAt := time.Now()
	chunked, size := w.chunked(job) && !job.Prepare, w.chunkSize()
	// A shared play needs its partner right away; queue the first helper before
	// starting ffmpeg so the partner warms up in parallel instead of waiting
	// for the primary worker to fall below HelpBelow.
	if !job.Helper && job.sharedPair && chunked && !w.NoHelpers && !w.isDraining() {
		if _, _, _, hErr := w.startHelper(setupCtx, job, job.Start, layout); hErr != nil && setupCtx.Err() == nil {
			log.Warn("starting the eager shared helper chunk failed", "start", job.Start, "error", hErr)
		}
	}
	// A track inside the film that is stored: a run that begins mid-film
	// draws the cue showing at its cut from the stored file, read as a second
	// input, and opens the film at its cut and no earlier. The read of the file
	// ends with the job.
	var feed *trackRead
	stored := false
	if image != nil && image.Fingerprint == "" && job.Start > 0 {
		track, found, err := w.findStoredTrack(setupCtx, source, image.Index)
		if err != nil {
			return err
		}
		if found {
			stored = true
			feed = newTrackRead(ctx)
			defer feed.end()
			local := *image
			local.Stored = func(t float64) (io.ReadCloser, error) { return feed.open(track, t) }
			image = &local
		}
	}
	// A track inside the film whose cue points the scan read: a run that begins
	// mid-film reads the packet of the cue showing at its cut (a few small reads
	// of the film, under the job's lease), and opens early enough to see it.
	if image != nil && image.Fingerprint == "" && !stored {
		cues, err := w.Sources.ImageCues(setupCtx, source.ID)
		if err != nil {
			return fromPool(err)
		}
		if track, ok := cues[image.Index]; ok {
			local := *image
			local.OpenAt = func(t float64) (open float64, err error) {
				err = w.awaitJob(ctx, job, log, func(ctx context.Context) (err error) {
					open, err = track.OpenAt(ctx, pinnedFilm{films, source.ETag}, source.Key, source.Size, t)
					return fromStore(source.StoreURI, err)
				})
				return open, err
			}
			image = &local
		}
	}
	next := job.Start // The next segment to store.
	// stalledAt is the segment the job's first run stood still at. A GPU run that did is run again on the CPU, and a run that
	// stands still at the same segment has failed there twice: a fresh job would make a third.
	stalledAt := -1

	// run is the job's ffmpeg, from segment begin, with the decode chosen for it.
	run := func(begin int, decode gpuDecode) (err error) {
		if job.handoff != nil {
			*job.handoff = chunkHandoff{}
		}
		var cmd *exec.Cmd
		var gather *gatherer
		// Building the command probes the film; ffmpeg has not started.
		probed := read.counting(ctx, w.lease())
		defer probed()
		if fragments {
			next = begin
			gather = newGatherer(dir, layout, film.Keyframes[0])
			pkey := probeKey{source: source.ID, etag: source.ETag, confined: true}
			if job.Spec.Recode != "" {
				video, audio := recodeStart(film.Keyframes, layout, begin)
				sent := -1.0
				if begin > 0 {
					if sent, err = w.soundSentBefore(ctx, &job, begin); err != nil {
						return err
					}
				}
				if _, err = recodeArgs(film.VideoCodec(), job.Spec); err == nil {
					cmd, err = fragmentCommand(ctx, input, job.Spec, film.VideoCodec(), video, audio, dir, recodeCuts(film.Keyframes, layout, begin), sent, &source, &w.probeCache, pkey)
				}
				gather.slack = recodeSlack
			} else {
				video, audio := copyStart(film.Keyframes, layout, begin)
				cmd, err = fragmentCommand(ctx, input, job.Spec, film.VideoCodec(), video, audio, dir, nil, -1, &source, &w.probeCache, pkey)
			}
		} else {
			next = begin
			for _, stale := range globOr(filepath.Join(dir, "*.m4s")) {
				os.Remove(stale)
			}
			enc := encoderForWorker(job.Spec, w.kernel().Allotment())
			if job.Spec.Encoder == playback.EncoderH264VAAPI {
				if w.GPU == nil || w.GPU.Device == "" {
					return &workerFault{err: errors.New("GPU H.264 encode requested but this worker has no usable VAAPI render device")}
				}
				caps := w.GPU.encodeCapabilities()
				if !gpuCapsSatisfySpec(caps, job.Spec) {
					return &workerFault{err: fmt.Errorf("GPU H.264 encode capabilities (%s, %s, rc=%v, scale=%t, tonemap=%t) do not satisfy job spec (ep=%s, rc=%s, scale=%t, tonemap=%t)",
						caps.EncodeFamily, caps.Entrypoint, caps.RateControlNames(), caps.VPPScale, caps.VPPToneMap,
						job.Spec.EncodeEntrypoint, job.Spec.EncodeRC, job.Spec.GPUVPPScale, job.Spec.GPUToneMap)}
				}
				threads := enc.threads
				enc = h264VAAPI(job.Spec, w.GPU.Device, job.Spec.EncodeEntrypoint == playback.EncodeEntrypointLP)
				enc.threads = threads
			}
			cmd, err = commandWithSource(ctx, input, job.Spec, next, dir, ass, image, enc, decode, &w.probeCache, probeKey{
				source:   source.ID,
				etag:     source.ETag,
				confined: job.Spec.Level > 0 || job.Spec.HDRReencode(),
			}, &source)
		}
		probed()
		if err != nil {
			return err
		}
		if job.Prepare && !lowest(cmd) {
			log.Warn("nice was not found, so this prepare job runs at the priority of the viewers' jobs; install coreutils on the worker")
		}
		// Stopped by hand below so the log says why. CommandContext's kill is the
		// backstop, so no path leaves ffmpeg running.
		var stderr tail
		cmd.Stderr = &stderr
		cmd.Stdout = job.progress
		if err := mediatool.Start(cmd); err != nil {
			return err
		}
		countJobHardwareRun(jobMetricKindFromClaimed(job), decode, jobCopied(job.Spec), jobVAAPIEncoded(job.Spec))
		job.progress.setPID(cmd.Process.Pid)
		// A stored track that can't be read ends the run, whatever ffmpeg made meanwhile.
		var trackFailed <-chan struct{}
		if feed != nil {
			trackFailed = feed.failed
		}
		exited := make(chan error, 1)
		go func() {
			err := cmd.Wait()
			job.progress.setPID(0)
			exited <- err
		}()

		// paused says whether ffmpeg is stopped at the limit.
		// For a prepare job, a small guard goroutine also checks the scratch
		// limit while upload() may be blocked on a slow made store, so pauseMu
		// serializes pause/resume transitions and stopGuard joins it before kill.
		var pauseMu sync.Mutex
		paused := false
		var atomicLimit atomic.Int64
		atomicLimit.Store(int64(limit))
		checkPreparePause := func() {
			pauseMu.Lock()
			defer pauseMu.Unlock()
			lim := int(atomicLimit.Load())
			wait := lim < layout.Count()
			if wait {
				_, err := os.Stat(filepath.Join(dir, strconv.Itoa(lim-1)+".m4s"))
				wait = err == nil
			}
			switch {
			case wait && !paused:
				if err := pauseProcess(cmd.Process, true); err != nil {
					if !errors.Is(err, os.ErrProcessDone) {
						log.Warn("ffmpeg cannot be paused here, so this prepare job runs without a scratch limit", "error", err)
						atomicLimit.Store(int64(layout.Count()))
					}
					return
				}
				paused = true
				job.progress.pause(true)
				log.Debug("pausing prepare ffmpeg at its scratch limit", "limit", lim)
			case !wait && paused:
				if err := pauseProcess(cmd.Process, false); err != nil {
					if !errors.Is(err, os.ErrProcessDone) {
						log.Error("resuming prepare ffmpeg failed", "error", err)
					}
					return
				}
				paused = false
				job.progress.pause(false)
				log.Debug("resuming prepare ffmpeg", "limit", lim)
			}
		}
		var stopGuardOnce sync.Once
		guardDone, guardExited := make(chan struct{}), make(chan struct{})
		if job.Prepare && !unbounded {
			go func() {
				defer close(guardExited)
				tick := time.NewTicker(50 * time.Millisecond)
				defer tick.Stop()
				for {
					select {
					case <-guardDone:
						return
					case <-tick.C:
						checkPreparePause()
					}
				}
			}()
		} else {
			close(guardExited)
		}
		stopGuard := func() {
			stopGuardOnce.Do(func() {
				close(guardDone)
				<-guardExited
			})
		}
		defer stopGuard()
		// chunkDone is set when the segment stored last ended a chunk another
		// job has.
		chunkDone := false
		stop := func(reason string, attrs ...any) {
			stopGuard()
			log.Info("stopping ffmpeg", append([]any{"reason", reason}, attrs...)...)
			cmd.Process.Kill() //nolint:errcheck
			if feed != nil {
				feed.end() // Its read of the track may wait for the run, and ffmpeg's exit waits for it.
			}
			<-exited
		}
		// final is set once ffmpeg has exited. The segment it flushes on the way
		// out is cut wherever its input ended, so it is only stored if it is the
		// film's real last one.
		upload := func(final bool) (caughtUp bool, err error) {
			estimatedEnd := false
			for {
				job.lease.turn() // A backlog is many calls to Postgres, each of which can be slow.
				if next >= layout.Count() {
					return false, nil // A copied run has fragments past the end.
				}
				if next < begin {
					name := filepath.Join(dir, strconv.Itoa(next)+".m4s")
					if _, err := os.Stat(name); err != nil {
						return false, nil
					}
					os.Remove(name)
					next++
					continue
				}
				if !final && next >= limit {
					return false, nil // Made, for when the viewers come to it.
				}
				name := filepath.Join(dir, strconv.Itoa(next)+".m4s")
				if gather != nil {
					// A segment gathered before, whose store waited for Postgres, is
					// already built and its fragments are gone: store it as it is.
					if _, err := os.Stat(name); err != nil {
						if built, err := gather.segment(ctx, next, final); err != nil || !built {
							return false, err
						}
					}
				} else if _, err := os.Stat(name); err != nil {
					return false, nil
				} else if _, more := os.Stat(filepath.Join(dir, strconv.Itoa(next+1)+".m4s")); more != nil {
					// The newest segment in place: ffmpeg may be writing it out as its input ends.
					if final {
						estimatedEnd, err = checkLast(dir, next, layout, job.Spec.Estimated)
						if estimatedEnd {
							log.Info("the film's length was estimated: its picture ended before the length the file gave, and the last segment is the film's own end", "segment", next)
						}
						if err != nil {
							return false, err
						}
					} else if !wholeSegment(dir, name, next, layout) {
						return false, nil // The exit path judges it, if it is the one cut short.
					}
				}
				if gather == nil {
					// A joined segment is made of fragments each found whole; this one is as ffmpeg left it.
					if err := keptFile(name, "moof", "mdat"); err != nil {
						return false, err
					}
				}
				if err := w.upload(ctx, job, next, name); err != nil {
					return false, err
				}
				w.noteMade(job, next)
				next++
				if job.Prepare {
					limit = prepareLimit(next)
					atomicLimit.Store(int64(limit))
					if !unbounded {
						checkPreparePause()
					}
				}
				if estimatedEnd {
					// The playlist lists segments the picture never reached: this
					// is the film's own end, so nothing more is waited for.
					return true, nil
				}
				// A prepare job writes through any segments a viewer or earlier restore left in
				// the generation so every segment and init.mp4 are freshly written in one run
				// and prepared_renditions.made advances without stopping on each stored piece.
				if !job.Prepare && w.stored(ctx, job.Hash, job.Generation, next) {
					if job.handoff != nil && chunked && (job.sharedPair || job.Shared) && next < layout.Count() {
						job.handoff.ready, job.handoff.next, job.handoff.layout = true, next, layout
					}
					w.recordStoredRun(ctx, job, log, next, layout.Count())
					return true, nil
				}
				// At a chunk start the same ffmpeg goes on unless another job has
				// the chunk (a helper, or a seek's job), so a job nobody helps is
				// one ffmpeg, as it was before chunks.
				if chunked && next%size == 0 {
					free, err := w.chunkFree(ctx, job, next)
					if err != nil {
						return false, err
					}
					chunkDone = !free
					if chunkDone && job.handoff != nil && (job.sharedPair || job.Shared) && next < layout.Count() {
						job.handoff.ready, job.handoff.next, job.handoff.layout = true, next, layout
					}
					if chunkDone || !final {
						return false, nil
					}
					// ffmpeg has exited with segments still waiting for Postgres: store the rest.
				}
			}
		}

		poll := time.NewTicker(100 * time.Millisecond)
		defer poll.Stop()
		loggedSlow := false
		unhelped := map[string]bool{} // The reasons this job has said it gets no helper for.
		waiting := false              // A finished segment is kept for Postgres.
		progressed, progressAt := next, time.Now()
		// gate pauses ffmpeg once everything below the limit is made, so what it
		// reads past the limit is what it reads before the next look, and lets it
		// go on when the limit has moved.
		// It reports false when the job is paused and none of its viewers is
		// within its window any more: they have seeked past it or gone, and its
		// slot is better given back than held for them.
		gate := func() bool {
			if unbounded {
				return true
			}
			if job.Prepare {
				checkPreparePause()
				return true
			}
			// Segment limit-1 is made when it is in scratch (a copy: when its
			// fragments are), or already stored.
			made := func() bool {
				if next >= limit {
					return true
				}
				if gather != nil {
					ok, _ := gather.reached(ctx, limit-1)
					return ok
				}
				_, err := os.Stat(filepath.Join(dir, strconv.Itoa(limit-1)+".m4s"))
				return err == nil
			}
			wait := limit < layout.Count() && made()
			// A helper looks all the while, not only at its limit: its viewers may
			// have left it behind while it makes segments no one will ask for.
			if (wait || paused || freed || job.Helper) && time.Since(limitAt) >= leadCheck {
				limitAt = time.Now()
				at, served, free, err := w.furthest(ctx, job, next)
				switch {
				case err != nil:
					log.Warn("reading the viewers' segments failed", "error", err)
				case free:
					limit, freed = layout.Count(), true
				case job.Helper && (!served || limitFor(layout, at, w.lead()) <= job.Start):
					// No viewer is at or before its chunk, or the furthest is so far
					// behind that the helper's first segment is past its lead (a
					// viewer who sought forward or far back), and lifting the limit
					// would make the helper run to the film's end for no one.
					return false
				case paused && !served:
					return false
				default:
					limit, freed = limitFor(layout, at, w.lead()), false
				}
				wait = limit < layout.Count() && made()
			}
			switch {
			case wait && !paused:
				if err := pauseProcess(cmd.Process, true); err != nil {
					log.Warn("ffmpeg cannot be paused here, so this job runs without a lead limit", "error", err)
					limit, unbounded = layout.Count(), true
					return true
				}
				paused = true
				job.progress.pause(true)
				log.Debug("pausing ffmpeg at its lead", "limit", limit)
			case !wait && paused:
				if err := pauseProcess(cmd.Process, false); err != nil {
					log.Error("resuming ffmpeg failed", "error", err)
					return true
				}
				paused = false
				job.progress.pause(false)
				log.Debug("resuming ffmpeg", "limit", limit)
			}
			return true
		}
		drainCh := w.drainChan()
		draining := false
		drainTarget := -1
		for {
			job.lease.turn()
			select {
			case <-drainCh:
				draining = true
				drainCh = nil
				if job.Prepare {
					stop("worker is draining")
					return errDraining
				}
				before := next
				caughtUp, uploadErr := upload(false)
				if errors.Is(uploadErr, errWaiting) {
					stop("worker is draining while waiting for Postgres")
					return errDraining
				}
				if uploadErr != nil {
					stop("upload failed during drain", "error", uploadErr)
					return uploadErr
				}
				if caughtUp {
					stop("caught up with stored segments")
					return nil
				}
				if chunkDone {
					stop("the next chunk is another job's")
					return nil
				}
				if paused || next >= limit || next >= layout.Count() || next > before {
					stop("draining handoff at segment boundary", "next", next)
					if next >= layout.Count() {
						return nil
					}
					return errDraining
				}
				drainTarget = min(next+1, layout.Count())
				log.Info("draining live transcode job: finishing current segment before handoff", "next", next, "target", drainTarget)
			case <-trackFailed:
				stop("the stored track could not be read")
				return fromStore(source.AssetStoreURI, feed.cause())
			case err := <-exited:
				stopGuard()
				if feed != nil && feed.cause() != nil {
					return fromStore(source.AssetStoreURI, feed.cause())
				}
				if err == nil {
					job.uploads.noteFFmpegDone()
					// ffmpeg exits like this with its working folder full too: nothing more of the run is stored.
					if lost := playlistKept(dir); lost != nil {
						return lost
					}
				}
				caughtUp, uploadErr := upload(true)
				// What ffmpeg made waits for Postgres, until the keeper gives the job up.
				for errors.Is(uploadErr, errWaiting) && ctx.Err() == nil {
					job.lease.turn()
					time.Sleep(100 * time.Millisecond)
					caughtUp, uploadErr = upload(true)
				}
				if errors.Is(uploadErr, errWaiting) {
					uploadErr = fmt.Errorf("%w: %v", errInterrupted, uploadErr)
				}
				if err != nil {
					return ffmpegExit{err, stderr.String()}
				}
				if uploadErr != nil {
					return fmt.Errorf("%w: %s", uploadErr, stderr.String())
				}
				if chunkDone {
					return nil // The segments that follow are another job's.
				}
				if next <= begin {
					return fmt.Errorf("ffmpeg ended without a segment: %s", stderr.String())
				}
				// A cut input can end exactly between two segments, leaving no
				// partial one to notice. When the length was only estimated and the
				// ticker already uploaded the last real segment before ffmpeg exited,
				// checkLast still judges that last uploaded segment as the film's end.
				if next < layout.Count() && !caughtUp {
					if job.Spec.Estimated {
						if estimatedEnd, checkErr := checkLast(dir, next-1, layout, true); checkErr == nil && estimatedEnd {
							log.Info("the film's length was estimated: its picture ended before the length the file gave, and the last segment is the film's own end", "segment", next-1)
							return nil
						}
					}
					return fmt.Errorf("%w: ffmpeg stopped after segment %d of %d: %s", errEndedEarly, next-1, layout.Count(), stderr.String())
				}
				return nil
			case <-poll.C:
				caughtUp, err := upload(false)
				if errors.Is(err, errWaiting) {
					// The segment stays where it is, and ffmpeg and the job go on; the lease
					// keeper ends the job if the lease runs out first.
					if draining {
						stop("worker is draining while waiting for Postgres")
						return errDraining
					}
					if !waiting {
						log.Warn("a finished segment is kept until it can be recorded", "error", err)
					}
					waiting, caughtUp, err = true, false, nil
				} else {
					waiting = false
				}
				if err != nil {
					var refused *uploadError
					if !errors.As(err, &refused) && (ctx.Err() != nil || errors.Is(err, errInterrupted)) {
						stop("upload interrupted", "error", err) // The job was given up while it stored a segment: nothing failed.
						return err
					}
					stopErr := err
					if refused != nil {
						stopErr = refused.err
					}
					stop("upload failed", "error", stopErr)
					return err
				}
				if caughtUp {
					stop("caught up with stored segments")
					return nil
				}
				if chunkDone {
					stop("the next chunk is another job's")
					return nil
				}
				if draining && next >= drainTarget {
					stop("draining handoff at segment boundary", "next", next)
					if next >= layout.Count() {
						return nil
					}
					return errDraining
				}
				if draining && paused {
					stop("draining handoff while paused at segment boundary", "next", next)
					if next >= layout.Count() {
						return nil
					}
					return errDraining
				}
				if !draining && !gate() {
					// What it made stays stored, and a viewer who comes back to
					// the rest starts a job there.
					// The row first (DOMAINS 25); the ffmpeg is paused here, so it waits.
					w.cancelUnwanted(ctx, job)
					stop("its viewers have left it behind")
					if job.Helper {
						return errHelperLeft
					}
					return nil
				}
			case answered := <-job.lease.Beats:
				// The lease keeper renewed the job, or tried to.
				if answered {
					// The operator's only signal beside GET /Sessions: jellyfin-web
					// shows neither the speed nor the worker.
					if speed, ok := w.measuredSpeed(job); ok {
						if speed < 1 && !loggedSlow {
							log.Warn("transcode is slower than real time, so playback will stall", "speed", speed, "worker", w.ID)
						}
						loggedSlow = speed < 1
						if speed < 1 && mediatool.Extracting(speedWindow*time.Second) && !unhelped[reasonOwnExtraction] {
							// A sample beside an extraction teaches the worker nothing, so say what slowed the job.
							unhelped[reasonOwnExtraction] = true
							source := w.countUnhelped(reasonOwnExtraction)
							log.Warn("slow job beside its worker's own extraction", "reason", reasonOwnExtraction, "speed", speed, "worker", w.ID, "capacity", source)
						}
						if !job.Prepare && !w.isDraining() && w.needsHelp(job) {
							reason, err := w.askForHelp(ctx, job, chunked, next, layout)
							if err != nil && ctx.Err() == nil {
								log.Warn("starting a helper job failed", "error", err)
							}
							if reason != "" && !unhelped[reason] {
								unhelped[reason] = true
								source := w.countUnhelped(reason)
								attrs := []any{"reason", reason, "speed", speed, "worker", w.ID, "capacity", source}
								if source == sourceAssumed {
									attrs = append(attrs, "note", "capacity is assumed from the processors; set worker.cores to what the worker holds")
								}
								log.Warn("slow job gets no helper", attrs...)
							}
						}
					}
				}
				if !job.Prepare && paused {
					// A stopped ffmpeg makes no segment, which the stall check would read as a hang.
					progressAt = time.Now()
				}
				if next != progressed {
					progressed, progressAt = next, time.Now()
				} else if since := time.Since(progressAt); since > w.stallAfter(job, source.StoreURI, source.Size, layout.Count()) {
					// A stall is the film's only on evidence of the film; otherwise
					// it is the machine's and counts against nothing. The film's is
					// not retried; the machine's is once, as any fault of the
					// worker's, and not again at the place it stood still before.
					now := time.Now()
					stallLimit := w.stallAfter(job, source.StoreURI, source.Size, layout.Count())
					counted, inputWaiting, forHow, slowest := false, false, time.Duration(0), time.Duration(0)
					if job.Spec.Level > 0 && !job.Prepare {
						// Only a re-encode made for a device is counted against a
						// film at a place on the version's clock.
						counted, inputWaiting, forHow, slowest = w.stallEvidence(job, next, read, decode, stallLimit, now)
					} else if read != nil {
						inputWaiting, forHow, slowest = read.inputWaiting(stallLimit, now)
					}
					kind := "a copy"
					switch {
					case job.Spec.Level > 0:
						kind = "a re-encode"
					case job.Spec.Recode != "":
						kind = "an encode"
					}
					repeated := stalledAt == next || w.stalledBefore(ctx, job, next, log)
					stalledAt = next
					log.Warn(kind+" made no progress and was stopped",
						"seconds", since.Round(time.Second), "segment", next, "worker", w.ID,
						"last_progress_s", job.progress.filmSeconds(), "input_waiting", inputWaiting,
						"input_waiting_s", forHow.Round(time.Millisecond), "slowest_read_s", slowest.Round(time.Millisecond),
						"counted", counted, "repeated", repeated)
					if !job.Prepare {
						w.noteStall(ctx, job, next, counted, log)
					}
					stop("ffmpeg has stalled")
					return &stallFault{
						err:      fmt.Errorf("ffmpeg made no segment in %s: %s", since.Round(time.Second), stderr.String()),
						counted:  counted,
						repeated: repeated,
						nonGPU:   inputWaiting || slowest >= stallLimit || waiting || job.Prepare || job.Spec.Prepared,
					}
				}
			case <-ctx.Done():
				if cause := context.Cause(ctx); errors.Is(cause, errInterrupted) {
					// The lease keeper ended it: the lease was not renewed, the job is
					// no longer this worker's, its work did not come round, or no
					// viewer is watching.
					stop(cause.Error())
					return cause
				}
				err := endedBy(ctx)
				stop(err.Error())
				return err
			}
		}
	}

	stopSetup()
	if w.isDraining() || setupCtx.Err() != nil {
		return errDraining
	}
	decode := gpuDecode{}
	if !fragments {
		decode = gpuForJob(w.GPU, DecodeProfile(job.Spec.GPUDecode), job.Start)
		if decode.on() && !jobVAAPIEncoded(job.Spec) {
			if decUnits := job.Spec.GPUDecodeUnits(); decUnits > 0 && w.GPU != nil {
				_, _, _, gpuEnc, gpuDec, _, _, _ := w.holding()
				// Subtract this job's own provisionally tracked decode units.
				otherDec := max(0, gpuDec-decUnits)
				budget := gpuEncodeBudgetDefault
				if _, b := w.GPU.rehearsedBudget(); b > 0 {
					budget = b
				}
				if gpuEnc > 0 && gpuEnc+otherDec+decUnits > budget {
					decode = gpuDecode{}
				}
			}
		}
	}
	w.setLiveCost(job, decode)
	err = run(job.Start, decode)
	if err != nil && ctx.Err() == nil && !errors.Is(err, errHelperLeft) && !errors.Is(err, errInterrupted) {
		if w.isDraining() {
			return errDraining
		}
		if read.failure() == nil {
			if job.Spec.Encoder == playback.EncoderH264VAAPI {
				// Never mix CPU libx264 segments into an h264_vaapi rendition.
				// A decode-only fault retries once with CPU decode + the same
				// GPU encoder; an encode/VPP fault cools down the affected GPU
				// capability and fails as a worker fault so the film is never
				// blamed and the next Play starts a fresh CPU rendition.
				switch stage := classifyGPUEncodeFault(err, decode.on()); stage {
				case "decode":
					err = w.retryGPUEncodeDecodeOnCPU(job, decode, err, log, func() error {
						return run(job.Start, gpuDecode{})
					})
				case "no_mastering_display":
					// Do not disable the healthy GPU or poison copy_failures:
					// fail only this GPU spec hash so Play and escalation fall
					// back to software tone-mapping.
					err = errors.New("tonemap_vaapi requires mastering display metadata missing from this source")
				case "tonemap", "scale", "encode":
					w.disableGPUEncodeStage(stage, log)
					err = &workerFault{err: err}
				}
			} else if decode.on() {
				err = w.retryGPUOnCPU(ctx, job, decode, err, log, func() error {
					return run(job.Start, gpuDecode{})
				})
			}
		}
	}
	if cut := read.failure(); err != nil && cut != nil && ctx.Err() == nil {
		// ffmpeg says only that its input was invalid or ended; a read the store failed for good, which
		// store.Reader did not heal, is the cause. It also outranks a wrong index, which would be
		// found in output cut short by that read, and dropping an index is not undone.
		return fromStore(source.StoreURI, cut)
	}
	return err
}

// endedBy is the error of a job whose context is done. The lease keeper ends it when the lease was not renewed,
// the job is no longer this worker's, its work did not come round, or no viewer is watching; otherwise the worker
// is shutting down.
func endedBy(ctx context.Context) error {
	if cause := context.Cause(ctx); errors.Is(cause, errInterrupted) {
		return cause
	}
	reason := "worker is shutting down"
	if errors.Is(context.Cause(ctx), errLockLost) {
		reason = errLockLost.Error()
	}
	return fmt.Errorf("%w: %s", errInterrupted, reason)
}

// globOr is filepath.Glob without the error, which only a bad pattern has.
func globOr(pattern string) []string {
	names, _ := filepath.Glob(pattern)
	return names
}

// extractSubtitle returns the job's subtitle track as ASS. Burning shares the
// track's extraction with everyone who asks for it (see FetchSubtitle).
func (w *Worker) extractSubtitle(ctx context.Context, job claimed, log *slog.Logger, source media.Source, assets store.Store) (string, error) {
	var track subtitles.Track
	err := w.awaitJob(ctx, job, log, func(ctx context.Context) (err error) {
		track, err = FetchSubtitle(ctx, w.Pool, w.Hub, assets, job.Spec.Item, source, *job.Spec.Subtitle)
		return err
	})
	return track.ASS, err
}

// awaitJob runs fetch, which waits for a subtitle job (the track, or the film's
// fonts), which can take minutes. The job's lease is kept meanwhile by the lease
// keeper, which ends fetch, through ctx, when the job is lost or nobody wants it,
// so it doesn't hold any cores for a cancelled job; fetch then returns the
// keeper's cause.
func (w *Worker) awaitJob(ctx context.Context, job claimed, log *slog.Logger, fetch func(ctx context.Context) error) error {
	return cause(ctx, fetch(ctx))
}

// lostReason says why the job is no longer ours to run: a seek replaced it, or
// something took the lease from us.
func lostReason(ctx context.Context, q queryer, job claimed) string {
	var state, reason string
	q.QueryRow(ctx, "SELECT state, COALESCE(error, '') FROM transcode_jobs WHERE id = $1", pgx.QueryExecModeExec, job.ID).Scan(&state, &reason) //nolint:errcheck
	if state == "cancelled" && reason != "" {
		return reason // A helper stopped for a new viewer (preemptHelper).
	}
	if state == "cancelled" {
		return "a newer job replaced this one, or it was cancelled"
	}
	if state == "running" {
		return "the worker was taken for dead: its liveness lock and row are gone"
	}
	return "lease lost: the job is " + state
}

// wholeSegmentSlack is how much shorter than its place a segment may measure and still be whole: a frame
// or two, since a re-encode cuts on a frame.
const wholeSegmentSlack = ticksPerSecond / 4

// wholeSegment says whether segment n, which ffmpeg has put in place while it still runs, holds its whole place.
// Only the segment ffmpeg flushes as its input ends can fall short (invariant 40), and while ffmpeg runs
// nothing but its length tells that one from a segment that is whole and has no successor yet. One that
// cannot be measured is kept back: the next segment in place, or the exit, settles it.
func wholeSegment(dir, name string, n int, layout playback.Layout) bool {
	init, err := os.ReadFile(filepath.Join(dir, "init.mp4"))
	if err != nil {
		return false
	}
	body, err := os.ReadFile(name)
	if err != nil {
		return false
	}
	ticks, err := segmentTicks(init, body)
	if err != nil {
		return false
	}
	_, place := layout.Segment(n)
	return ticks >= place-wholeSegmentSlack
}

// checkLast judges the newest segment of an ffmpeg that has exited. A measured
// length must hold its whole place within 1.5 s. A length the reading could
// only estimate may end early: within 12 s is the film's own end, a normal end
// that is no failure and counts against nothing, and the caller says so in the
// log. It reports whether the end was such an estimate. More than 12 s early is
// the file's failure, as a measured length's is.
func checkLast(dir string, n int, layout playback.Layout, estimated bool) (estimatedEnd bool, err error) {
	slack := 1.5
	if estimated {
		slack = 12
	}
	text, err := os.ReadFile(filepath.Join(dir, "index.m3u8"))
	if err != nil {
		return false, err
	}
	var last float64
	for _, line := range strings.Split(string(text), "\n") {
		if value, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			last, _ = strconv.ParseFloat(strings.TrimSuffix(value, ","), 64)
		}
	}
	if n < layout.Count()-1 {
		// The picture may end a segment or more before the length the file gave.
		if estimated && float64(layout.End)/ticksPerSecond-(float64(n)*playback.SegmentSeconds+last) <= slack {
			return true, nil
		}
		return false, fmt.Errorf("%w: ffmpeg stopped after segment %d of %d", errEndedEarly, n, layout.Count())
	}
	if n > layout.Count()-1 {
		return false, nil
	}
	listed := float64(mustTicks(layout, n)) / ticksPerSecond
	if math.Abs(last-listed) > slack {
		return false, fmt.Errorf("%w: the last segment is %.2fs, not %.2fs", errEndedEarly, last, listed)
	}
	return estimated && listed-last > 1.5, nil
}

// mustTicks is segment n's listed length.
func mustTicks(layout playback.Layout, n int) int64 {
	_, ticks := layout.Segment(n)
	return ticks
}

// playlistKept says whether the playlist of an ffmpeg that exited by itself is the whole one it wrote: its
// last line ends the list. A working folder that filled leaves it cut short or empty, and ffmpeg exits as
// if nothing happened.
func playlistKept(dir string) error {
	text, err := os.ReadFile(filepath.Join(dir, "index.m3u8"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil // ffmpeg wrote none: a run that made nothing, which is judged as one.
	}
	if err != nil {
		return err
	}
	if !strings.HasSuffix(strings.TrimSpace(string(text)), "#EXT-X-ENDLIST") {
		return notKept("index.m3u8", fmt.Sprintf("its %d bytes do not end the list", len(text)))
	}
	return nil
}

// logFailure says a job failed and, when it is known, whose fault it was, so that an operator tells a worker
// at fault from a film at fault.
func (w *Worker) logFailure(log *slog.Logger, err error, fault string, again bool) {
	switch fault {
	case faultWorker:
		log.Error("transcode failed", "fault", "this worker, not the film: no film is refused for it", "worker", w.ID, "error", err, "again", again)
	case faultFilm:
		log.Error("transcode failed", "fault", "the film: Play refuses it once this has happened "+strconv.Itoa(FilmAttempts)+" times", "error", err, "again", again)
	default:
		log.Error("transcode failed", "error", err, "again", again)
	}
}

// measuredSpeed is the job's speed, unless it is paused at its lead limit,
// where it is idle by design and has no speed worth reporting.
func (w *Worker) measuredSpeed(job claimed) (float64, bool) {
	if job.progress == nil || job.progress.pausedValue() != 0 {
		return 0, false
	}
	return job.progress.speed()
}

// helpSpan is how many running seconds a job's speed is measured over before it
// asks for helpers: ffmpeg's output comes in bursts, and a job that makes 1.4x
// can show 0.9x over its first two seconds.
const helpSpan = 2

// needsHelp says whether the job runs below HelpBelow, over at least helpSpan.
// A job that has made nothing yet is starting, not slow: ffmpeg's first output
// comes a second or two after it begins, and a restart at a late segment has
// seconds of warm-up to read before its first frame.
func (w *Worker) needsHelp(job claimed) bool {
	speed, ok := job.progress.speedOver(helpSpan)
	return ok && speed > 0 && speed < w.helpBelow()
}

// upload stores one finished segment, with the init segment alongside the
// job's first. Contents depend on the spec and number only, so a repeat is
// harmless.
func (w *Worker) upload(ctx context.Context, job claimed, n int, name string) error {
	// A put overwrites, and the update below comes after it, so this is what
	// keeps a worker whose lease is gone (stopped for longer than the lease, cut
	// off from Postgres, reaped while its connection stood, cancelled by a seek)
	// from overwriting what the job's new owner stored. The replacement's first
	// segment is seconds away when this passes; only a put slower than that can
	// overlap. The check is a renewal of the job's lease, sent after this ask and
	// answered by Postgres (lease_keeper.go), which finds a lease taken away as
	// well as one run out. A database that does not answer is the same as a lease
	// that is gone. The renewal was sent no later than the lease began, so the
	// lease ends no sooner than sent+lease, whatever the round trip, and whatever
	// stops this worker before a put (a database that answers late, a SIGSTOP):
	// every put checks the clock against that.
	// A put can take longer than a lease while its bytes move, and the lease is
	// kept meanwhile, so each put is fenced on its own: one check at the start of
	// the upload would be a lease old by the time of the next put.
	put := func(key, file string, kinds ...string) error {
		turnFrom(ctx)
		ownedUntil, err := w.keeper().fence(ctx, leaseID{id: job.ID})
		if err != nil {
			return err
		}
		if !time.Now().Before(ownedUntil) {
			return fmt.Errorf("%w: the lease ran out before the segment could be stored", errInterrupted)
		}
		// Only what this worker may still store is looked at: a job lost is interrupted, whatever its files.
		if len(kinds) > 0 {
			if err := keptFile(file, kinds...); err != nil {
				return err
			}
		}
		job.uploads.beginPut()
		err = w.put(ctx, key, file)
		var storedErr *storeError
		refused := errors.As(err, &storedErr) && storedErr.uri == w.SegmentsURI
		job.uploads.endPut(refused)
		if refused && ctx.Err() == nil && !errors.Is(err, errInterrupted) {
			return &uploadError{err: err}
		}
		return err
	}
	if n == job.Start {
		if err := put(pieceKey(job.Hash, job.Generation, -1), filepath.Join(filepath.Dir(name), "init.mp4"), "ftyp", "moov"); err != nil {
			return err
		}
	}
	if err := put(pieceKey(job.Hash, job.Generation, n), name); err != nil {
		return err
	}
	recorded, err := w.recordSegment(ctx, job, n)
	if errors.Is(err, errWaiting) {
		return err // Stored, and not yet recorded: the file stays, and the next try stores it again.
	}
	os.Remove(name)
	turnFrom(ctx)
	if err != nil {
		return err
	}
	if !recorded {
		// A copied run can have many segments waiting; don't keep storing them.
		return fmt.Errorf("%w: %s", errInterrupted, lostReason(ctx, w.Pool, job))
	}
	job.uploads.noteStored()
	Notify(ctx, w.Pool, segmentHint(job.Hash))
	return nil
}

// recordSegment records that the job stored segment n, and says whether the job still
// held its row. Postgres being away, or aborting the write for another transaction's
// sake, leaves the segment to be stored and recorded again.
func (w *Worker) recordSegment(ctx context.Context, job claimed, n int) (bool, error) {
	tag, err := w.Pool.Exec(ctx, `UPDATE transcode_jobs SET next_segment = $2
		WHERE id = $1 AND worker = $3 AND state = 'running'`, job.ID, n+1, w.ID)
	if err == nil && tag.RowsAffected() > 0 && job.Prepare {
		err = recordPrepared(ctx, w.Pool, job, n)
	}
	if db.IsAway(err) || abortedForAnother(err) {
		return false, fmt.Errorf("%w: recording the segment: %v", errWaiting, err)
	}
	return tag.RowsAffected() > 0, fromPool(err)
}

// put stores a file. The store's reads of the body are the job's work coming
// round, so a put that is slow but moving keeps the job, and one that stops is
// given up by the keeper. A store that does not return when the job is given up
// is left behind: the job ends without it, and it records nothing, for the
// caller never hears of its end.
func (w *Worker) put(ctx context.Context, key, file string) error {
	handle, err := os.Open(file)
	if err != nil {
		return err
	}
	body := &countedBody{f: handle, ctx: ctx}
	done := make(chan error, 1)
	go func() {
		defer handle.Close()
		err := w.Segments.Put(ctx, key, body)
		if local := body.failed.Load(); err != nil && local != nil {
			done <- *local // The scratch file could not be read: the store only passed that on.
			return
		}
		done <- fromStore(w.SegmentsURI, err)
	}()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// countedBody is what a store reads: a file that seeks and whose reads turn the
// job. It has no WriteTo of its own, which a copy would use instead of Read. It
// keeps the file's own read error, which a store returns as if it were its own.
type countedBody struct {
	f      *os.File
	ctx    context.Context
	failed atomic.Pointer[error]
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.f.Read(p)
	if n > 0 {
		turnFrom(b.ctx)
	}
	if err != nil && err != io.EOF {
		b.failed.CompareAndSwap(nil, &err)
	}
	return n, err
}

func (b *countedBody) Seek(offset int64, whence int) (int64, error) { return b.f.Seek(offset, whence) }

// soundSentBefore is where, on the source's clock in seconds, a fallback's restart at segment n starts its sound so
// that it follows on from the segment a player is sent before it: the copy's, which the stream sends first when it
// is stored, or else the fallback's own. It reads that segment's last sound packet, so the cut is right whatever the
// copy's run made of the keyframe's decode time (an open GOP's decodes early, by as much as where that run began).
// It is -1 when neither is stored.
func (w *Worker) soundSentBefore(ctx context.Context, job *claimed, n int) (float64, error) {
	if job.Spec.Copied != "" {
		var generation int
		if err := w.Pool.QueryRow(ctx, "SELECT "+currentGeneration("$1"), job.Spec.Copied).Scan(&generation); err != nil {
			return 0, err
		}
		cut, err := w.soundEndOf(ctx, job.Spec.Copied, generation, n-1)
		if !errors.Is(err, store.ErrNotFound) {
			return cut, err
		}
	}
	cut, err := w.soundEndOf(ctx, job.Hash, job.Generation, n-1)
	if errors.Is(err, store.ErrNotFound) {
		return -1, nil
	}
	return cut, err
}

// soundEndOf is a time on the source's clock between the last sound packet of a stored segment and the packet after
// it, or -1 for a segment with no sound, and store.ErrNotFound when the segment is not stored.
func (w *Worker) soundEndOf(ctx context.Context, hash string, generation, n int) (float64, error) {
	read := func(key string) ([]byte, error) {
		body, _, err := w.Segments.Open(ctx, key, 0, "")
		if err != nil {
			return nil, err
		}
		defer body.Close()
		return io.ReadAll(body)
	}
	segment, err := read(pieceKey(hash, generation, n))
	if err != nil {
		return 0, err
	}
	init, err := read(pieceKey(hash, generation, -1))
	if err != nil {
		return 0, err
	}
	out, err := ffprobeFrom(ctx, bytes.NewReader(append(init, segment...)), "-select_streams", "a:0",
		"-show_entries", "packet=pts_time", "-of", "csv=p=0", "-")
	if err != nil {
		return 0, err
	}
	lines := strings.Fields(string(out))
	if len(lines) == 0 {
		return -1, nil
	}
	last, err := strconv.ParseFloat(lines[len(lines)-1], 64)
	if err != nil {
		return 0, fmt.Errorf("the last sound packet of a stored segment is at %q", lines[len(lines)-1])
	}
	// A millisecond on: past the packet's start, however ffprobe rounds it, and short of any sound packet's end.
	return last - tsOffset + 0.001, nil
}

func (w *Worker) stored(ctx context.Context, hash string, generation, n int) bool {
	_, err := w.Segments.Stat(ctx, pieceKey(hash, generation, n))
	return err == nil
}

// checkStored is stored for a chunk check (firstMissing), using Stat (HEAD on
// object storage) so zero bytes of any piece are read, and counting each check
// in jellyscale_transcode_check_opens_total by location and result.
func (w *Worker) checkStored(ctx context.Context, hash string, generation, n int) bool {
	_, err := w.Segments.Stat(ctx, pieceKey(hash, generation, n))
	result := "ok"
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		result = "not_found"
	default:
		result = "failed"
	}
	checkOpens.WithLabelValues(w.SegmentsURI, result).Inc()
	return err == nil
}

// tail keeps the end of what ffmpeg says, which is where the reason is.
type tail struct{ data []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.data = append(t.data, p...)
	if len(t.data) > 4096 {
		t.data = t.data[len(t.data)-4096:]
	}
	return len(p), nil
}

func (t *tail) String() string { return string(bytes.TrimSpace(t.data)) }

// putFonts puts the fonts attached to the film in dir, for libass to draw a
// burnt-in track with, as the player draws a track it renders itself. It waits
// for the film's fonts job, which takes them out of the film once for everyone
// (see FetchFonts); a film with none has none.
func (w *Worker) putFonts(ctx context.Context, job claimed, log *slog.Logger, source media.Source, assets store.Store, dir string) error {
	if len(subtitles.Fonts(source)) == 0 {
		return nil
	}
	var hashes map[int]string
	err := w.awaitJob(ctx, job, log, func(ctx context.Context) (err error) {
		hashes, err = FetchFonts(ctx, w.Pool, w.Hub, assets, job.Spec.Item, source)
		return err
	})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	restored := false
	for index, sum := range hashes {
		path := filepath.Join(dir, strconv.Itoa(index))
		err := copyFont(ctx, assets, sum, path, source.AssetStoreURI)
		if errors.Is(err, errBadFont) {
			// Cut short or changed in the store. Taken out so the fonts job
			// puts a whole one in its place instead of finding this one there.
			if err := assets.Delete(ctx, subtitles.FontKey(sum)); err != nil {
				return err
			}
			err = store.ErrNotFound
		}
		if errors.Is(err, store.ErrNotFound) && !restored {
			// A burn-in viewer never asks for the font itself, so nobody else
			// would put it back. Run the fonts job again and burn with what it
			// restores; segments are kept for every viewer, so a burn without
			// the font must not be served.
			restored = true
			if err := w.restoreFonts(ctx, job, log, source, assets); err != nil {
				return err
			}
			fonts, _, readErr := subtitles.ReadFonts(ctx, assets, source)
			if readErr != nil {
				return fromStore(source.AssetStoreURI, readErr)
			}
			sum, ok := fonts[index]
			if !ok {
				continue
			}
			err = copyFont(ctx, assets, sum, path, source.AssetStoreURI)
		}
		if errors.Is(err, errBadFont) {
			// Left for the next burn to restore; this one must not draw with it.
			err = errors.Join(err, assets.Delete(ctx, subtitles.FontKey(sum)))
		}
		if err != nil {
			return err
		}
	}
	return nil
}

var errBadFont = errors.New("a font in the store does not match its hash")

// copyFont copies the font stored under its SHA-256 sum to path, and fails with
// errBadFont if the bytes read are not the ones the sum names.
func copyFont(ctx context.Context, assets store.Store, sum, path, uri string) error {
	body, _, err := assets.Open(ctx, subtitles.FontKey(sum), 0, "")
	if err != nil {
		return fromStore(uri, err)
	}
	defer body.Close()
	file, err := os.Create(path)
	if err != nil {
		return err
	}
	hash := sha256.New()
	_, err = io.Copy(io.MultiWriter(file, hash), turning(ctx, storeBody{uri, body}))
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != sum {
		return errBadFont
	}
	return nil
}

// restoreFonts runs the film's fonts job again, because a font it stored is
// gone, and waits for it like putFonts waits for the first run.
func (w *Worker) restoreFonts(ctx context.Context, job claimed, log *slog.Logger, source media.Source, assets store.Store) error {
	if err := StartFonts(ctx, w.Pool, assets, job.Spec.Item, source, true); err != nil {
		return err
	}
	return w.awaitJob(ctx, job, log, func(ctx context.Context) error {
		return awaitJob(ctx, w.Pool, w.Hub, subtitleJob{Key: subtitles.FontsKey(source.ID, source.ETag), Kind: "fonts", Item: job.Spec.Item, Source: source.ID})
	})
}

// unhelpedKey is what a slow job was counted under: why it got no helper, and where the worker's capacity came from then.
type unhelpedKey struct{ reason, source string }

// countUnhelped counts a job that ran under real time and got no helper, once for each job and reason, under the source
// of the worker's capacity now, and returns that source. A job counted while the capacity was assumed stays under assumed
// when the worker learns it later: the series that tells the operator to set worker.cores must not vanish.
func (w *Worker) countUnhelped(reason string) (source string) {
	source = w.capacitySource()
	w.unhelpedMu.Lock()
	defer w.unhelpedMu.Unlock()
	if w.unhelped == nil {
		w.unhelped = map[unhelpedKey]int{}
	}
	w.unhelped[unhelpedKey{reason, source}]++
	return source
}

func (w *Worker) unhelpedCounts() map[unhelpedKey]int {
	w.unhelpedMu.Lock()
	defer w.unhelpedMu.Unlock()
	counts := map[unhelpedKey]int{}
	for key, n := range w.unhelped {
		counts[key] = n
	}
	return counts
}
