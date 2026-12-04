package main

import (
	"fmt"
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
func reportCrash() {
	if recovered := recover(); recovered != nil {
		printStartCrash("Not started", contract.CrashLocation(), safelog.PanicCause(recovered), safelog.CrashFrames())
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
