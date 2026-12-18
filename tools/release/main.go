// Command release writes the record of one server image release: its
// version, commit, image digests and served contract hash, beside the exact
// image index and contract document those were taken from, and a SHA256SUMS
// that checks all three files. The release workflow runs it after pushing the
// image and attaches what it writes to the GitHub Release.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// run writes the release files to --out and a readable summary of them to
// stdout. Nothing is written unless every check passes.
func run(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("release", flag.ContinueOnError)
	var in inputs
	var indexFile, out string
	flags.StringVar(&in.version, "version", "", "the version without a leading v, such as 1.2.3 or 1.2.3-rc.1")
	flags.StringVar(&in.commit, "commit", "", "the 40-character git commit the image was built from")
	flags.StringVar(&in.image, "image", "", "the image repository, such as ghcr.io/owner/jellyscale")
	flags.StringVar(&in.digest, "digest", "", "the digest the build pushed: sha256: and 64 hex characters")
	flags.StringVar(&indexFile, "index", "", "the pushed image index, exactly as the registry serves it")
	flags.StringVar(&out, "out", "", "the directory to write the release files to")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 || indexFile == "" || out == "" {
		return fmt.Errorf("give --version, --commit, --image, --digest, --index FILE and --out DIR, and nothing else")
	}
	index, err := os.ReadFile(indexFile)
	if err != nil {
		return err
	}
	document, err := servedContract()
	if err != nil {
		return err
	}
	files, summary, err := build(in, index, document)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(out, name), content, 0o644); err != nil {
			return err
		}
	}
	_, err = io.WriteString(stdout, summary)
	return err
}
