package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/safelog"
	"jellyscale/internal/transcode"
)

const (
	// reportEvery is how often a worker says it is still running.
	reportEvery = 5 * time.Second
	removeBound = 5 * time.Second
)

// runWorker starts the worker role, which scans the films locations.
func runWorker(args []string) {
	var cfg config.Config
	defer reportCrash(&cfg)
	clearPostgresEnv()

	path := configFlag(args)
	cfg = readConfig(path)
	password := databasePassword()
	credentials, problems := checkLocations(path, cfg)
	configureLogs(cfg, append([]string{password}, locationSecrets(credentials)...)...)
	if len(problems) > 0 {
		refuse(problems...)
	}
	opened, _ := askLocations(cfg, credentials)
	var films []collection.Location
	for _, location := range cfg.Films() {
		films = append(films, collection.Location{Name: location.Name, Files: opened[location.Name]})
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	pool, err := db.Open(ctx, databaseSettings(cfg, password))
	if err != nil {
		logStartDetail(cfg, "could not open the database", db.Underlying(err))
		refuse(err.Error())
	}
	node := transcode.WorkerNode{ID: uuid.NewString(), Made: cfg.MadeFingerprint(), Films: cfg.FilmsFingerprint()}
	err = node.Register(ctx, pool)
	if errors.Is(err, transcode.ErrOtherMadeLocation) {
		refuse(err.Error())
	}
	if err != nil {
		logStartDetail(cfg, "could not record the worker in the database", err)
		refuse(db.StepRefusal(err, "recording the worker in the database", contract.Location()))
	}
	reporting := make(chan struct{})
	go func() {
		defer close(reporting)
		keepReporting(ctx, pool, node)
	}()
	queued, err := collection.RequestAtStart(ctx, pool)
	if err != nil {
		logStartDetail(cfg, "could not queue the scan at start", err)
		refuse(db.StepRefusal(err, "queueing the scan at start", contract.Location()))
	}
	fmt.Println(queued)
	fmt.Println("Ready: jellyscale worker.")

	disagree := func(ctx context.Context, tx pgx.Tx) (bool, error) {
		return transcode.FilmsDisagree(ctx, tx, node.Films)
	}
	scanner := &collection.Scanner{Pool: pool, Locations: films, Worker: node.ID, Out: os.Stdout, Disagree: disagree}
	readers := &collection.Reader{Pool: pool, Locations: films, Worker: node.ID, Disagree: disagree}
	reading := make(chan struct{})
	go func() {
		defer close(reading)
		readers.Run(ctx)
	}()
	scanner.Run(ctx)
	<-reading

	<-reporting
	leaving, cancel := context.WithTimeout(context.Background(), removeBound)
	defer cancel()
	if err := node.Remove(leaving, pool); err != nil {
		slog.Warn("the stopping worker stays recorded until it is found silent", "detail", safelog.Detail(err))
	}
}

// keepReporting says the worker is running until ctx ends.
func keepReporting(ctx context.Context, pool *pgxpool.Pool, node transcode.WorkerNode) {
	ticker := time.NewTicker(reportEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := node.Renew(ctx, pool); err != nil && ctx.Err() == nil {
			slog.Warn("the worker could not say it is running", "detail", safelog.Detail(err))
		}
	}
}
