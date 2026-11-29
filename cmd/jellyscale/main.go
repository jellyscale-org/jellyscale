package main

import (
	"fmt"
	"log/slog"
	"os"
)

// main only dispatches to a role or an operator command. Each one lives in its
// own file and owns its own start-up checks.
func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if len(os.Args) < 2 || os.Args[1] != "api" {
		fmt.Println("Not started: name the role as the first word: api.")
		os.Exit(1)
	}
	runAPI(os.Args[2:])
}
