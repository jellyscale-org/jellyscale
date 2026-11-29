package main

import (
	"fmt"
	"os"
	"strings"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
)

// The start-up steps that the worker role, the scan commands and the location
// check share.

// reportCrash names where a role or a command crashed. Only a deferred call of
// it recovers.
func reportCrash() {
	if recovered := recover(); recovered != nil {
		fmt.Printf("Not started: a crash at %s. Report it with its location.\n", contract.CrashLocation())
		os.Exit(1)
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
