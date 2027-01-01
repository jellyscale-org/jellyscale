//go:build integration

package playback_test

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/people"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

type syncLogBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func (deploy *rig) inProcessLogger() *slog.Logger {
	buf := &syncLogBuffer{}
	deploy.inProcessLogs = append(deploy.inProcessLogs, buf)
	return slog.New(slog.NewJSONHandler(buf, nil))
}

// rigOptions holds optional Go overrides for in-process api, stream, and worker
// roles when a test needs tighter timings, connection caps, or worker capacity
// than production defaults.
type rigOptions struct {
	silence      time.Duration
	deleteEvery  time.Duration
	segmentHold  time.Duration
	recovery     time.Duration
	queueTimeout time.Duration
	writeTimeout time.Duration
	sendProgress time.Duration
	maxConns     int
	countWindow  time.Duration
	workerCores  float64
	workerMemory int64
	maxProcs     int
	ffmpegRate   string
	workerAlive  func(context.Context) (bool, error)
	sweepEvery   time.Duration
	joinWait     time.Duration
	joinTicks    <-chan time.Time
	// pictures reads the text of picture subtitles in place of Tesseract.
	pictures subtitles.PictureReader
	// kernel is what the worker reads of its machine, the rig's referenceCPU when nil.
	kernel transcode.Kernel
	// lookBound is how long a request waits for its looks at files, and deaf a
	// stream replica that answers none, as one of an older release.
	lookBound time.Duration
	deaf      bool
}

func (o rigOptions) hasAPI() bool {
	return o.lookBound > 0 || o.silence > 0 || o.deleteEvery > 0 || o.workerAlive != nil || o.joinWait > 0 || o.joinTicks != nil
}

func (o rigOptions) hasStream() bool {
	return o.deaf || o.lookBound > 0 || o.silence > 0 || o.segmentHold > 0 || o.recovery > 0 || o.queueTimeout > 0 || o.writeTimeout > 0 || o.sendProgress > 0 || o.maxConns > 0 || o.countWindow > 0
}

func (o rigOptions) hasWorker() bool {
	return o.workerCores > 0 || o.workerMemory > 0 || o.maxProcs > 0 || o.ffmpegRate != "" || o.sweepEvery > 0 || o.pictures != nil || o.kernel != nil
}

// withOptions configures a rig with Go-level role options instead of test
// environment variables.
func withOptions(opts rigOptions) rigOption {
	return func(deploy *rig) {
		deploy.opts = opts
	}
}

// workerOptions configures an additional in-process worker started via
// anotherWorker.
type workerOptions struct {
	cores      float64
	memory     int64
	maxProcs   int
	ffmpegRate string
	sweepEvery time.Duration
	pictures   subtitles.PictureReader
	kernel     transcode.Kernel
}

// workerHandle abstracts both subprocess workers (*servertest.Process) and
// in-process workers started with custom Go options.
type workerHandle interface {
	Terminate()
	Kill()
	PID() int
}

