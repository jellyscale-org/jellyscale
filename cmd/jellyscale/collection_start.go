package main

import (
	"fmt"
	"log/slog"
	"os"
	"strings"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/safelog"
)

// The start-up steps that the worker role, the scan commands and the location
// check share.

// reportCrash names where a role or a command crashed. Only a deferred call of
// it recovers.
func reportCrash(cfg *config.Config) {
	if recovered := recover(); recovered != nil {
		location := contract.CrashLocation()
		cause := safelog.PanicCause(recovered)
		frames := safelog.CrashFrames()
		if cfg != nil && cfg.Logs.Detailed {
			slog.Error("the process crashed while starting", "location", location, "crash", cause, "stack", frames, "detail", panicDetail(recovered))
		}
		printStartCrash("Not started", location, cause, frames)
		os.Exit(1)
	}
}

func printStartCrash(prefix, location, cause, frames string) {
	if cause != "" {
		fmt.Printf("%s: a crash at %s (%s). Report it with its location.\n", prefix, location, cause)
	} else {
		fmt.Printf("%s: a crash at %s. Report it with its location.\n", prefix, location)
	}
	if frames != "" {
		fmt.Printf("Frames: %s\n", frames)
	}
}

func panicDetail(recovered any) string {
	if err, ok := recovered.(error); ok {
		return safelog.Detail(err)
	}
	return fmt.Sprint(recovered)
}

func logStartDetail(cfg config.Config, message string, err error) {
	if !cfg.Logs.Detailed || err == nil {
		return
	}
	if detail := safelog.Detail(err); detail != "" {
		slog.Error(message, "detail", detail)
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

// refuse prints why nothing started, one line for each problem, and exits.
func refuse(lines ...string) {
	fmt.Println(strings.Join(lines, "\n"))
	os.Exit(1)
}
