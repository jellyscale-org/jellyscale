package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/people"
	"jellyscale/internal/playback"
)

// The operator's playback trace reads Postgres only: it calls no running
// server, needs no secret but the database password, and signs nobody in. It
// changes no schema: a database this release has not brought up to date is
// refused, as the scan report refuses it.
func runPlaybackTrace(args []string) {
	defer reportCrash()
	clearPostgresEnv()

	flags := flag.NewFlagSet("playback trace", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "")
	title := flags.String("title", "", "")
	atText := flags.String("at", "", "")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		fmt.Println("Not done: name the film with --title and the moment with --at, as: jellyscale playback trace --config FILE --title TITLE --at TIME.")
		os.Exit(1)
	}
	if *title == "" {
		fmt.Println("Not done: name the film with --title.")
		os.Exit(1)
	}
	at, err := time.Parse(time.RFC3339, *atText)
	if *atText == "" || err != nil {
		fmt.Println("Not done: name the approximate moment with --at as an RFC 3339 time, such as 2026-12-12T15:04:05Z.")
		os.Exit(1)
	}
	if *configPath == "" {
		fmt.Println("Not started: name the configuration file with --config.")
		os.Exit(1)
	}
	cfg, err := config.Read(*configPath)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	password, err := config.Password()
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	pool, err := db.OpenMigrated(context.Background(), databaseSettings(cfg, password))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	defer pool.Close()

	found, retainedFrom, err := playback.Trace(context.Background(), pool, *title, at)
	if err != nil {
		notDone(err)
	}
	keptFrom := retainedFrom.UTC().Format(time.RFC3339Nano)
	if len(found) == 0 {
		fmt.Printf("Unavailable: no refused or ended playback of %q is retained. Failures are kept from %s.\n", *title, keptFrom)
		return
	}
	if at.Before(retainedFrom) {
		fmt.Printf("Unavailable: nothing is retained at the moment asked for. Later failures of %q are available from %s.\n", *title, keptFrom)
	}
	fmt.Println("title\tyear\tversion\tkind\tcount\tfirst\tlast\tdelta\treason\taction\tcause\tfix")
	for _, failure := range found {
		year := ""
		if failure.Year != nil {
			year = strconv.Itoa(*failure.Year)
		}
		columns := []string{
			failure.Title, year, failure.VersionID, failure.Kind, strconv.FormatInt(failure.Count, 10),
			failure.FirstAt.UTC().Format(time.RFC3339Nano), failure.LastAt.UTC().Format(time.RFC3339Nano),
			failure.At.Sub(at).String(),
			failure.Reason, contract.ReasonAction(failure.Reason), failure.Cause, failure.Fix,
		}
		for index, value := range columns {
			columns[index] = people.Printable(value)
		}
		fmt.Println(strings.Join(columns, "\t"))
	}
}
