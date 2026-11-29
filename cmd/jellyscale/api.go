package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
)

func runAPI(args []string) {
	defer reportCrash()
	clearPostgresEnv()

	cfg := readConfig(configFlag(args))
	password := databasePassword()
	dependencies := &contract.Dependencies{}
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

	httpServer := &http.Server{
		Handler:           server,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		ErrorLog:          log.New(serverErrors{}, "", 0),
	}
	serveErrors := make(chan error, 1)
	go func() { serveErrors <- httpServer.Serve(listener) }()

	pool, err := db.Open(context.Background(), databaseSettings(cfg, password))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	dependencies.DB = pool

	server.Ready()
	fmt.Printf("Ready: jellyscale api, contract versions %s.\n", server.Versions())
	if err := <-serveErrors; err != nil {
		fmt.Printf("Not started: an unexpected error at %s while listening on %s. Report it with its location.\n", contract.Location(), cfg.Listen)
		os.Exit(1)
	}
}

// reportCrash names where a role or a command crashed. Only a deferred call of
// it recovers.
func reportCrash() {
	if recovered := recover(); recovered != nil {
		fmt.Printf("Not started: a crash at %s. Report it with its location.\n", contract.CrashLocation())
		os.Exit(1)
	}
}

func readConfig(path string) config.Config {
	cfg, err := config.Read(path)
	if err != nil {
		refuse(err.Error())
	}
	return cfg
}

func databasePassword() string {
	password, err := config.Password()
	if err != nil {
		refuse(err.Error())
	}
	return password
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

// refuse prints why nothing started, one line for each problem, and exits.
func refuse(lines ...string) {
	fmt.Println(strings.Join(lines, "\n"))
	os.Exit(1)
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
