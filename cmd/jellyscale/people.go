package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"jellyscale/internal/people"
	"jellyscale/internal/playback"
)

// runPeople dispatches the operator's commands for people removed from
// accounts. They read and write Postgres only: they call no running server,
// need no secret but the database password, and sign nobody in.
func runPeople(args []string) {
	verb := ""
	if len(args) > 0 {
		verb = args[0]
	}
	switch verb {
	case "list":
		runPeopleList(args[1:])
	case "purge":
		runPeoplePurge(args[1:])
	default:
		fmt.Println("Not done: name what to do with people: list or purge.")
		os.Exit(1)
	}
}

// runPeopleList lists the people removed from any account and not yet purged.
// It changes no schema: a database this release has not brought up to date is
// refused, as the playback list refuses it.
func runPeopleList(args []string) {
	defer reportCrash()
	clearPostgresEnv()

	flags := flag.NewFlagSet("people list", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		fmt.Println("Not done: name the configuration file with --config, as: jellyscale people list --config FILE.")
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

	removed, err := people.RemovedPeople(context.Background(), pool)
	if err != nil {
		notDone(err)
	}
	fmt.Println("id\taccount\tname\tremovedAt")
	for _, each := range removed {
		printColumns([]string{each.ID, each.AccountID, each.Name, each.RemovedAt.UTC().Format(time.RFC3339Nano)})
	}
}

// runPeoplePurge deletes one removed person and everything kept of them.
func runPeoplePurge(args []string) {
	defer reportCrash()
	clearPostgresEnv()

	flags := flag.NewFlagSet("people purge", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "")
	profileID := flags.String("profile", "", "")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 || *profileID == "" {
		fmt.Println("Not done: name the person with --profile, as: jellyscale people purge --config FILE --profile ID.")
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

	err = people.Purge(context.Background(), pool, *profileID, playback.ForgetPersonIn)
	switch {
	case err == nil:
		fmt.Printf("Person %s purged.\n", *profileID)
		return
	case errors.Is(err, people.ErrNoPerson):
		fmt.Println("Not done: no person has that id.")
	case errors.Is(err, people.ErrNotRemoved):
		fmt.Println("Not done: that person is not removed, and only a removed person can be purged.")
	case errors.Is(err, playback.ErrPersonPlaying):
		fmt.Println("Not done: a playback of that person is live. Wait for it to end, or end it with: jellyscale playback stop --config FILE --playback ID (jellyscale playback list names it).")
	default:
		notDone(err)
	}
	os.Exit(1)
}