type inProcessWorker struct {
	t      *testing.T
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

func (w *inProcessWorker) Terminate() {
	w.once.Do(func() {
		w.cancel()
		<-w.done
	})
}

func (w *inProcessWorker) Kill() {
	w.t.Fatal("Kill requires a subprocess worker")
}

func (w *inProcessWorker) PID() int { return os.Getpid() }

func (deploy *rig) envValue(name string) string {
	prefix := name + "="
	for _, entry := range deploy.env {
		if val, ok := strings.CutPrefix(entry, prefix); ok {
			return val
		}
	}
	return ""
}

func (deploy *rig) readConfig() config.Config {
	deploy.t.Helper()
	cfg, err := config.Read(servertest.ConfigFile(deploy.t, deploy.lines))
	if err != nil {
		deploy.t.Fatalf("read rig config: %v", err)
	}
	return cfg
}

func (deploy *rig) openPool(cfg config.Config) *pgxpool.Pool {
	deploy.t.Helper()
	pool, err := db.Open(context.Background(), db.Settings{
		Host:     cfg.Database.Host,
		Port:     cfg.Database.Port,
		Name:     cfg.Database.Name,
		User:     cfg.Database.User,
		Password: deploy.db.Password,
		TLS:      cfg.Database.TLS,
		CAFile:   cfg.Database.CAFile,
	})
	if err != nil {
		deploy.t.Fatal(err)
	}
	deploy.t.Cleanup(pool.Close)
	return pool
}

func (deploy *rig) openStores(cfg config.Config) (map[string]store.Store, map[string]collection.Files) {
	deploy.t.Helper()
	stores := make(map[string]store.Store, len(cfg.Locations))
	files := make(map[string]collection.Files, len(cfg.Locations))
	for _, loc := range cfg.Locations {
		switch loc.Kind {
		case "disk":
			opened := store.NewPosix(loc.Path)
			stores[loc.Name] = opened
			files[loc.Name] = opened
		case "s3":
			upper := strings.ToUpper(loc.Name)
			remote, err := store.NewS3(store.S3Location{
				Name:            loc.Name,
				Endpoint:        loc.Endpoint,
				Bucket:          loc.Bucket,
				Region:          loc.Region,
				Prefix:          loc.Prefix,
				AccessKeyID:     deploy.envValue("JELLYSCALE_LOCATION_" + upper + "_ACCESS_KEY_ID"),
				SecretAccessKey: deploy.envValue("JELLYSCALE_LOCATION_" + upper + "_SECRET_ACCESS_KEY"),
			})
			if err != nil {
				deploy.t.Fatalf("open s3 location %s: %v", loc.Name, err)
			}
			stores[loc.Name] = remote
			files[loc.Name] = remote
		default:
			deploy.t.Fatalf("unknown location kind %q", loc.Kind)
		}
	}
	return stores, files
}

func (deploy *rig) applyProcessRuntime(maxProcs int, ffmpegRate string) {
	deploy.t.Helper()
	if maxProcs > 0 {
		prev := runtime.GOMAXPROCS(maxProcs)
		deploy.t.Cleanup(func() { runtime.GOMAXPROCS(prev) })
	}
	if ffmpegRate != "" && deploy.pacedRate != ffmpegRate {
		real := testenv.FFmpeg(deploy.t)
		dir := deploy.t.TempDir()
		script := "#!/bin/sh\nexec " + real + " -readrate " + ffmpegRate + " \"$@\"\n"
		if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte(script), 0o755); err != nil {
			deploy.t.Fatal(err)
		}
		deploy.t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		deploy.pacedRate = ffmpegRate
	}
}

func (deploy *rig) startAPIInProcess() string {
	deploy.t.Helper()
	t := deploy.t
	cfg := deploy.readConfig()
	pool := deploy.openPool(cfg)

	sealKey, err := base64.RawURLEncoding.DecodeString(deploy.envValue("JELLYSCALE_IDENTITY_SEAL_KEY"))
	if err != nil || len(sealKey) != 32 {
		t.Fatalf("invalid seal key in rig env: %v", err)
	}
	log := deploy.inProcessLogger()
	signIns, err := people.New(pool, people.Settings{
		Identity:      cfg.Identity,
		PublicAddress: cfg.PublicAddress,
		ClientSecret:  deploy.envValue("JELLYSCALE_IDENTITY_CLIENT_SECRET"),
		SealKey:       sealKey,
		Log:           log,
	})
	if err != nil {
		t.Fatal(err)
	}
	silence := cmp.Or(deploy.opts.silence, playbacks.Silence)
	svc := &playbacks.Service{
		Pool:         pool,
		Silence:      silence,
		AccountLimit: cfg.PlaybackAccountLimit,
		MaxPicture:   cfg.PlaybackMaxPicture,
		Making:       &transcode.Jobs{Pool: pool, SegmentsURI: cfg.Made, StoreFailing: playbacks.StoreFailing},
		Prepare:      cfg.Prepared(),
		PrepareHDR:   cfg.PreparedHDR(),
		JoinWait:     deploy.opts.joinWait,
		JoinTicks:    deploy.opts.joinTicks,
		Log:          log,
		WorkerAlive:  deploy.opts.workerAlive,
		LookBound:    deploy.opts.lookBound,
	}
	looked := &collection.Hub{Pool: pool, Log: log}
	svc.Look = playbacks.LookThroughStreams(pool, looked)
	deploy.apiService = svc
	server, err := contract.New(&contract.Dependencies{
		DB:            pool,
		People:        signIns,
		PublicAddress: cfg.PublicAddress,
		MaxPicture:    cfg.PlaybackMaxPicture,
		Playback:      svc,
		Log:           log,
	})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()

	ctx, cancel := context.WithCancel(context.Background())
	var bg sync.WaitGroup
	bg.Go(func() { looked.Run(ctx) })
	if deploy.opts.deleteEvery > 0 {
		bg.Add(1)
		go func() {
			defer bg.Done()
			ticker := time.NewTicker(deploy.opts.deleteEvery)
			defer ticker.Stop()
			for {
				_ = svc.DeleteOld(ctx)
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
				}
			}
		}()
	}

	httpServer, conns := contract.NewHTTPServer(server, contract.ServerLimits{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		bg.Wait()
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(conns.Wrap(listener)) }()
	t.Cleanup(func() {
		cancel()
		_ = httpServer.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("in-process api stopped: %v", err)
		}
		bg.Wait()
	})
	return "http://" + listener.Addr().String()
}

