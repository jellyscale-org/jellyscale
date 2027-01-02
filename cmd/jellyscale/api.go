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
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/people"
	"jellyscale/internal/playback"
	"jellyscale/internal/remotehint"
	"jellyscale/internal/store"
	"jellyscale/internal/transcode"
)

const (
	// drainPropagationDelay keeps the HTTP listener open briefly after /readyz
	// flips to 503 so load balancers and proxies stop routing new traffic before
	// Shutdown closes the listener. With shutdownDrainTimeout (20s) and
	// removeBound (5s), worst-case shutdown fits inside
	// terminationGracePeriodSeconds (40s).
	drainPropagationDelay = 5 * time.Second
	shutdownDrainTimeout  = 20 * time.Second
)

func runAPI(args []string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			fmt.Printf("Not started: a crash at %s. Report it with its location.\n", contract.CrashLocation())
			os.Exit(1)
		}
	}()
	clearPostgresEnv()

	path := configFlag(args)
	cfg, err := config.Read(path)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	password, passwordErr := config.Password()
	clientSecret, sealKey, secretsErr := config.IdentitySecrets()
	discoveryToken, discoveryErr := config.DiscoveryHintToken()
	if err := errors.Join(passwordErr, secretsErr, discoveryErr); err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	sigCtx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stopSignals()
	bgCtx, cancelBG := context.WithCancel(context.Background())
	defer cancelBG()

	reqCtx, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()

	dependencies := &contract.Dependencies{PublicAddress: cfg.PublicAddress, MaxPicture: cfg.PlaybackMaxPicture}
	server, err := contract.New(dependencies)
	if err != nil {
		fmt.Printf("Not started: %s.\n", err)
		os.Exit(1)
	}

	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		fmt.Printf("Not started: cannot listen on %s: %s.\n", cfg.Listen, config.PlainReason(err))
		os.Exit(1)
	}
	fmt.Printf("Listening on %s.\n", listener.Addr())

	httpServer, connPool := contract.NewHTTPServer(server, contract.ServerLimits{})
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
		fmt.Println(err)
		os.Exit(1)
	}
	dependencies.DB = pool
	dependencies.ChapterLocations = cfg.ChapterPictured()
	signIns, err := people.New(pool, people.Settings{
		Identity:              cfg.Identity,
		PublicAddress:         cfg.PublicAddress,
		ClientSecret:          clientSecret,
		SealKey:               sealKey,
		ProfileLimit:          cfg.PeopleProfileLimit,
		NewAccountsSeeNothing: cfg.PeopleNewAccountsSeeNothing,
		ActivePlayback: func(ctx context.Context, deviceID string) (bool, error) {
			return playback.DevicePlaying(ctx, pool, deviceID)
		},
		EndDevicePlaybacks: func(ctx context.Context, deviceID, reason string) error {
			return playback.EndForDevice(ctx, pool, deviceID, playback.Refusal(reason))
		},
		EndProfilePlaybacks: func(ctx context.Context, profileID, reason string) error {
			return playback.EndForProfile(ctx, pool, profileID, playback.Refusal(reason))
		},
	})
	if err != nil {
		fmt.Printf("Not started: an unexpected error at %s. Report it with its location.\n", contract.Location())
		os.Exit(1)
	}
	dependencies.People = signIns
	playbacks := playService(cfg, pool)
	// This role has no films: a stream replica looks at a file Play is about to use.
	looked := &collection.Hub{Pool: pool, Log: slog.Default()}
	playbacks.Look = playback.LookThroughStreams(pool, looked)
	dependencies.Playback = playbacks
	var made store.Store
	var madeLocation string
	for _, location := range cfg.Locations {
		if location.Name != cfg.Made {
			continue
		}
		credentials, problems := config.LocationCredentials([]config.Location{location})
		if len(problems) > 0 {
			slog.Warn("made location credentials are not set for api; manual match artwork downloads will be deferred to worker", "location", location.Name)
			break
		}
		opened, err := openLocation(location, cfg.Made, credentials[location.Name])
		if err != nil {
			slog.Warn("made location could not be opened by api; manual match artwork downloads will be deferred to worker", "location", location.Name, "reason", config.PlainReason(err))
			break
		}
		made = opened
		madeLocation = cfg.Made
		playbacks.Making.Segments = made
		break
	}
	dependencies.Match = &collection.MatchService{
		Pool:         pool,
		Made:         made,
		MadeLocation: madeLocation,
		Key:          config.TMDBKey(),
		Language:     cfg.EffectiveMetadataLanguage(),
		SealKey:      sealKey,
		Log:          slog.Default(),
	}
	scanInterval, scanEnabled := cfg.EffectiveScanInterval()
	filmNames := make([]string, 0, len(cfg.Films()))
	for _, loc := range cfg.Films() {
		filmNames = append(filmNames, loc.Name)
	}
	discoveryHints := remotehint.New(remotehint.Config{
		Pool:           pool,
		Token:          discoveryToken,
		Locations:      filmNames,
		ScanInterval:   scanInterval,
		ScheduledScans: scanEnabled,
		Log:            slog.Default(),
	})
	dependencies.OperatorDiscovery = discoveryHints

	stopMetrics := serveMetrics(context.Background(), cfg, pool, append(transcode.Collectors(), discoveryHints)...)

	fillSortFacts(sigCtx, pool)
	fillTrackLanguages(sigCtx, pool)
	if sigCtx.Err() != nil {
		stopSignals()
		drainAndStop(server, httpServer, cancelRequests, serveErrors, func(cleanupCtx context.Context) {
			stopMetrics(cleanupCtx)
			cancelBG()
			playbacks.Close(cleanupCtx)
			waitBounded(cleanupCtx, "closing Postgres pool", pool.Close)
		})
		return
	}
	server.Ready()
	var bg sync.WaitGroup
	bg.Go(func() { looked.Run(bgCtx) })
	bg.Go(func() { signIns.CheckSignIns(bgCtx) })
	bg.Go(func() {
		keepDoing(bgCtx, time.Hour, playbacks.DeleteOld, "Old playback records could not be deleted; they are tried again at the next interval")
	})
	bg.Go(func() {
		keepDoing(bgCtx, 15*time.Second, playbacks.EndSilent, "Silent playbacks could not be ended; they are tried again at the next interval")
	})
	fmt.Printf("Ready: jellyscale api, contract versions %s.\n", server.Versions())
	select {
	case err := <-serveErrors:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			fmt.Printf("Not started: an unexpected error at %s while listening on %s. Report it with its location.\n", contract.Location(), cfg.Listen)
			os.Exit(1)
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

// drainAndStop flips readiness probes (/readyz) to 503 immediately, keeps the
// listener open briefly for endpoint propagation if the server was ready,
// drains in-flight HTTP requests within shutdownDrainTimeout (cancelling
// request contexts and closing active connections if drain times out), and then
// runs cleanup under a bounded removeBound context.
func drainAndStop(server *contract.Server, httpServer *http.Server, cancelRequests context.CancelFunc, serveErrors <-chan error, cleanup func(context.Context)) {
	drainAndStopWith(server, httpServer, cancelRequests, serveErrors, drainPropagationDelay, shutdownDrainTimeout, removeBound, cleanup)
}

func drainAndStopWith(server *contract.Server, httpServer *http.Server, cancelRequests context.CancelFunc, serveErrors <-chan error, delay, drainTimeout, cleanupTimeout time.Duration, cleanup func(context.Context)) {
	wasReady := server.IsReady()
	server.NotReady()
	var serveErr error
	var serveDone bool
	if wasReady && delay > 0 {
		slog.Info("stopping: draining traffic", "delay", delay.String(), "timeout", drainTimeout.String())
		timer := time.NewTimer(delay)
		select {
		case <-timer.C:
		case err := <-serveErrors:
			timer.Stop()
			serveErr = err
			serveDone = true
		}
	}
	if !serveDone {
		drainCtx, cancelDrain := context.WithTimeout(context.Background(), drainTimeout)
		defer cancelDrain()
		if err := httpServer.Shutdown(drainCtx); err != nil {
			slog.Warn("stopping: HTTP server drain ended before all requests finished", "error", err)
			cancelRequests()
			_ = httpServer.Close()
		}
		serveErr = <-serveErrors
	}
	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		slog.Error("stopping: HTTP listener ended unexpectedly", "error", serveErr)
	}
	cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancelCleanup()
	cleanup(cleanupCtx)
}

