package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"path"
	"slices"
	"strings"
	"time"
)

// commandTimeout bounds one docker command, so a hung one cannot hold a run
// until its job's own limit.
const commandTimeout = 10 * time.Minute

// runLabel marks every container and network a run starts.
const runLabel = "jellyscale.release-verify"

// docker runs the docker command line.
type docker struct {
	// run starts docker with args and waits for it. A command that ran and
	// failed is an *exitError. Nil runs the real docker.
	run func(ctx context.Context, args ...string) (stdout, stderr string, err error)
	// id names this run: everything it starts carries it, so it removes that
	// and nothing else.
	id string
}

type exitError struct{ code int }

func (e *exitError) Error() string { return fmt.Sprintf("exit status %d", e.code) }

func newDocker() docker { return docker{id: strings.ToLower(rand.Text()[:10])} }

func (d docker) label() string           { return runLabel + "=" + d.id }
func (d docker) name(role string) string { return "jellyscale-verify-" + d.id + "-" + role }

func (d docker) start(ctx context.Context, args ...string) (stdout, stderr string, err error) {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	if d.run != nil {
		return d.run(ctx, args...)
	}
	var out, errs strings.Builder
	command := exec.CommandContext(ctx, "docker", args...)
	command.Stdout, command.Stderr = &out, &errs
	err = command.Run()
	var exited *exec.ExitError
	switch {
	case ctx.Err() != nil && err != nil:
		err = ctx.Err()
	case errors.As(err, &exited):
		err = &exitError{exited.ExitCode()}
	}
	return out.String(), errs.String(), err
}

// do runs docker and returns what it printed. A failure names the command and
// says what docker said.
func (d docker) do(ctx context.Context, args ...string) (string, error) {
	stdout, stderr, err := d.start(ctx, args...)
	if err != nil && strings.TrimSpace(stderr) != "" {
		return stdout, fmt.Errorf("docker %s: %w: %s", args[0], err, strings.TrimSpace(stderr))
	}
	if err != nil {
		return stdout, fmt.Errorf("docker %s: %w", args[0], err)
	}
	return stdout, nil
}

