package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/store"
	"jellyscale/internal/transcode"
)

const removeBound = 5 * time.Second

// runWorker starts the worker role, which scans the films locations and makes
// what playbacks convert.
func runWorker(args []string) {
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
	cores := coresSeam()
	var films []collection.Location
	for _, location := range cfg.Films() {
		films = append(films, collection.Location{Name: location.Name, Files: opened[location.Name]})
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	pool, err := db.Open(ctx, databaseSettings(cfg, password))
	if err != nil {
		refuse(err.Error())
	}
	fillTrackLanguages(ctx, pool)
	node := transcode.WorkerNode{ID: uuid.NewString(), Made: cfg.MadeFingerprint(), Films: cfg.FilmsFingerprint()}
	err = node.Register(ctx, pool)
	if errors.Is(err, transcode.ErrOtherMadeLocation) {
		refuse(err.Error())
	}
	if err != nil {
		refuse("Not started: the worker could not be recorded in the database. Check Postgres, then start again.")
	}
	queued, err := collection.RequestAtStart(ctx, pool)
	if err != nil {
		refuse("Not started: the scan at start could not be queued. Check Postgres, then start again.")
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
	making := make(chan struct{})
	go func() {
		defer close(making)
		runMaking(ctx, pool, cfg.Made, node, opened, cores)
	}()
	scanner.Run(ctx)
	<-reading
	<-making

	leaving, cancel := context.WithTimeout(context.Background(), removeBound)
	defer cancel()
	if err := node.Remove(leaving, pool); err != nil {
		slog.Warn("the stopping worker stays recorded until it is found silent")
	}
}

// runMaking makes what playbacks convert until ctx ends: it keeps the worker's
// place among the workers, and claims and runs jobs while it holds it.
func runMaking(ctx context.Context, pool *pgxpool.Pool, made string, node transcode.WorkerNode, opened map[string]answering, cores float64) {
	// Shared by the workers of a host, so that one reclaims the folder of another that was killed.
	scratch := filepath.Join(os.TempDir(), "jellyscale-scratch")
	if err := os.MkdirAll(scratch, 0o700); err != nil {
		refuse(fmt.Sprintf("Not started: a working folder could not be made: %s.", err))
	}
	hub := &transcode.Hub{Pool: pool, Log: slog.Default()}
	worker := &transcode.Worker{ID: node.ID, Pool: pool, Sources: &library.Sources{Pool: pool, Made: made},
		Segments: opened[made], SegmentsURI: made, Hub: hub, Log: slog.Default(), Scratch: scratch, Cores: cores, Locations: node.Films,
		// shortcut: nothing made is removed, since a sweep's delete can outlive its lock and take a segment
		// a viewer is being sent; turn the sweep on once that is fixed.
		NoSweep: true,
		Media: func(name string) (store.Store, error) {
			files, ok := opened[name]
			if !ok {
				return nil, fmt.Errorf("no location is called %s", name)
			}
			return files, nil
		}}
	var running sync.WaitGroup
	running.Add(2)
	go func() {
		defer running.Done()
		hub.Run(ctx)
	}()
	go func() {
		defer running.Done()
		worker.Present(ctx, "worker", node.Made, transcode.LivenessHeartbeat())
	}()
	worker.Run(ctx)
	running.Wait()
}

// coresSeam is a check's seam: the most cores the worker counts, below the
// CPUs it may use. Unset, it counts those CPUs.
func coresSeam() float64 {
	value, set := os.LookupEnv("JELLYSCALE_TEST_WORKER_CORES")
	if !set {
		return 0
	}
	cores, err := strconv.ParseFloat(value, 64)
	if err != nil || cores <= 0 {
		refuse("Not started: JELLYSCALE_TEST_WORKER_CORES is not a positive number.")
	}
	return cores
}
