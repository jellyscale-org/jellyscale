package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/playback"
	"jellyscale/internal/store"
	"jellyscale/internal/transcode"
)

// sendProgress is how long a send may go without the client taking a byte.
const sendProgress = 30 * time.Second

// streamOpenFiles is the fewest open files the stream role starts with: every
// send holds a connection and a file or a store connection.
const streamOpenFiles = 4096

// checkOpenFiles refuses to start below streamOpenFiles. It reads the hard
// limit: Go raises the soft limit to it at start.
func checkOpenFiles() {
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		refuse(fmt.Sprintf("Not started: the open-file limit could not be read: %s.", err))
	}
	if limit.Max < streamOpenFiles {
		refuse(fmt.Sprintf("Not started: the open-file limit is %d; jellyscale stream needs 4,096.", limit.Max))
	}
}

// runStream starts the stream role, which sends films' bytes. It starts like the
// worker: its configuration refused in one run, its locations asked and
// reported, Postgres opened, and only then ready.
func runStream(args []string) {
	defer reportCrash()
	clearPostgresEnv()
	checkOpenFiles()

	path := configFlag(args)
	cfg := readConfig(path)
	password := databasePassword()
	credentials, problems := checkLocations(path, cfg)
	if len(problems) > 0 {
		refuse(problems...)
	}
	opened, _ := askLocations(cfg, credentials)
	stores := map[string]store.Store{}
	for name, files := range opened {
		stores[name] = files
	}
	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stopSignals()
	bgCtx, cancelBG := context.WithCancel(context.Background())
	defer cancelBG()

	reqCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()

	limits := contract.ServerLimits{WriteTimeout: contract.DefaultWriteTimeout,
		MaxConns: contract.DefaultMaxConns, Role: "stream"}

	posters := contract.NewPosterLimits(contract.PosterSends, contract.PosterWait)
	dependencies := &contract.Dependencies{PublicAddress: cfg.PublicAddress, Role: "stream", Stores: stores, Made: cfg.Made,
		SendProgress: sendProgress, Posters: posters}
	server, err := contract.New(dependencies)
	if err != nil {
		refuse(fmt.Sprintf("Not started: %s.", err))
	}
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		refuse(fmt.Sprintf("Not started: cannot listen on %s: %s.", cfg.Listen, config.PlainReason(err)))
	}
	fmt.Printf("Listening on %s.\n", listener.Addr())
	httpServer, connPool := contract.NewHTTPServer(server, limits)
	httpServer.BaseContext = func(net.Listener) context.Context { return reqCtx }
	httpServer.ErrorLog = log.New(serverErrors{}, "", 0)
	serveErrors := make(chan error, 1)
	go func() { serveErrors <- httpServer.Serve(connPool.Wrap(listener)) }()

	pool, err := db.Open(sigCtx, databaseSettings(cfg, password))
	if err != nil {
		if sigCtx.Err() != nil {
			stopSignals()
			drainAndStop(server, httpServer, cancelRequests, serveErrors, func(context.Context) {})
			return
		}
		refuse(err.Error())
	}
	dependencies.DB = pool
	hub := &transcode.Hub{Pool: pool, Log: slog.Default()}
	var bg sync.WaitGroup
	bg.Go(func() { hub.Run(bgCtx) })
	// Seen among the roles that send segments, so that a made location that
	// differs from the workers' refuses conversions plainly.
	replica := "stream-" + uuid.NewString()
	bg.Go(func() {
		transcode.Register(bgCtx, pool, slog.Default(), replica, "stream", cfg.MadeFingerprint(), 0, transcode.LivenessHeartbeat())
	})
	jobs := &transcode.Jobs{Pool: pool, Segments: stores[cfg.Made], SegmentsURI: cfg.Made, Replica: replica, Hub: hub, Log: slog.Default(), StoreFailing: playback.StoreFailing}
	playbacks := &playback.Service{Pool: pool, Silence: playback.Silence, Making: jobs, Log: slog.Default(),
		Prepare: cfg.Prepared(), PrepareHDR: cfg.PreparedHDR(), Hold: playback.Hold}
	looker := &collection.Looker{Pool: pool, Files: stores}
	playbacks.Look = looker.Look
	bg.Go(func() { looker.Answer(bgCtx, replica, slog.Default()) })
	dependencies.Playback = playbacks
	streamCollectors := append(append(store.Collectors(), transcode.Collectors()...), transcode.StreamCollectors()...)
	stopMetrics := serveMetrics(context.Background(), cfg, pool, streamCollectors...)

	if sigCtx.Err() != nil {
		stopSignals()
		drainAndStop(server, httpServer, cancelRequests, serveErrors, func(cleanupCtx context.Context) {
			stopMetrics(cleanupCtx)
			cancelBG()
			waitBounded(cleanupCtx, "background tasks", bg.Wait)
			playbacks.Close(cleanupCtx)
			waitBounded(cleanupCtx, "closing Postgres pool", pool.Close)
		})
		return
	}
	server.Ready()
	fmt.Println("Ready: jellyscale stream.")
	select {
	case err := <-serveErrors:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			refuse(fmt.Sprintf("Not started: an unexpected error at %s while listening on %s. Report it with its location.", contract.Location(), cfg.Listen))
		}
	case <-sigCtx.Done():
		stopSignals()
		drainAndStop(server, httpServer, cancelRequests, serveErrors, func(cleanupCtx context.Context) {
			stopMetrics(cleanupCtx)
			cancelBG()
			waitBounded(cleanupCtx, "background tasks", bg.Wait)
			playbacks.Close(cleanupCtx)
			waitBounded(cleanupCtx, "closing Postgres pool", pool.Close)
		})
	}
}