func waitBounded(ctx context.Context, what string, fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-ctx.Done():
		slog.Warn("stopping: timed out waiting for cleanup", "step", what)
	}
}

// keepDoing runs a chore over the playback records at once and then every
// interval. Every api replica runs each: they are one statement, so two at once
// only find less to do.
func keepDoing(ctx context.Context, every time.Duration, chore func(context.Context) error, failed string) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	// The first run is at once, so a replica that restarts often still runs it.
	for {
		if err := chore(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Warn(failed, "reason", databaseFailure(err))
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// databaseFailure says in fixed words why a statement failed: library text is
// never logged.
func databaseFailure(err error) string {
	var refused *pgconn.PgError
	switch {
	case errors.As(err, &refused):
		return "Postgres refused it with SQLSTATE " + refused.Code
	case errors.Is(err, context.DeadlineExceeded):
		return "Postgres did not answer in time"
	}
	return "Postgres could not be reached"
}

func configFlag(args []string) string {
	for index := 0; index < len(args); index++ {
		if args[index] != "--config" {
			continue
		}
		if index+1 < len(args) {
			return args[index+1]
		}
		break
	}
	fmt.Println("Not started: name the configuration file with --config.")
	os.Exit(1)
	return ""
}

func databaseSettings(cfg config.Config, password string) db.Settings {
	return db.Settings{
		Host:     cfg.Database.Host,
		Port:     cfg.Database.Port,
		Name:     cfg.Database.Name,
		User:     cfg.Database.User,
		Password: password,
		TLS:      cfg.Database.TLS,
		CAFile:   cfg.Database.CAFile,
	}
}

// clearPostgresEnv keeps the settings of libpq and pgx from becoming the
// server's settings: only the configuration file and the one secret count.
func clearPostgresEnv() {
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "PG") {
			name, _, _ := strings.Cut(entry, "=")
			os.Unsetenv(name)
		}
	}
}

