package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
)

// verification checks that an image rebuilt from the commit a release records
// behaves as the published image does, on each platform asked for.
type verification struct {
	dir       string   // the release files
	rebuilt   string   // the index of the image rebuilt from the recorded commit, in a registry, as repository@digest
	postgres  string   // the image the api roles run against
	platforms []string // of those the release publishes

	docker docker
	wait   waiting
	// checkout is the commit this working tree is at and what git says of its
	// changes. Nil asks git.
	checkout func(ctx context.Context) (head, status string, err error)
}

// runVerify is the verify command: it writes a report to stdout and fails if
// any check in it does.
func runVerify(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet("release verify", flag.ContinueOnError)
	v := verification{docker: newDocker()}
	var platforms string
	flags.StringVar(&v.dir, "release", "", "the directory of the release files: release.json, image-index.json, contract.json and SHA256SUMS")
	flags.StringVar(&v.rebuilt, "rebuilt", "", "the image index rebuilt from the recorded commit and pushed to a registry, by digest, such as localhost:5000/jellyscale-rebuild@sha256:...")
	flags.StringVar(&v.postgres, "postgres", "", "the Postgres image to run each api role against, such as postgres:18-alpine")
	flags.StringVar(&platforms, "platforms", strings.Join(published, ","), "the platforms to check, comma-separated")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", flags.Arg(0))
	}
	if v.dir == "" || v.rebuilt == "" || v.postgres == "" {
		return errors.New("give -release DIR, -rebuilt IMAGE and -postgres IMAGE")
	}
	// The rebuilt index is read from the registry and checked against its digest, so it is named by it.
	if repository, digest, _ := strings.Cut(v.rebuilt, "@"); !imageForm.MatchString(repository) || !digestForm.MatchString(digest) {
		return fmt.Errorf("-rebuilt: %q is not a repository and a digest, such as localhost:5000/jellyscale-rebuild@sha256:...", v.rebuilt)
	}
	// Docker reads a value that starts with a dash as an option, and one with a space as two words.
	if strings.HasPrefix(v.postgres, "-") || strings.ContainsFunc(v.postgres, unicode.IsSpace) {
		return fmt.Errorf("-postgres: %q is not an image reference", v.postgres)
	}
	v.platforms = strings.Split(platforms, ",")
	for _, platform := range v.platforms {
		if !slices.Contains(published, platform) {
			return fmt.Errorf("-platforms: %q is not one of %s", platform, strings.Join(published, ", "))
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return v.run(ctx, stdout)
}

// run checks the release record, then each platform's two images, and writes
// the report whatever it found. It starts containers and removes every one of
// them before it returns.
func (v verification) run(ctx context.Context, out io.Writer) (err error) {
	rec, in, err := readRecord(v.dir)
	if err != nil {
		return err
	}
	d := v.docker
	defer func() { err = errors.Join(err, d.removeStarted(context.WithoutCancel(ctx))) }()

	pinned := in.image + "@" + rec.Image.Digest
	rep := report{rec: rec, published: pinned, rebuilt: v.rebuilt}
	rep.record = []finding{
		{"The release files are what this checkout writes again from what they claim", v.filesProblem(in)},
		{"The checkout is the recorded commit, unchanged", v.checkoutProblem(ctx, rec.Commit)},
		{"The version tag still names the recorded image index", d.tagProblem(ctx, rec)},
	}
	db := &database{docker: d, image: v.postgres, wait: v.wait}
	for _, platform := range v.platforms {
		original, rebuilt := d.examine(ctx, pinned, platform, db), d.examine(ctx, v.rebuilt, platform, db)
		rep.platforms = append(rep.platforms, platformResult{platform, checksFor(rec, platform, original, rebuilt)})
	}
	rep.skipped = slices.DeleteFunc(slices.Clone(published), func(platform string) bool { return slices.Contains(v.platforms, platform) })

	if _, err := io.WriteString(out, rep.markdown()); err != nil {
		return err
	}
	if failed, total := rep.failures(); failed > 0 {
		return fmt.Errorf("%d of %d checks failed", failed, total)
	}
	return nil
}

// readRecord reads release.json from dir, with the inputs that write it again.
func readRecord(dir string) (record, inputs, error) {
	var rec record
	text, err := os.ReadFile(filepath.Join(dir, "release.json"))
	if err != nil {
		return rec, inputs{}, err
	}
	if err := json.Unmarshal(text, &rec); err != nil {
		return rec, inputs{}, fmt.Errorf("release.json is not JSON: %w", err)
	}
	image, tagged := strings.CutSuffix(rec.Image.Reference, ":"+rec.Version)
	if rec.Schema != 1 || !tagged {
		return rec, inputs{}, fmt.Errorf("release.json is not a schema 1 record whose image reference %q ends in its version %q", rec.Image.Reference, rec.Version)
	}
	in := inputs{version: rec.Version, commit: rec.Commit, image: image, digest: rec.Image.Digest}
	if err := in.check(); err != nil {
		return rec, inputs{}, fmt.Errorf("release.json: %w", err)
	}
	// What this names is pulled, so it must be a digest before docker is asked for it.
	if !digestForm.MatchString(rec.Image.Digest) {
		return rec, inputs{}, fmt.Errorf("release.json: the image digest %q is not sha256: and 64 lowercase hexadecimal digits", rec.Image.Digest)
	}
	return rec, in, nil
}

// filesProblem is which release files differ from what this checkout writes
// again from the record's own claims, or empty when none does. The checkout
// is the recorded commit, so it serves the contract that commit serves: a
// contract.json, a record, an index or a SHA256SUMS that was changed after
// the release was written is not what is written again.
func (v verification) filesProblem(in inputs) string {
	index, err := os.ReadFile(filepath.Join(v.dir, "image-index.json"))
	if err != nil {
		return err.Error()
	}
	document, err := servedContract()
	if err != nil {
		return err.Error()
	}
	files, _, err := build(in, index, document)
	if err != nil {
		return err.Error()
	}
	var differ []string
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if have, err := os.ReadFile(filepath.Join(v.dir, name)); err != nil || !bytes.Equal(have, files[name]) {
			differ = append(differ, name)
		}
	}
	if len(differ) > 0 {
		return "not what this checkout writes again, or missing: " + strings.Join(differ, ", ")
	}
	return ""
}

// checkoutProblem is why the working tree is not the recorded commit as it was
// committed, or empty when it is.
func (v verification) checkoutProblem(ctx context.Context, commit string) string {
	checkout := v.checkout
	if checkout == nil {
		checkout = gitCheckout
	}
	head, status, err := checkout(ctx)
	if err != nil {
		return err.Error()
	}
	return headProblem(commit, head, status)
}

// headProblem judges a working tree: the contract and the files compared
// against are computed from it, so it must be the recorded commit with nothing
// changed or added.
func headProblem(commit, head, status string) string {
	switch {
	case head != commit:
		return fmt.Sprintf("the checkout is at %s, not the recorded commit", head)
	case status != "":
		return "the checkout has uncommitted changes"
	}
	return ""
}

func gitCheckout(ctx context.Context) (head, status string, err error) {
	if head, err = git(ctx, "rev-parse", "HEAD"); err != nil {
		return "", "", err
	}
	status, err = git(ctx, "status", "--porcelain")
	return head, status, err
}

func git(ctx context.Context, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, "git", args...).Output()
	var exited *exec.ExitError
	switch {
	case errors.As(err, &exited):
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(exited.Stderr)))
	case err != nil:
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return strings.TrimSpace(string(out)), nil
}
