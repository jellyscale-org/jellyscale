package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"time"

	"jellyscale/internal/config"
	"jellyscale/internal/people"
	"jellyscale/internal/playback"
)

// runPlaybackExplain shows why the newest Plays of a title reached their
// devices as they did, from what each Play kept.
func runPlaybackExplain(args []string) {
	defer reportCrash()
	clearPostgresEnv()

	flags := flag.NewFlagSet("playback explain", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "")
	title := flags.String("title", "", "")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 || *title == "" {
		fmt.Println("Not done: name the film or episode with --title, as: jellyscale playback explain --config FILE --title TITLE.")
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

	plays, err := playback.KeptExplanations(context.Background(), pool, *title)
	if err != nil {
		notDone(err)
	}
	if len(plays) == 0 {
		fmt.Printf("Unavailable: no Play of %q is on record. Refused Plays are in: jellyscale playback trace.\n", *title)
		return
	}
	printExplained("", plays)
}

// runPlaybackSimulate says how a Play of a title would treat the device a file
// states, without starting one.
func runPlaybackSimulate(args []string) {
	defer reportCrash()
	clearPostgresEnv()

	flags := flag.NewFlagSet("playback simulate", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "")
	title := flags.String("title", "", "")
	devicePath := flags.String("device", "", "")
	maxBitrate := flags.Int64("max-bitrate", 0, "")
	versionID := flags.String("version", "", "")
	userAgent := flags.String("user-agent", "", "")
	if err := flags.Parse(args); err != nil || flags.NArg() > 0 || *title == "" || *devicePath == "" || *maxBitrate < 0 {
		fmt.Println("Not done: name the film or episode with --title and a device statement with --device, as: jellyscale playback simulate --config FILE --title TITLE --device FILE [--max-bitrate BITS] [--version ID] [--user-agent STRING].")
		os.Exit(1)
	}
	if *configPath == "" {
		fmt.Println("Not started: name the configuration file with --config.")
		os.Exit(1)
	}
	statement, err := os.ReadFile(*devicePath)
	if err != nil {
		fmt.Println("Not done: the --device file can't be read.")
		os.Exit(1)
	}
	// A misspelled field would be weighed as though the device never stated it.
	var device playback.Device
	decoder := json.NewDecoder(bytes.NewReader(statement))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&device); err != nil {
		fmt.Printf("Not done: the --device file is not a device statement: %v.\n", err)
		os.Exit(1)
	}
	device.LearnFromUserAgent(*userAgent)

	cfg, err := config.Read(*configPath)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	pool, err := openOperatorPool(*configPath)
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	defer pool.Close()

	// The decision logs what it passes over for the server's log; a dry run's
	// answer is its whole output.
	slog.SetDefault(slog.New(slog.DiscardHandler))
	at := time.Now().UTC()
	plays, err := playService(cfg, pool).SimulateNamed(context.Background(), *title,
		playback.Request{Device: device, MaxBitrate: *maxBitrate, VersionID: *versionID})
	if err != nil {
		notDone(err)
	}
	if len(plays) == 0 {
		fmt.Printf("Not done: no film or episode named %q has that to play.\n", *title)
		os.Exit(1)
	}
	printExplained("snapshot at "+at.Format(time.RFC3339), plays)
}

// printExplained writes the answer as JSON; capacity labels a dry run's.
func printExplained(capacity string, plays []playback.ExplainedPlay) {
	for index := range plays {
		plays[index].Title = people.Printable(plays[index].Title)
	}
	encoder := json.NewEncoder(os.Stdout)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(struct {
		Capacity string                   `json:"capacity,omitempty"`
		Plays    []playback.ExplainedPlay `json:"plays"`
	}{capacity, plays}); err != nil {
		notDone(err)
	}
}