func (deploy *rig) startStreamInProcess() string {
	deploy.t.Helper()
	t := deploy.t
	cfg := deploy.readConfig()
	pool := deploy.openPool(cfg)
	stores, _ := deploy.openStores(cfg)

	silence := cmp.Or(deploy.opts.silence, playbacks.Silence)
	segmentHold := cmp.Or(deploy.opts.segmentHold, playbacks.Hold)
	sendProgress := cmp.Or(deploy.opts.sendProgress, 30*time.Second)

	log := deploy.inProcessLogger()
	replica := "stream-" + uuid.NewString()
	ctx, cancel := context.WithCancel(context.Background())
	hub := &transcode.Hub{Pool: pool, Log: log}
	var bg sync.WaitGroup
	bg.Add(2)
	go func() {
		defer bg.Done()
		hub.Run(ctx)
	}()
	go func() {
		defer bg.Done()
		transcode.Register(ctx, pool, log, replica, "stream", cfg.MadeFingerprint(), 0, transcode.LivenessHeartbeat())
	}()

	jobs := &transcode.Jobs{
		Pool:         pool,
		Segments:     stores[cfg.Made],
		SegmentsURI:  cfg.Made,
		Replica:      replica,
		Hub:          hub,
		Log:          log,
		StoreFailing: playbacks.StoreFailing,
		QueueTimeout: deploy.opts.queueTimeout,
	}
	svc := &playbacks.Service{
		Pool:       pool,
		Silence:    silence,
		Making:     jobs,
		Hold:       segmentHold,
		Recovery:   deploy.opts.recovery,
		Prepare:    cfg.Prepared(),
		PrepareHDR: cfg.PreparedHDR(),
		Log:        log,
	}
	looker := &collection.Looker{Pool: pool, Files: stores}
	svc.Look, svc.LookBound = looker.Look, deploy.opts.lookBound
	if !deploy.opts.deaf {
		bg.Go(func() { looker.Answer(ctx, replica, log) })
	}
	server, err := contract.New(&contract.Dependencies{
		DB:            pool,
		PublicAddress: cfg.PublicAddress,
		Role:          "stream",
		Stores:        stores,
		SendProgress:  sendProgress,
		Posters:       contract.NewPosterLimits(contract.PosterSends, contract.PosterWait),
		Playback:      svc,
		Log:           log,
		CountWindow:   deploy.opts.countWindow,
	})
	if err != nil {
		cancel()
		bg.Wait()
		t.Fatal(err)
	}
	server.Ready()

	httpServer, conns := contract.NewHTTPServer(server, contract.ServerLimits{
		WriteTimeout: deploy.opts.writeTimeout,
		MaxConns:     deploy.opts.maxConns,
		Role:         "stream",
	})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		cancel()
		bg.Wait()
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(conns.Wrap(listener)) }()
	t.Cleanup(func() {
		cancel()
		_ = httpServer.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("in-process stream stopped: %v", err)
		}
		bg.Wait()
	})
	address := "http://" + listener.Addr().String()
	deploy.streams = append(deploy.streams, address)
	return address
}

