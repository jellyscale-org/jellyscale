package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"os"
	"strings"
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
	dependencies := &contract.Dependencies{PublicAddress: cfg.PublicAddress}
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
	httpServer.ErrorLog = log.New(serverErrors{}, "", 0)
	serveErrors := make(chan error, 1)
	go func() { serveErrors <- httpServer.Serve(connPool.Wrap(listener)) }()

	pool, err := db.Open(context.Background(), databaseSettings(cfg, password))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	dependencies.DB = pool
	signIns, err := people.New(pool, people.Settings{
		Identity:      cfg.Identity,
		PublicAddress: cfg.PublicAddress,
		ClientSecret:  clientSecret,
		SealKey:       sealKey,
		ProfileLimit:  cfg.PeopleProfileLimit,
	})
	if err != nil {
		fmt.Printf("Not started: an unexpected error at %s. Report it with its location.\n", contract.Location())
		os.Exit(1)
	}
	dependencies.People = signIns
	playbacks := playService(cfg, pool)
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

	serveMetrics(context.Background(), cfg, pool, append(transcode.Collectors(), discoveryHints)...)

	fillSortFacts(context.Background(), pool)
	fillTrackLanguages(context.Background(), pool)
	server.Ready()
	go signIns.CheckSignIns(context.Background())
	go deleteOldPlaybacks(playbacks, time.Hour)
	fmt.Printf("Ready: jellyscale api, contract versions %s.\n", server.Versions())
	if err := <-serveErrors; err != nil {
		fmt.Printf("Not started: an unexpected error at %s while listening on %s. Report it with its location.\n", contract.Location(), cfg.Listen)
		os.Exit(1)
	}
}

// deleteOldPlaybacks deletes, every interval, the records of playbacks that
// ended over playback.Keep ago. Every api replica runs it: one DELETE, so two at
// once only find less to delete.
func deleteOldPlaybacks(playbacks *playback.Service, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	// The first run is at once, so a replica that restarts often still deletes.
	for ; ; <-ticker.C {
		err := playbacks.DeleteOld(context.Background())
		if err != nil {
			slog.Warn("Old playback records could not be deleted; they are tried again at the next interval", "reason", databaseFailure(err))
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
	return &playback.Service{Pool: pool, Silence: playback.Silence, Log: slog.Default(), AccountLimit: cfg.PlaybackAccountLimit,
		Prepare: cfg.Prepared(), PrepareHDR: cfg.PreparedHDR(),
		Making: &transcode.Jobs{Pool: pool, SegmentsURI: cfg.Made, StoreFailing: playback.StoreFailing}}
}
