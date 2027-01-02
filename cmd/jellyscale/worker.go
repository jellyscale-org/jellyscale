package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/store"
	"jellyscale/internal/transcode"
	"jellyscale/internal/watch"
)

const (
	removeBound = 5 * time.Second
	// workerDrainTimeout bounds how long active live viewer jobs get to finish
	// and upload their current in-progress segment before cancellation. With
	// workerStopBound (10s) and removeBound (5s), worst-case shutdown fits
	// inside terminationGracePeriodSeconds (60s).
	workerDrainTimeout = 30 * time.Second
	workerStopBound    = 10 * time.Second
	workerReadyFile    = "jellyscale-worker-ready"
)

type namedDone struct {
	name string
	done <-chan struct{}
}

// runWorker starts the worker role, which scans the films locations and makes
// what playbacks convert.
func runWorker(args []string) {
	if err := makeWorkerNonDumpable(); err != nil {
		refuse(fmt.Sprintf("Not started: the worker could not be made non-dumpable: %s.", err))
	}
	defer reportCrash()
	clearPostgresEnv()

	path := configFlag(args)
	cfg := readConfig(path)
	password := databasePassword()
	credentials, problems := checkLocations(path, cfg)
	if len(problems) > 0 {
		refuse(problems...)
	}
	opened, _ := askLocations(cfg, credentials)
	var films []collection.Location
	storageClasses := make(map[string]string, len(cfg.Films()))
	readLimits := map[string]int64{}
	var noEmbeddedPrep, noBesidePrep []string
	for _, location := range cfg.Films() {
		loc := collection.Location{
			Name:             location.Name,
			Files:            opened[location.Name],
			Kind:             location.Kind,
			Path:             location.Path,
			PrepareSubtitles: location.EffectivePrepareSubtitles(),
		}
		loc.Class = loc.StorageClass()
		loc.ReadLimit = loc.ReadLimitFor(location.BackgroundReadLimit)
		if loc.ReadLimit > 0 {
			readLimits[location.Name] = loc.ReadLimit
			slog.Info("background reads of whole films from a location are limited", "location", location.Name, "megabytesPerSecond", loc.ReadLimit/1_000_000)
		}
		films = append(films, loc)
		storageClasses[location.Name] = loc.Class
		embedded, beside := loc.SubtitlePrepPolicy()
		if !embedded {
			noEmbeddedPrep = append(noEmbeddedPrep, location.Name)
		}
		if !beside {
			noBesidePrep = append(noBesidePrep, location.Name)
		}
	}

	acceptCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stopSignals()
	// Restore default signal handling immediately on the first signal so a second
	// SIGTERM/SIGINT exits immediately even during startup probes or cleanup.
	go func() {
		<-acceptCtx.Done()
		stopSignals()
	}()
	readyPath := filepath.Join(os.TempDir(), workerReadyFile)
	pool, err := db.Open(acceptCtx, databaseSettings(cfg, password))
	if err != nil {
		if acceptCtx.Err() != nil {
			stopSignals()
			return
		}
		refuse(err.Error())
	}
	fillTrackLanguages(acceptCtx, pool)
	if acceptCtx.Err() != nil {
		stopSignals()
		cleanupWorker(nil, nil, pool, nil)
		return
	}
	node := transcode.WorkerNode{ID: uuid.NewString(), Made: cfg.MadeFingerprint(), Films: cfg.FilmsFingerprint()}
	defer removeReadyMarker(readyPath, node.ID)
	err = node.Register(acceptCtx, pool)
	if err != nil {
		if acceptCtx.Err() != nil {
			stopSignals()
			cleanupWorker(nil, nil, pool, nil)
			return
		}
		if errors.Is(err, transcode.ErrOtherMadeLocation) {
			refuse(err.Error())
		}
		refuse("Not started: the worker could not be recorded in the database. Check Postgres, then start again.")
	}
	if acceptCtx.Err() != nil {
		stopSignals()
		cleanupWorker(nil, &node, pool, nil)
		return
	}
	// Shared by the workers of a host, so that one reclaims the folder of another that was killed.
	scratch := filepath.Join(os.TempDir(), "jellyscale-scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		refuse(fmt.Sprintf("Not started: a working folder could not be made: %s.", err))
	}
	hub := &transcode.Hub{Pool: pool, Log: slog.Default()}
	// A bounded start-up probe: logs either the usable device and profiles or
	// one specific line explaining why the worker is using the CPU path.
	gpu := discoverWorkerGPU(acceptCtx, transcode.GPUProbe{Log: slog.Default()})
	if acceptCtx.Err() != nil {
		stopSignals()
		cleanupWorker(nil, &node, pool, nil)
		return
	}
	worker := &transcode.Worker{ID: node.ID, Pool: pool, Sources: &library.Sources{Pool: pool, Made: cfg.Made},
		Segments: opened[cfg.Made], SegmentsURI: cfg.Made, Hub: hub, Log: slog.Default(), Scratch: scratch, Locations: node.Films,
		Budget: cfg.MadeBudget, MemoryBudget: cfg.WorkerMemory, ScratchBudget: cfg.WorkerScratch, Cores: cfg.WorkerCores, GPU: gpu,
		StorageClasses:   storageClasses,
		ReadLimits:       readLimits,
		ChapterLocations: cfg.ChapterPictured(),
		NoEmbeddedPrep:   noEmbeddedPrep,
		NoBesidePrep:     noBesidePrep,
		InitContext:      acceptCtx,
		Media: func(name string) (store.Store, error) {
			files, ok := opened[name]
			if !ok {
				return nil, fmt.Errorf("no location is called %s", name)
			}
			return files, nil
		}}
	if worker.Prepare = cfg.Prepared(); len(worker.Prepare) > 0 {
		slog.Info("4K films are prepared ahead as 1080p SDR renditions, kept while the file is", "locations", worker.Prepare, "budget_mib", cfg.MadeBudget>>20)
	}
	if worker.PrepareHDR = cfg.PreparedHDR(); len(worker.PrepareHDR) > 0 {
		slog.Info("HDR films are prepared ahead as 4K 10-bit HDR renditions", "locations", worker.PrepareHDR, "budget_mib", cfg.MadeBudget>>20)
	}
	if len(worker.ChapterLocations) > 0 {
		slog.Info("chapter pictures are made ahead", "locations", worker.ChapterLocations, "budget_mib", cfg.MadeBudget>>20)
	}
	enricher := &collection.Enricher{
		Pool: pool, Made: opened[cfg.Made], MadeLocation: cfg.Made,
		Key: config.TMDBKey(), Language: cfg.EffectiveMetadataLanguage(), Log: slog.Default(),
	}
	scanInterval, scanEnabled := cfg.EffectiveScanInterval()
	watchLocations := make([]watch.Location, 0, len(cfg.Films()))
	declaredNames := make([]string, 0, len(cfg.Films()))
	for _, location := range cfg.Films() {
		watchLocations = append(watchLocations, watch.Location{
			Name:  location.Name,
			Kind:  location.Kind,
			Path:  location.Path,
			Watch: location.EffectiveWatch(),
		})
		declaredNames = append(declaredNames, location.Name)
	}
	if disagree, derr := transcode.FilmsDisagree(acceptCtx, pool, node.Films); derr == nil && !disagree {
		if err := collection.PruneWatchStatus(acceptCtx, pool, declaredNames); err != nil && acceptCtx.Err() == nil {
			slog.Warn("pruning stale watch status rows failed", "error", err)
		}
	}
	watchLocks := db.NewSessionLocks(pool)
	watcher := &watch.Manager{
		Owner:          node.ID,
		Locations:      watchLocations,
		Locks:          watchLocks,
		ScheduledScans: scanEnabled,
		Log:            slog.Default(),
		Emit: func(emitCtx context.Context, hints []watch.Hint) error {
			converted := make([]collection.Hint, len(hints))
			for i, h := range hints {
				converted[i] = collection.Hint{
					Location:       h.Location,
					Folder:         h.Folder,
					Kind:           collection.HintFolder,
					NeedsStability: h.NeedsStability,
					OpenFiles:      h.OpenFiles,
					DescendantOpen: h.DescendantOpen,
				}
			}
			return collection.AddHints(emitCtx, pool, converted)
		},
		OnOpenFiles: func(openCtx context.Context, hints []watch.Hint) error {
			var firstErr error
			for _, h := range hints {
				if err := collection.MarkOpenFiles(openCtx, pool, h.Location, h.Folder, h.OpenFiles); err != nil && firstErr == nil {
					firstErr = err
				}
			}
			return firstErr
		},
		OnReconcile: func(reconcileCtx context.Context, location, reason string) error {
			slog.Info("queueing catch-up reconcile hint", "location", location, "reason", reason)
			return collection.AddHint(reconcileCtx, pool, collection.Hint{
				Location: location,
				Kind:     collection.HintReconcile,
			})
		},
		OnStatus: func(statusCtx context.Context, s watch.Status) error {
			return collection.SaveWatchStatus(statusCtx, pool, s.Owner, collection.WatchStatus{
				Location:       s.Location,
				ConfiguredMode: s.Configured,
				EffectiveMode:  s.EffectiveMode,
				Health:         s.Health,
				Reason:         s.Reason,
				WatchCount:     s.WatchCount,
				IsLeader:       s.IsLeader,
			})
		},
		OnMissedEvents: func(missedCtx context.Context, location, reason string) error {
			return collection.RecordWatchMissedEvents(missedCtx, pool, location, reason)
		},
	}
	watchCollector := collection.WatchStatusCollector{Pool: pool, Locations: declaredNames, Log: slog.Default()}
	if acceptCtx.Err() != nil {
		stopSignals()
		cleanupWorker(nil, &node, pool, watchLocks)
		return
	}
	workerCollectors := append(append(append(append(store.Collectors(), transcode.Collectors()...), transcode.WorkerCollectors()...), worker), enricher, watcher, watchCollector)
	stopMetrics := serveMetrics(context.Background(), cfg, pool, workerCollectors...)

	queued, err := collection.RequestAtStart(acceptCtx, pool)
	if err != nil {
		if acceptCtx.Err() != nil {
			stopSignals()
			cleanupWorker(stopMetrics, &node, pool, watchLocks)
			return
		}
		refuse("Not started: the scan at start could not be queued. Check Postgres, then start again.")
	}
	fmt.Println(queued)
	if acceptCtx.Err() != nil {
		stopSignals()
		cleanupWorker(stopMetrics, &node, pool, watchLocks)
		return
	}
	// Probes the worker's CPUs (2 to 4 s, at most 10), so it is ready only once it knows what it holds.
	worker.SayCapacity()
	if acceptCtx.Err() != nil {
		stopSignals()
		cleanupWorker(stopMetrics, &node, pool, watchLocks)
		return
	}

	disagree := func(ctx context.Context, tx pgx.Tx) (bool, error) {
		return transcode.FilmsDisagree(ctx, tx, node.Films)
	}
	if scanEnabled {
		slog.Info("scheduled scans enabled", "interval", scanInterval.String(), "grace", collection.DefaultScheduledGrace.String())
	} else {
		slog.Info("scheduled scans disabled")
	}
	livenessCtx, stopLiveness := context.WithCancel(context.Background())
	defer stopLiveness()
	collectionHub := &collection.Hub{Pool: pool, Log: slog.Default()}
	scanner := &collection.Scanner{Pool: pool, Locations: films, Worker: node.ID, Out: os.Stdout, Disagree: disagree, Interval: scanInterval, Hub: collectionHub}
	readers := &collection.Reader{Pool: pool, Locations: films, Worker: node.ID, Disagree: disagree, Hub: collectionHub}
	watching := make(chan struct{})
	go func() {
		defer close(watching)
		watcher.Run(acceptCtx)
	}()
	listening := make(chan struct{})
	go func() {
		defer close(listening)
		collectionHub.Run(acceptCtx)
	}()
	reading := make(chan struct{})
	go func() {
		defer close(reading)
		readers.Run(acceptCtx)
	}()
	making := make(chan struct{})
	go func() {
		defer close(making)
		runMaking(acceptCtx, livenessCtx, node, hub, worker)
	}()
	enriching := make(chan struct{})
	go func() {
		defer close(enriching)
		enricher.Run(acceptCtx)
	}()
	scanning := make(chan struct{})
	go func() {
		defer close(scanning)
		scanner.Run(acceptCtx)
	}()
	// Publish readiness only after SayCapacity completes and Present registers
	// this worker's locked transcode_nodes row with published capacity.
	select {
	case <-worker.Registered():
		if acceptCtx.Err() == nil {
			if err := writeReadyMarker(readyPath, node.ID); err != nil {
				slog.Warn("writing worker readiness marker failed", "path", readyPath, "error", err)
			}
			fmt.Println("Ready: jellyscale worker.")
		}
	case <-acceptCtx.Done():
	}
	<-acceptCtx.Done()
	removeReadyMarker(readyPath, node.ID)
	stopSignals()
	slog.Info("stopping: draining worker", "timeout", workerDrainTimeout.String())
	drainWorker(worker, stopLiveness, workerDrainTimeout, workerStopBound, removeBound, []namedDone{
		{name: "making", done: making},
		{name: "watching", done: watching},
		{name: "listening", done: listening},
		{name: "reading", done: reading},
		{name: "enriching", done: enriching},
		{name: "scanning", done: scanning},
	}, func(cleanupCtx context.Context) {
		stopMetrics(cleanupCtx)
		if err := node.Remove(cleanupCtx, pool); err != nil {
			slog.Warn("the stopping worker stays recorded until it is found silent")
		}
		waitBounded(cleanupCtx, "closing watch locks", watchLocks.Close)
		waitBounded(cleanupCtx, "closing Postgres pool", pool.Close)
	})
}