// serverErrors turns the HTTP server's own error lines into an event the
// design names. Their library text and their request text are never printed.
type serverErrors struct{}

func (serverErrors) Write(data []byte) (int, error) {
	contract.LogFailure("api", "an unexpected error at "+contract.Location())
	return len(data), nil
}

// playService is Playback as this role runs it. A dry run builds it the same,
// so it decides as a Play here does.
func playService(cfg config.Config, pool *pgxpool.Pool) *playback.Service {
	filmLocs := cfg.Films()
	prepLocs := make([]collection.Location, 0, len(filmLocs))
	for _, loc := range filmLocs {
		prepLocs = append(prepLocs, collection.Location{
			Name:             loc.Name,
			Kind:             loc.Kind,
			PrepareSubtitles: loc.EffectivePrepareSubtitles(),
		})
	}
	return &playback.Service{Pool: pool, Silence: playback.Silence, Log: slog.Default(), AccountLimit: cfg.PlaybackAccountLimit,
		MaxPicture: cfg.PlaybackMaxPicture,
		Prepare:    cfg.Prepared(), PrepareHDR: cfg.PreparedHDR(),
		SubtitlePrepLocations: prepLocs, MadeBudget: cfg.MadeBudget,
		Making: &transcode.Jobs{Pool: pool, SegmentsURI: cfg.Made, StoreFailing: playback.StoreFailing}}
}
