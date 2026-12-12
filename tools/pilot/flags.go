package main

import (
	"context"
	"flag"
	"fmt"
)

// fixtures makes the matrix films: rows F1 to F5 and E1 to E3, N cold
// copies of F2 and F3, and one long F3. Films are cached by what was
// asked for, so a second run with the same flags builds nothing.
func fixtures(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("fixtures", flag.ContinueOnError)
	var set FixtureOptions
	flags.StringVar(&set.Out, "out", "pilot-fixtures", "the folder to write the films and the show in")
	flags.StringVar(&set.CacheDir, "cache", "", "the folder built films are cached in (default: the user cache, or JELLYSCALE_TEST_FIXTURE_CACHE)")
	flags.IntVar(&set.ColdCopies, "cold-copies", 35, "cold-start copies of F2 and of F3 to make")
	flags.IntVar(&set.Ladder, "ladder", 0, "two-version F3 titles (1080p and 480p) to make for the saturation probe")
	flags.StringVar(&set.Duration, "duration", "600", "each film's length in seconds")
	flags.StringVar(&set.Long, "long", "1500", "the long film's length in seconds")
	flags.StringVar(&set.Size, "size", "1920x1080", "the films' picture size")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("fixtures takes no words: %v", flags.Args())
	}
	fmt.Println("Making the pilot films.")
	if err := Generate(ctx, set); err != nil {
		return err
	}
	fmt.Printf("Wrote %s (and %d cold copies of each of F2 and F3).\n", set.Out, set.ColdCopies)
	return nil
}
