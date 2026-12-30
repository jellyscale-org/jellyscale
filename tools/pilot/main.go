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
	if len(args) == 0 {
		return fmt.Errorf("give a command: fixtures -out DIR [-cold-copies N] [-cache DIR], run --target URL --token-file FILE --out DIR, caps --target URL --token-file FILE --out DIR, or benchmark --target URL --token-file FILE --out DIR")
	}
	switch args[0] {
	case "fixtures":
		return fixtures(ctx, args[1:])
	case "run":
		return runCmd(ctx, args[1:])
	case "caps":
		return capsCmd(ctx, args[1:])
	case "benchmark":
		return benchmarkCmd(ctx, args[1:])
	default:
		return fmt.Errorf("give a command: fixtures -out DIR [-cold-copies N] [-cache DIR], run --target URL --token-file FILE --out DIR, caps --target URL --token-file FILE --out DIR, or benchmark --target URL --token-file FILE --out DIR")
	}
}