// removeStarted removes every container and network this run started.
func (d docker) removeStarted(ctx context.Context) error {
	var failures []error
	for _, kind := range [][2][]string{
		{{"ps", "--all"}, {"rm", "--force", "--volumes"}},
		{{"network", "ls"}, {"network", "rm"}},
	} {
		listed, err := d.do(ctx, slices.Concat(kind[0], []string{"--quiet", "--filter", "label=" + d.label()})...)
		if err != nil {
			failures = append(failures, err)
		} else if ids := strings.Fields(listed); len(ids) > 0 {
			_, err := d.do(ctx, slices.Concat(kind[1], ids)...)
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// tagProblem is why the version tag no longer names the image index the
// record pins, or empty when it still does.
func (d docker) tagProblem(ctx context.Context, rec record) string {
	index, err := d.do(ctx, "buildx", "imagetools", "inspect", "--raw", rec.Image.Reference)
	if err != nil {
		return err.Error()
	}
	if got := "sha256:" + hexSum([]byte(index)); got != rec.Image.Digest {
		return fmt.Sprintf("%s names the index %s, not the recorded %s", rec.Image.Reference, got, rec.Image.Digest)
	}
	return ""
}

// imageConfig is what an image starts with.
type imageConfig struct {
	Entrypoint []string
	Cmd        []string
	User       string
	WorkingDir string
	Env        []string          `json:",omitempty"`
	Labels     map[string]string `json:",omitempty"`
}

// imageIn is the reference of platform's own image in the index that index, a
// repository and the index's digest, names. The image is pulled by its own
// digest and not by the index's: the classic image store keeps one image for a
// digest, so an index pulled for a second platform fails with "cannot
// overwrite digest". The index need hold no other platform's image, as the
// index of a rebuild that names only the host's architecture does not.
func (d docker) imageIn(ctx context.Context, index, platform string) (string, error) {
	repository, digest, _ := strings.Cut(index, "@")
	raw, err := d.do(ctx, "buildx", "imagetools", "inspect", "--raw", index)
	if err != nil {
		return "", err
	}
	if got := "sha256:" + hexSum([]byte(raw)); got != digest {
		return "", fmt.Errorf("the index the registry serves for %s hashes to %s", index, got)
	}
	images, err := platformDigests([]byte(raw), []string{platform})
	if err != nil {
		return "", err
	}
	return repository + "@" + images[platform], nil
}

// examine pulls platform's image from the index and records what it shows when
// run as platform. What fails to show is recorded as failed and stops no other
// probe, so an image that cannot run still gets a whole report.
func (d docker) examine(ctx context.Context, index, platform string, db *database) facts {
	var f facts
	ref, err := d.imageIn(ctx, index, platform)
	if err == nil {
		_, err = d.do(ctx, "pull", "--quiet", "--platform", platform, ref)
	}
	if err != nil {
		for _, o := range f.all() {
			*o = unseen(err)
		}
		return f
	}
	if config, err := d.config(ctx, ref, platform); err != nil {
		f.revision, f.version, f.startsAs, f.environment = unseen(err), unseen(err), unseen(err), unseen(err)
	} else {
		f.revision = seen(config.Labels[labelRevision])
		f.version = seen(config.Labels[labelVersion])
		f.startsAs = seen(encoded(imageConfig{Entrypoint: config.Entrypoint, Cmd: config.Cmd, User: config.User, WorkingDir: config.WorkingDir}))
		f.environment = seen(encoded(config.Env))
	}
	f.architecture = d.firstLine(ctx, ref, platform, "dpkg", "--print-architecture")
	f.ffmpeg = d.firstLine(ctx, ref, platform, "ffmpeg", "-version")
	f.ffprobe = d.firstLine(ctx, ref, platform, "ffprobe", "-version")
	f.capabilities = d.capabilities(ctx, ref, platform)
	f.drivers = d.drivers(ctx, ref, platform)
	f.refusal = d.refusal(ctx, ref, platform)
	f.contract = db.contractOf(ctx, ref, platform)
	return f
}

// encoded is a value as JSON. The values here are strings and lists of them,
// which always encode.
func encoded(value any) string {
	text, _ := json.Marshal(value)
	return string(text)
}

// config reads what the image starts with from a container made from it and
// never started.
func (d docker) config(ctx context.Context, ref, platform string) (imageConfig, error) {
	var config imageConfig
	id, err := d.do(ctx, "create", "--platform", platform, "--pull", "never", "--label", d.label(), ref)
	if err != nil {
		return config, err
	}
	inspected, err := d.do(ctx, "inspect", "--format", "{{json .Config}}", strings.TrimSpace(id))
	if err != nil {
		return config, err
	}
	return config, json.Unmarshal([]byte(inspected), &config)
}

// in runs command, in place of the image's entrypoint, in a container of ref.
// The container carries the run's label and is not started with --rm: when this
// run is cancelled the docker command is killed and the daemon keeps the
// container, so removeStarted must be able to find it, and be the only one to
// remove it.
func (d docker) in(ctx context.Context, ref, platform, command string, args ...string) (string, error) {
	return d.do(ctx, slices.Concat([]string{"run", "--label", d.label(), "--platform", platform, "--pull", "never", "--entrypoint", command, ref}, args)...)
}

func (d docker) firstLine(ctx context.Context, ref, platform, command string, args ...string) observation {
	out, err := d.in(ctx, ref, platform, command, args...)
	if err != nil {
		return unseen(err)
	}
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	return seen(line)
}

// capabilities is which of wanted the image's FFmpeg has: the encoders and
// filters it lists, and its hardware acceleration methods.
func (d docker) capabilities(ctx context.Context, ref, platform string) observation {
	var have []string
	for _, listing := range []struct {
		kind, option string
		column       int // of the name, in each line of the listing
	}{{"encoder", "-encoders", 1}, {"filter", "-filters", 1}, {"hwaccel", "-hwaccels", 0}} {
		out, err := d.in(ctx, ref, platform, "ffmpeg", "-hide_banner", listing.option)
		if err != nil {
			return unseen(err)
		}
		for _, line := range strings.Split(out, "\n") {
			if fields := strings.Fields(line); len(fields) > listing.column {
				have = append(have, listing.kind+":"+fields[listing.column])
			}
		}
	}
	missing := func(name string) bool { return !slices.Contains(have, name) }
	return seen(strings.Join(slices.DeleteFunc(slices.Clone(wanted), missing), " "))
}

// drivers is the media drivers the image carries, by file name.
func (d docker) drivers(ctx context.Context, ref, platform string) observation {
	out, err := d.in(ctx, ref, platform, "find", "/usr/lib", "-name", "*_drv_video.so")
	if err != nil {
		return unseen(err)
	}
	var names []string
	for _, file := range strings.Fields(out) {
		names = append(names, path.Base(file))
	}
	if len(names) == 0 {
		return seen("none")
	}
	slices.Sort(names)
	return seen(strings.Join(slices.Compact(names), " "))
}

// refusal starts the image with no role named and records what it printed and
// how it ended. The server's own refusal ends with status 1; any other status
// is docker or the kernel unable to run the image, and says why. Its container
// is kept and removed as in's is.
func (d docker) refusal(ctx context.Context, ref, platform string) observation {
	out, err := d.do(ctx, "run", "--label", d.label(), "--platform", platform, "--pull", "never", ref)
	var exited *exitError
	switch {
	case errors.As(err, &exited) && exited.code == 1:
		return seen("exit 1: " + strings.TrimSpace(out))
	case err != nil:
		return unseen(err)
	}
	return seen("exit 0: " + strings.TrimSpace(out))
}
