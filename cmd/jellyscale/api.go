package main

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
)

// databaseWait bounds a start-up that a Postgres accepting connections but
// never answering would otherwise hold open.
const databaseWait = 5 * time.Second

func runAPI(args []string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			fmt.Printf("Not started: a crash at %s. Report it with its location.\n", crashSite())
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
	password, err := config.Password()
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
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

	settings := db.Settings{
		Host:     cfg.Database.Host,
		Port:     cfg.Database.Port,
		Name:     cfg.Database.Name,
		User:     cfg.Database.User,
		Password: password,
		TLS:      cfg.Database.TLS,
		CAFile:   cfg.Database.CAFile,
	}
	ctx, cancel := context.WithTimeout(context.Background(), databaseWait)
	defer cancel()
	pool, err := db.Open(ctx, settings)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	dependencies.DB = pool

	server.Ready()
	fmt.Printf("Ready: jellyscale api, contract versions %s.\n", server.Versions())
	if err := <-serveErrors; err != nil {
		fmt.Printf("Not started: an unexpected error at %s while listening on %s. Report it with its location.\n", location(), cfg.Listen)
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

// location names where a serving failure was handled.
func location() string {
	_, file, line, ok := runtime.Caller(1)
	if !ok {
		return "an unknown location"
	}
	return fmt.Sprintf("%s:%d", filepath.Base(file), line)
}

// crashSite names the file and line of the first frame outside this recovery.
func crashSite() string {
	var programCounter [16]uintptr
	count := runtime.Callers(2, programCounter[:])
	frames := runtime.CallersFrames(programCounter[:count])
	for {
		frame, ok := frames.Next()
		if !ok {
			return "an unknown location"
		}
		file := filepath.Base(frame.File)
		if strings.HasPrefix(frame.Function, "runtime.") || (file == "api.go" && strings.HasSuffix(frame.Function, ".func1")) {
			continue
		}
		return fmt.Sprintf("%s:%d", file, frame.Line)
	}
}
