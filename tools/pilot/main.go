// Command pilot runs the measurements a release claim is checked against.
// It is a program of its own: nothing in it is part of the server.
package main

import (
	"context"
	"fmt"
	"os"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] != "fixtures" {
		return fmt.Errorf("give a command: fixtures -out DIR [-cold-copies N] [-cache DIR]")
	}
	return fixtures(ctx, args[1:])
}