func (deploy *rig) startWorkerInProcess(opts workerOptions, scanAtStart bool) *inProcessWorker {
	deploy.t.Helper()
	t := deploy.t
	deploy.applyProcessRuntime(opts.maxProcs, opts.ffmpegRate)

	cfg := deploy.readConfig()
	pool := deploy.openPool(cfg)
	stores, filesByName := deploy.openStores(cfg)

	var films []collection.Location
	for _, loc := range cfg.Films() {
		films = append(films, collection.Location{Name: loc.Name, Files: filesByName[loc.Name]})
	}

	ctx, cancel := context.WithCancel(context.Background())
	node := transcode.WorkerNode{ID: uuid.NewString(), Made: cfg.MadeFingerprint(), Films: cfg.FilmsFingerprint()}
	if err := node.Register(ctx, pool); err != nil {
		cancel()
		t.Fatalf("register in-process worker: %v", err)
	}
	if scanAtStart {
		if _, err := collection.RequestAtStart(ctx, pool); err != nil {
			cancel()
			t.Fatalf("request scan at start: %v", err)
		}
	}

	scratch := t.TempDir()
	log := deploy.inProcessLogger()
	hub := &transcode.Hub{Pool: pool, Log: log}
	memBudget := int64(64 << 30)
	if opts.memory > 0 {
		memBudget = opts.memory
	}
	w := &transcode.Worker{
		ID:          node.ID,
		Pool:        pool,
		Sources:     &library.Sources{Pool: pool, Made: cfg.Made},
		Segments:    stores[cfg.Made],
		SegmentsURI: cfg.Made,
		Hub:         hub,
		Log:         log,
		Scratch:     scratch,
		Cores:       opts.cores,
		Kernel:      cmp.Or(opts.kernel, transcode.Kernel(referenceCPU{transcode.SystemKernel()})),
		// Budgets of their own, so that what a check admits is the same on any host.
		MemoryBudget:  memBudget,
		ScratchBudget: 1 << 40,
		Locations:     node.Films,
		NoAssetSweep:  true,
		Pictures:      opts.pictures,
		SweepEvery:    opts.sweepEvery,
		Budget:        cfg.MadeBudget,
		Prepare:       cfg.Prepared(),
		PrepareHDR:    cfg.PreparedHDR(),
		Media: func(name string) (store.Store, error) {
			files, ok := stores[name]
			if !ok {
				return nil, fmt.Errorf("no location is called %s", name)
			}
			return files, nil
		},
	}

	disagree := func(ctx context.Context, tx pgx.Tx) (bool, error) {
		return transcode.FilmsDisagree(ctx, tx, node.Films)
	}
	scanner := &collection.Scanner{Pool: pool, Locations: films, Worker: node.ID, Out: io.Discard, Disagree: disagree}
	readers := &collection.Reader{Pool: pool, Locations: films, Worker: node.ID, Disagree: disagree}

	done := make(chan struct{})
	go func() {
		defer close(done)
		var wg sync.WaitGroup
		wg.Add(5)
		go func() { defer wg.Done(); w.RunSubtitles(ctx) }()
		go func() { defer wg.Done(); readers.Run(ctx) }()
		go func() { defer wg.Done(); scanner.Run(ctx) }()
		go func() { defer wg.Done(); hub.Run(ctx) }()
		go func() { defer wg.Done(); w.Present(ctx, "worker", node.Made, transcode.LivenessHeartbeat()) }()
		w.Run(ctx)
		wg.Wait()
		leaving, leaveCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer leaveCancel()
		_ = node.Remove(leaving, pool)
	}()

	handle := &inProcessWorker{t: t, cancel: cancel, done: done}
	t.Cleanup(handle.Terminate)

	servertest.WaitUntil(t, "the in-process worker to hold its lock", func() bool {
		return deploy.count(`SELECT count(*) FROM transcode_nodes WHERE id = $1 AND locked`, node.ID) == 1
	})
	return handle
}

// referenceCPU is the machine's kernel with its CPUs probed at the reference's speed, so a worker of the rig starts at its
// CPUs counted whole, as GOMAXPROCS sets them, and what a check admits is the same on any runner.
type referenceCPU struct{ transcode.Kernel }

// Probe reads inside the reference's 0.497 to 0.570.
func (referenceCPU) Probe(context.Context) (float64, string, error) { return 0.5, "the rig's", nil }

// Rehearse is fixed too, or a slow runner would be refused the 4K tone maps a fast one is given.
func (referenceCPU) Rehearse(context.Context) (float64, error) { return 3, nil }
