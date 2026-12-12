// Command conformance points a client developer's check at a jellyscale
// server: one runnable command exercises the flows a client lives by —
// TV bearer sign-in, browse, Play, reports, the HLS first frame and
// cross-device resume — against the server's live contract, and writes a
// report. It is an oracle for comparing a client by hand, not a
// certificate.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"jellyscale/tools/internal/probeclient"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("give a command: run --target URL --token-file FILE --out DIR, or docs --target URL --out FILE")
	}
	switch args[0] {
	case "run":
		return runCmd(ctx, args[1:])
	case "docs":
		return docsCmd(ctx, args[1:])
	default:
		return fmt.Errorf("give a command: run --target URL --token-file FILE --out DIR, or docs --target URL --out FILE")
	}
}

// docsCmd regenerates the client contract reference from a target's live
// contract: generated from the server, never written by hand.
func docsCmd(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("docs", flag.ContinueOnError)
	var target, out string
	flags.StringVar(&target, "target", "", "the server's address, e.g. http://localhost:8420")
	flags.StringVar(&out, "out", "docs/client-contract.md", "the file to write the generated reference to")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("docs takes no words: %v", flags.Args())
	}
	if target == "" {
		return fmt.Errorf("give --target URL, the server whose live contract to document")
	}
	api := probeclient.NewClient(target)
	_, version, body, err := fetchContract(ctx, api)
	if err != nil {
		return err
	}
	generated, err := generateDocs(body)
	if err != nil {
		return err
	}
	if err := os.WriteFile(out, []byte(generated), 0o644); err != nil {
		return err
	}
	fmt.Printf("Wrote %s from %s's live contract (%s).\n", out, target, version)
	return nil
}
