package main

import (
	"context"
	"fmt"
	"os"
	"slices"

	"jellyscale/internal/collection"
	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/transcode"
)

// runScanRequest queues a scan. It calls no running server.
func runScanRequest(args []string) {
	defer reportCrash()
	clearPostgresEnv()

	path := configFlag(args)
	cfg := readConfig(path)
	configureLogs(cfg)
	password := databasePassword()
	if len(cfg.Locations) == 0 {
		refuse(config.NoLocations(path)...)
	}
	gone := goneFlags(args, cfg.Films())
	ctx := context.Background()
	pool, err := db.OpenMigrated(ctx, databaseSettings(cfg, password))
	if err != nil {
		refuse(err.Error())
	}
	defer pool.Close()
	queued, err := collection.Request(ctx, pool, gone)
	if err != nil {
		refuse(db.StepRefusal(err, "queueing the scan", contract.Location()))
	}
	fmt.Println(queued)
}

// goneFlags are the names given with --gone, each a declared films location.
func goneFlags(args []string, films []config.Location) []string {
	var gone, problems []string
	for index, arg := range args {
		if arg != "--gone" {
			continue
		}
		if index+1 == len(args) {
			refuse("Not started: name a location after --gone.")
		}
		name := args[index+1]
		if !slices.ContainsFunc(films, func(location config.Location) bool { return location.Name == name }) {
			problems = append(problems, fmt.Sprintf("Not started: %s is not a declared films location.", name))
		}
		gone = append(gone, name)
	}
	if len(problems) > 0 {
		refuse(problems...)
	}
	return gone
}

// runScanReport prints what the latest scans found.
func runScanReport(args []string) {
	defer reportCrash()
	clearPostgresEnv()

	cfg := readConfig(configFlag(args))
	configureLogs(cfg)
	password := databasePassword()
	ctx := context.Background()
	pool, err := db.OpenMigrated(ctx, databaseSettings(cfg, password))
	if err != nil {
		refuse(err.Error())
	}
	defer pool.Close()
	disagree, err := transcode.FilmsDisagree(ctx, pool, "")
	if err == nil {
		err = collection.Report(ctx, pool, disagree, os.Stdout)
	}
	if err != nil {
		refuse(db.StepRefusal(err, "reading the scan report", contract.Location()))
	}
}
