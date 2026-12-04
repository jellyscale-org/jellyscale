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

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/people"
	"jellyscale/internal/safelog"
)

func runAPI(args []string) {
	var ready bool
	defer func() {
		if recovered := recover(); recovered != nil {
			location := contract.CrashLocation()
			cause := safelog.PanicCause(recovered)
			frames := safelog.CrashFrames()
			if ready {
				slog.Error("the api process crashed", "location", location, "crash", cause, "stack", frames)
				os.Exit(1)
			}
			printStartCrash("Not started", location, cause, frames)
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
	configureLogs(cfg)
	password, passwordErr := config.Password()
	clientSecret, sealKey, secretsErr := config.IdentitySecrets()
	if err := errors.Join(passwordErr, secretsErr); err != nil {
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
	})
	if err != nil {
		fmt.Println("Not started: JELLYSCALE_IDENTITY_SEAL_KEY could not be used as a seal key. Check its length.")
		os.Exit(1)
	}
	dependencies.People = signIns

	fillSortFacts(context.Background(), pool)
	select {
	case err := <-serveErrors:
		if err != nil {
			fmt.Printf("Not started: cannot listen on %s: %s.\n", cfg.Listen, safelog.Cause(err))
			os.Exit(1)
		}
	default:
	}
	server.Ready()
	ready = true
	go signIns.CheckSignIns(context.Background())
	fmt.Printf("Ready: jellyscale api, contract versions %s.\n", server.Versions())
	if err := <-serveErrors; err != nil {
		slog.Error("the HTTP listener stopped", "listen", cfg.Listen, "detail", safelog.Cause(err))
		os.Exit(1)
	}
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
	contract.LogFailureDetail("api", "an unexpected error at "+contract.Location(), safelog.HTTPServerError(data))
	return len(data), nil
}
