package main

import (
	"context"
	"fmt"
	"log"
	"log/slog"
	"net"
	"syscall"
	"time"

	"github.com/google/uuid"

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
	limits := contract.ServerLimits{WriteTimeout: contract.DefaultWriteTimeout,
		MaxConns: contract.DefaultMaxConns, Role: "stream"}

	posters := contract.NewPosterLimits(contract.PosterSends, contract.PosterWait)
	dependencies := &contract.Dependencies{PublicAddress: cfg.PublicAddress, Role: "stream", Stores: stores,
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
	httpServer.ErrorLog = log.New(serverErrors{}, "", 0)
	serveErrors := make(chan error, 1)
	go func() { serveErrors <- httpServer.Serve(connPool.Wrap(listener)) }()

	pool, err := db.Open(context.Background(), databaseSettings(cfg, password))
	if err != nil {
		refuse(err.Error())
	}
	dependencies.DB = pool
	hub := &transcode.Hub{Pool: pool, Log: slog.Default()}
	go hub.Run(context.Background())
	// Seen among the roles that send segments, so that a made location that
	// differs from the workers' refuses conversions plainly.
	replica := "stream-" + uuid.NewString()
	go transcode.Register(context.Background(), pool, slog.Default(), replica, "stream", cfg.MadeFingerprint(), 0, transcode.LivenessHeartbeat())
	jobs := &transcode.Jobs{Pool: pool, Segments: stores[cfg.Made], SegmentsURI: cfg.Made, Replica: replica, Hub: hub, Log: slog.Default(), StoreFailing: playback.StoreFailing}
	dependencies.Playback = &playback.Service{Pool: pool, Silence: playback.Silence, Making: jobs, Log: slog.Default(),
		Prepare: cfg.Prepared(), PrepareHDR: cfg.PreparedHDR(), Hold: playback.Hold, StoreFailing: playback.StoreFailing}
	serveMetrics(context.Background(), cfg, pool, append(store.Collectors(), transcode.Collectors()...)...)

	server.Ready()
	fmt.Println("Ready: jellyscale stream.")
	if err := <-serveErrors; err != nil {
		refuse(fmt.Sprintf("Not started: an unexpected error at %s while listening on %s. Report it with its location.", contract.Location(), cfg.Listen))
	}
}
