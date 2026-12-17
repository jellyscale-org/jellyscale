package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/people"
	"jellyscale/internal/playback"
)

// runPlayback dispatches the operator's playback commands. They read and write
// Postgres only: they call no running server, need no secret but the database
// password, and sign nobody in.
func runPlayback(args []string) {
	verb := ""
	if len(args) > 0 {
		verb = args[0]
	}
	switch verb {
	case "trace":
		runPlaybackTrace(args[1:])
	case "list":
		runPlaybackList(args[1:])
	case "stop":
		runPlaybackStop(args[1:])
	default:
		fmt.Println("Not done: name what to do with playbacks: list, trace or stop.")
		os.Exit(1)
	}
}

// runPlaybackList lists every live playback with its title, delivery and
// state. It changes no schema: a database this release has not brought up to
// date is refused, as the trace refuses it.
func runPlaybackList(args []string) {
	defer reportCrash()
	clearPostgresEnv()

	flags := flag.NewFlagSet("playback list", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		fmt.Println("Not done: name the configuration file with --config, as: jellyscale playback list --config FILE.")
		os.Exit(1)
	}
	if *configPath == "" {
		fmt.Println("Not started: name the configuration file with --config.")
		os.Exit(1)
	}
	pool, err := openOperatorPool(*configPath)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	defer pool.Close()

	found, err := playback.Live(context.Background(), pool)
	if err != nil {
		notDone(err)
	}
	fmt.Println("id	profile	device	title	delivery	state	startedAt	reportedAt")
	for _, each := range found {
		columns := []string{
			each.ID, each.ProfileID, each.DeviceID, each.Title, each.Delivery, each.State,
			each.StartedAt.UTC().Format(time.RFC3339Nano), each.ReportedAt.UTC().Format(time.RFC3339Nano),
		}
		for index, value := range columns {
			columns[index] = people.Printable(value)
		}
		fmt.Println(strings.Join(columns, "\t"))
	}
}

// runPlaybackStop ends one selected live playback at once, leaving its device
// signed in, its account on and its other playbacks live, and stops the
// conversion work only it watched.
func runPlaybackStop(args []string) {
	defer reportCrash()
	clearPostgresEnv()

	flags := flag.NewFlagSet("playback stop", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "")
	playbackID := flags.String("playback", "", "")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 || *playbackID == "" {
		fmt.Println("Not done: name the playback with --playback, as: jellyscale playback stop --config FILE --playback ID.")
		os.Exit(1)
	}
	if *configPath == "" {
		fmt.Println("Not started: name the configuration file with --config.")
		os.Exit(1)
	}
	pool, err := openOperatorPool(*configPath)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	defer pool.Close()

	if err := playback.StopLive(context.Background(), pool, *playbackID); err != nil {
		if errors.Is(err, playback.ErrNoLivePlayback) {
			fmt.Println("Not done: no live playback has that id.")
			os.Exit(1)
		}
		notDone(err)
	}
	fmt.Printf("Playback %s stopped.\n", *playbackID)
}

// openOperatorPool reads the configuration and opens the database without
// changing its schema, as an operator's read-only command does.
func openOperatorPool(path string) (*pgxpool.Pool, error) {
	cfg, err := config.Read(path)
	if err != nil {
		return nil, err
	}
	password, err := config.Password()
	if err != nil {
		return nil, err
	}
	return db.OpenMigrated(context.Background(), databaseSettings(cfg, password))
}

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