func discoverWorkerGPU(ctx context.Context, probe transcode.GPUProbe) *transcode.GPUDecode {
	gpu := transcode.DiscoverGPU(ctx, probe)
	if ctx.Err() != nil {
		return gpu
	}
	if gpu.Device != "" {
		log := probe.Log
		if log == nil {
			log = slog.Default()
		}
		attrs := []any{
			"device", gpu.Device,
			"profiles", gpu.ProfileNames(),
			"encode", gpu.Caps.EncodeFamily,
			"entrypoint", string(gpu.Caps.Entrypoint),
			"rate_control", gpu.Caps.RateControlNames(),
			"vpp", gpu.Caps.VPPNames(),
		}
		if note := gpu.Caps.DiagnosticNote(); note != "" {
			attrs = append(attrs, "note", note)
		}
		log.Info("GPU decode discovered", attrs...)
	}
	return gpu
}

func writeReadyMarker(path, owner string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), workerReadyFile+".*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(owner + "\n"); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func removeReadyMarker(path, owner string) {
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	if string(data) != owner+"\n" {
		return
	}
	_ = os.Remove(path)
}

func cleanupWorker(stopMetrics func(context.Context), node *transcode.WorkerNode, pool *pgxpool.Pool, watchLocks *db.SessionLocks) {
	cleanupCtx, cancel := context.WithTimeout(context.Background(), removeBound)
	defer cancel()
	if stopMetrics != nil {
		stopMetrics(cleanupCtx)
	}
	if node != nil && pool != nil {
		if err := node.Remove(cleanupCtx, pool); err != nil {
			slog.Warn("the stopping worker stays recorded until it is found silent")
		}
	}
	if watchLocks != nil {
		waitBounded(cleanupCtx, "closing watch locks", watchLocks.Close)
	}
	if pool != nil {
		waitBounded(cleanupCtx, "closing Postgres pool", pool.Close)
	}
}

