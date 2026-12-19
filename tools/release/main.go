// Command release writes the record of one server image release: its
// version, commit, image digests and served contract hash, beside the exact
// image index and contract document those were taken from, and a SHA256SUMS
// that checks all three files. The release workflow runs it after pushing the
// image and attaches what it writes to the GitHub Release.
//
// Its verify command checks an image rebuilt from the recorded commit against
// the published one and the release files.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// run writes the release files to a new directory --out and a readable
// summary of them to stdout. Nothing is written unless every check passes.
// With --check it only checks the version, commit and image, which a build
// can do before it pushes anything.
func run(args []string, stdout io.Writer) error {
	if len(args) > 0 && args[0] == "verify" {
		return runVerify(args[1:], stdout)
	}
	flags := flag.NewFlagSet("release", flag.ContinueOnError)
	var in inputs
	var indexFile, out string
	var checkOnly bool
	flags.StringVar(&in.version, "version", "", "the version without a leading v, such as 1.2.3 or 1.2.3-rc.1")
	flags.StringVar(&in.commit, "commit", "", "the 40-character git commit the image was built from")
	flags.StringVar(&in.image, "image", "", "the image repository, such as ghcr.io/owner/jellyscale")
	flags.StringVar(&in.digest, "digest", "", "the digest the build pushed: sha256: and 64 hex characters")
	flags.StringVar(&indexFile, "index", "", "the pushed image index, exactly as the registry serves it")
	flags.StringVar(&out, "out", "", "the directory to write the release files to: it must not exist")
	flags.BoolVar(&checkOnly, "check", false, "only check --version, --commit and --image")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if checkOnly {
		return in.check()
	}
	if indexFile == "" || out == "" {
		return errors.New("give --version, --commit, --image, --digest, --index FILE and --out DIR")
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
	if err := writeNewDir(out, files); err != nil {
		return err
	}
	_, err = io.WriteString(stdout, summary)
	return err
}

// writeNewDir makes dir with the files in it. They are written beside it and
// the directory is renamed into place, so dir holds all of them or does not
// exist, and nothing already in a directory is ever mixed into a release.
func writeNewDir(dir string, files map[string][]byte) error {
	if _, err := os.Lstat(dir); err == nil {
		return fmt.Errorf("%s already exists; the release files are written to a new directory", dir)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	staged, err := os.MkdirTemp(parent, ".release-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staged) // Nothing to remove once renamed.
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(staged, name), content, 0o644); err != nil {
			return err
		}
	}
	return os.Rename(staged, dir)
}
