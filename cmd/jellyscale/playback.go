package main

import (
	"context"
	"fmt"
	"os"
	"slices"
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
// server, needs no secret but the database password, and signs nobody in.
func runPlaybackTrace(args []string) {
	defer reportCrash()
	clearPostgresEnv()

	title := flagValue(args, "--title")
	if title == "" {
		fmt.Println("Not done: name the film with --title.")
		os.Exit(1)
	}
	atText := flagValue(args, "--at")
	at, err := time.Parse(time.RFC3339, atText)
	if atText == "" || err != nil {
		fmt.Println("Not done: name the approximate moment with --at as an RFC 3339 time, such as 2026-12-12T15:04:05Z.")
		os.Exit(1)
	}
	cfg, err := config.Read(configFlag(args))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	password, err := config.Password()
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	pool, err := db.Open(context.Background(), databaseSettings(cfg, password))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	defer pool.Close()

	found, retainedFrom, err := playback.Trace(context.Background(), pool, title, at)
	if err != nil {
		notDone(err)
	}
	if len(found) == 0 {
		fmt.Printf("Unavailable: no refused or ended playback of %q is retained. Failures are kept from %s.\n",
			title, retainedFrom.UTC().Format(time.RFC3339Nano))
		return
	}
	fmt.Println("title\tyear\tversion\tkind\tat\tdelta\treason\taction\tcause\tfix")
	for _, failure := range found {
		year := ""
		if failure.Year != nil {
			year = strconv.Itoa(*failure.Year)
		}
		columns := []string{
			failure.Title, year, failure.VersionID, failure.Kind,
			failure.At.UTC().Format(time.RFC3339Nano), failure.At.Sub(at).String(),
			failure.Reason, contract.ReasonAction(failure.Reason), failure.Cause, failure.Fix,
		}
		for index, value := range columns {
			columns[index] = people.Printable(value)
		}
		fmt.Println(strings.Join(columns, "\t"))
	}
}

func flagValue(args []string, name string) string {
	if index := slices.Index(args, name); index >= 0 && index+1 < len(args) {
		return args[index+1]
	}
	return ""
}