// drainWorker marks the worker draining inside drainTimeout, cancels prepare
// jobs immediately, lets active live viewer jobs finish their current
// segment(s) within drainTimeout while liveness stays active, then stops
// liveness, waits bounded for worker goroutines, and runs cleanup under
// cleanupTimeout.
func drainWorker(worker *transcode.Worker, stopLiveness context.CancelFunc, drainTimeout, stopTimeout, cleanupTimeout time.Duration, waits []namedDone, cleanup func(context.Context)) {
	drainCtx, cancelDrain := context.WithTimeout(context.Background(), drainTimeout)
	defer cancelDrain()
	markCtx, cancelMark := context.WithTimeout(drainCtx, cleanupTimeout)
	if err := worker.BeginDrain(markCtx); err != nil {
		slog.Warn("marking worker draining failed; continuing local drain", "error", err)
	}
	cancelMark()
	worker.WaitDrain(drainCtx)
	stopLiveness()
	stopCtx, cancelStop := context.WithTimeout(context.Background(), stopTimeout)
	defer cancelStop()
	for _, w := range waits {
		select {
		case <-w.done:
		case <-stopCtx.Done():
			slog.Warn("stopping: timed out waiting for worker loop", "step", w.name)
		}
	}
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancelCleanup()
	cleanup(cleanupCtx)
}

// runMaking makes what playbacks convert until acceptCtx ends: it keeps the
// worker's place among the workers until livenessCtx ends, and stops claiming
// new work as soon as acceptCtx ends.
func runMaking(acceptCtx, livenessCtx context.Context, node transcode.WorkerNode, hub *transcode.Hub, worker *transcode.Worker) {
	var running sync.WaitGroup
	running.Add(3)
	go func() {
		defer running.Done()
		hub.Run(livenessCtx)
	}()
	go func() {
		defer running.Done()
		worker.Present(livenessCtx, "worker", node.Made, transcode.LivenessHeartbeat())
	}()
	go func() {
		defer running.Done()
		worker.RunSubtitles(acceptCtx)
	}()
	worker.Run(acceptCtx)
	running.Wait()
}
