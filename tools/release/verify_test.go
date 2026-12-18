package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/config"
)

var (
	publishedRef = "ghcr.io/example/jellyscale@" + buildxIndexDigest
	// A rebuild has digests of its own, for its index and for the image of each platform.
	rebuiltIndex = strings.NewReplacer(buildxAMD64Digest, digestOf('1'), buildxARM64Digest, digestOf('2')).Replace(buildxIndex)
	rebuiltRef   = "localhost:5000/jellyscale-rebuild@sha256:" + hexSum([]byte(rebuiltIndex))

	// imageRefs are what docker pulls and runs: the image of each platform in the
	// index of each side, by the digest of that image.
	imageRefs = map[string]map[string]string{
		"published": {"linux/amd64": "ghcr.io/example/jellyscale@" + buildxAMD64Digest, "linux/arm64": "ghcr.io/example/jellyscale@" + buildxARM64Digest},
		"rebuilt":   {"linux/amd64": "localhost:5000/jellyscale-rebuild@" + digestOf('1'), "linux/arm64": "localhost:5000/jellyscale-rebuild@" + digestOf('2')},
	}
)

// fakeImage is what one image does when it runs as one platform.
type fakeImage struct {
	pullFails string // what docker says when it cannot pull it
	cannotRun bool   // every container of it ends at once, as one of another architecture does where nothing emulates it
	apiEnds   bool   // its api role ends once it has been asked for its port
	contract  []byte // what its api role answers; none, it runs and never answers

	labels                                                            map[string]string
	user, arch, ffmpeg, ffprobe, encoders, filters, hwaccels, drivers string
}

func goodImage(platform string, rec record, contract []byte) *fakeImage {
	_, arch, _ := strings.Cut(platform, "/")
	image := &fakeImage{
		contract: contract,
		labels:   map[string]string{labelRevision: rec.Commit, labelVersion: rec.Version},
		user:     "1000:1000",
		arch:     arch,
		ffmpeg:   "ffmpeg version 9.1-3 Copyright (c) 2000-2026 the FFmpeg developers\nbuilt with gcc 15\n",
		ffprobe:  "ffprobe version 9.1-3 Copyright (c) 2007-2026 the FFmpeg developers\nbuilt with gcc 15\n",
		encoders: "Encoders:\n V....D libx264              libx264 H.264\n V....D libx265              libx265 H.265\n V....D libsvtav1            SVT-AV1\n",
		filters:  "Filters:\n T.. subtitles          V->V       Render text subtitles\n",
		hwaccels: "Hardware acceleration methods:\nvaapi\n",
	}
	if arch == "amd64" {
		image.drivers = "/usr/lib/x86_64-linux-gnu/dri/iHD_drv_video.so\n"
	}
	return image
}

// fakeDocker answers the docker commands a verification makes from a
// description of each image, and remembers what it was asked to start so that
// a test can see it was all removed, and that it was removed by the label the
// run gave it: as a real docker keeps a container whose command was killed, and
// lists it only by what it was labelled.
type fakeDocker struct {
	// By platform, a space and the reference of that platform's own image. An
	// index is not one: docker's classic image store cannot pull an index for
	// two platforms, so a verification must pull each platform's image itself.
	images       map[string]*fakeImage
	indexes      map[string]string   // what the registry serves for each index, by the reference it is asked for
	removalFails string              // what docker says when it cannot remove a container
	postgresEnds bool                // its Postgres container ends at once
	afterStart   func()              // called when a container has been started
	duringProbe  func(args []string) // called while a container that a command waits for is running
	listen       string              // where the api role started last answers

	mu      sync.Mutex
	live    map[string]string // what was started and not yet removed, by name: container or network
	labels  map[string]string // the label each of them was given
	made    map[string]*fakeImage
	pulled  []string
	asked   int
	ran     int
	serving []byte
	status  map[string]string // of each container
}

func newFakeDocker(t *testing.T) *fakeDocker {
	t.Helper()
	f := &fakeDocker{images: map[string]*fakeImage{}, indexes: map[string]string{}, live: map[string]string{}, labels: map[string]string{}, made: map[string]*fakeImage{}, status: map[string]string{}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		body := f.serving
		f.mu.Unlock()
		if r.URL.Path != contractPath || body == nil {
			http.Error(w, `{"reason":"not ready"}`, http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(server.Close)
	f.listen = server.Listener.Addr().String()
	return f
}

func flagValue(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

// labelled lists what of the kind carries the label that a --filter names.
func (f *fakeDocker) labelled(kind, filter string) string {
	var names []string
	for name, k := range f.live {
		if k == kind && filter == "label="+f.labels[name] {
			names = append(names, name)
		}
	}
	return strings.Join(names, "\n")
}

func (f *fakeDocker) run(ctx context.Context, args ...string) (string, string, error) {
	// A real command ends when its context does.
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked++
	platform, last := flagValue(args, "--platform"), args[len(args)-1]
	switch args[0] {
	case "pull":
		image, found := f.images[platform+" "+last]
		switch {
		case !found:
			return "", "manifest unknown", &exitError{1}
		case image.pullFails != "":
			return "", image.pullFails, &exitError{1}
		}
		f.pulled = append(f.pulled, platform+" "+last)
		return last + "\n", "", nil
	case "create":
		name := "made" + strconv.Itoa(len(f.made))
		f.live[name], f.made[name], f.labels[name] = "container", f.images[platform+" "+last], flagValue(args, "--label")
		return name + "\n", "", nil
	case "inspect":
		if flagValue(args, "--format") == "{{.State.Status}}" {
			return f.status[last] + "\n", "", nil
		}
		image := f.made[last]
		return encoded(imageConfig{Entrypoint: []string{"jellyscale"}, User: image.user, Env: []string{"PATH=/usr/bin"}, Labels: image.labels}), "", nil
	case "run":
		return f.runContainer(ctx, args, platform)
	case "port": // port NAME PORT/tcp
		name := args[1]
		if f.status[name] == "exited" {
			return "", "Error: No public port '" + last + "' published for " + name, &exitError{1}
		}
		if f.made[name].apiEnds {
			f.status[name] = "exited"
		}
		return f.listen + "\n", "", nil
	case "logs":
		if strings.HasSuffix(last, "-postgres") {
			return "", "initdb: error: no space left on device\n", nil
		}
		return "", "listening\nfatal: no database\n", nil
	case "exec":
		if f.status[args[1]] == "exited" { // exec NAME COMMAND...
			return "", "container " + args[1] + " is not running", &exitError{1}
		}
		return "", "", nil
	case "ps":
		return f.labelled("container", flagValue(args, "--filter")), "", nil
	case "rm":
		if f.removalFails != "" {
			return "", f.removalFails, &exitError{1}
		}
		for _, name := range args[3:] { // rm --force --volumes NAME...
			delete(f.live, name)
		}
		return "", "", nil
	case "network":
		switch args[1] {
		case "create":
			f.live[last], f.labels[last] = "network", flagValue(args, "--label")
		case "ls":
			return f.labelled("network", flagValue(args, "--filter")), "", nil
		case "rm":
			for _, name := range args[2:] {
				delete(f.live, name)
			}
		}
		return "", "", nil
	case "buildx": // buildx imagetools inspect --raw REF
		index, found := f.indexes[last]
		if !found {
			return "", "not found: " + last, &exitError{1}
		}
		return index, "", nil
	}
	return "", "", fmt.Errorf("the fake docker was asked %v", args)
}

func (f *fakeDocker) runContainer(ctx context.Context, args []string, platform string) (string, string, error) {
	if slices.Contains(args, "--detach") {
		name := flagValue(args, "--name")
		f.live[name], f.labels[name], f.status[name] = "container", flagValue(args, "--label"), "running"
		defer func() {
			if f.afterStart != nil {
				f.afterStart()
			}
		}()
		if strings.HasSuffix(name, "-postgres") {
			if f.postgresEnds {
				f.status[name] = "exited"
			}
			return name + "\n", "", nil
		}
		image := f.images[platform+" "+args[len(args)-4]] // ... REF api --config PATH
		f.made[name], f.serving = image, nil
		if image.cannotRun {
			f.status[name] = "exited"
		} else if !image.apiEnds {
			f.serving = image.contract
		}
		return name + "\n", "", nil
	}
	// A command that waits for its container. The container stays when it ends,
	// since nothing asked for it to go with it, and when the command is killed.
	f.ran++
	name := "ran" + strconv.Itoa(f.ran)
	f.live[name], f.labels[name] = "container", flagValue(args, "--label")
	if f.duringProbe != nil {
		f.duringProbe(args)
	}
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if i := slices.Index(args, "--entrypoint"); i >= 0 {
		command, ref, rest := args[i+1], args[i+2], args[i+3:]
		image := f.images[platform+" "+ref]
		if image.cannotRun {
			return "", "exec " + command + ": exec format error", &exitError{255}
		}
		switch command + " " + strings.Join(rest, " ") {
		case "dpkg --print-architecture":
			return image.arch + "\n", "", nil
		case "ffmpeg -version":
			return image.ffmpeg, "", nil
		case "ffprobe -version":
			return image.ffprobe, "", nil
		case "ffmpeg -hide_banner -encoders":
			return image.encoders, "", nil
		case "ffmpeg -hide_banner -filters":
			return image.filters, "", nil
		case "ffmpeg -hide_banner -hwaccels":
			return image.hwaccels, "", nil
		case "find /usr/lib -name *_drv_video.so":
			return image.drivers, "", nil
		}
		return "", "", fmt.Errorf("the fake docker was asked %v", args)
	}
	// No role named: the server refuses.
	if f.images[platform+" "+args[len(args)-1]].cannotRun {
		return "", "exec jellyscale: exec format error", &exitError{255}
	}
	return "Not started: name the role as the first word: api, worker or stream.\n", "", &exitError{1}
}

// scene is a release and a faithful rebuild of it, for each platform.
type scene struct {
	v    verification
	fake *fakeDocker
	rec  record
}

func newScene(t *testing.T) *scene {
	t.Helper()
	contract, err := servedContract()
	if err != nil {
		t.Fatal(err)
	}
	files, _, err := build(goodInputs(), []byte(buildxIndex), contract)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "release")
	if err := writeNewDir(dir, files); err != nil {
		t.Fatal(err)
	}
	rec, _, err := readRecord(dir)
	if err != nil {
		t.Fatal(err)
	}
	fake := newFakeDocker(t)
	fake.indexes[rec.Image.Reference], fake.indexes[publishedRef], fake.indexes[rebuiltRef] = buildxIndex, buildxIndex, rebuiltIndex
	for _, refs := range imageRefs {
		for platform, ref := range refs {
			fake.images[platform+" "+ref] = goodImage(platform, rec, contract)
		}
	}
	return &scene{rec: rec, fake: fake, v: verification{
		dir: dir, rebuilt: rebuiltRef, postgres: "postgres@" + digestOf('f'), platforms: published,
		docker: docker{run: fake.run, id: "test"},
		// Only a hang reaches it, and a fake answers at once; a test that wants the limit reached sets a short one.
		wait:     waiting{limit: 10 * time.Second, every: time.Millisecond},
		checkout: func(context.Context) (string, string, error) { return testCommit, "", nil },
	}}
}

// image is what the published or the rebuilt image does as platform.
func (s *scene) image(platform, side string) *fakeImage {
	return s.fake.images[platform+" "+imageRefs[side][platform]]
}

// run verifies and returns the report and what it failed with.
func (s *scene) run(t *testing.T) (string, error) {
	t.Helper()
	var out strings.Builder
	err := s.v.run(t.Context(), &out)
	return out.String(), err
}

// row is the line of the platform's table that starts with the check's name.
func row(t *testing.T, report, platform, check string) string {
	t.Helper()
	_, section, found := strings.Cut(report, "#### "+platform+"\n")
	if !found {
		t.Fatalf("the report has no section for %s:\n%s", platform, report)
	}
	section, _, _ = strings.Cut(section, "####")
	for _, line := range strings.Split(section, "\n") {
		if strings.HasPrefix(line, "| "+check+" |") {
			return line
		}
	}
	t.Fatalf("%s has no row for %q:\n%s", platform, check, report)
	return ""
}

func (s *scene) wantNothingRunning(t *testing.T) {
	t.Helper()
	if len(s.fake.live) != 0 {
		t.Errorf("still running or made after the run: %v", s.fake.live)
	}
}

func TestAnEquivalentRebuildPassesEveryCheckOnEveryPlatformAndLeavesNothingBehind(t *testing.T) {
	s := newScene(t)
	report, err := s.run(t)
	if err != nil {
		t.Fatalf("run = %v\n%s", err, report)
	}
	for _, want := range []string{"| linux/amd64 | PASS |", "| linux/arm64 | PASS |"} {
		if !strings.Contains(report, want) {
			t.Errorf("the report lacks %q:\n%s", want, report)
		}
	}
	if strings.Contains(report, "FAIL") {
		t.Errorf("the report holds a failure:\n%s", report)
	}
	// Each platform's image by its own digest: a classic image store cannot pull one index for two platforms.
	var want []string
	for _, refs := range imageRefs {
		for platform, ref := range refs {
			want = append(want, platform+" "+ref)
		}
	}
	if got := slices.Sorted(slices.Values(s.fake.pulled)); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("pulled %v, want the image of each platform in the published and the rebuilt index: %v", got, want)
	}
	s.wantNothingRunning(t)
}

func TestARebuiltIndexThatCannotBeTrustedFailsEveryRowOfTheRebuildAndNothingIsPulledFromIt(t *testing.T) {
	another := strings.Replace(rebuiltIndex, `"architecture": "arm64"`, `"architecture": "s390x"`, 1)
	for name, tc := range map[string]struct {
		change func(s *scene)
		want   string
	}{
		"an index the registry does not have": {func(s *scene) { delete(s.fake.indexes, s.v.rebuilt) }, "not found"},
		"an index that is not its digest":     {func(s *scene) { s.fake.indexes[s.v.rebuilt] += " " }, "hashes to"},
		"an index of an image for another platform": {func(s *scene) {
			s.v.rebuilt = "localhost:5000/jellyscale-rebuild@sha256:" + hexSum([]byte(another))
			s.fake.indexes[s.v.rebuilt] = another
		}, "which is not one of"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t)
			tc.change(s)
			report, err := s.run(t)
			if err == nil {
				t.Fatalf("run passed:\n%s", report)
			}
			for _, platform := range published {
				if line := row(t, report, platform, "FFmpeg 9.1"); !strings.Contains(line, "FAIL: the rebuilt image") || !strings.Contains(line, tc.want) {
					t.Errorf("%s: the row does not fail the rebuilt image with %q: %s", platform, tc.want, line)
				}
			}
			for _, pulled := range s.fake.pulled {
				if strings.Contains(pulled, "jellyscale-rebuild") {
					t.Errorf("pulled %q from an index that could not be trusted", pulled)
				}
			}
			s.wantNothingRunning(t)
		})
	}
}

func TestAPlatformThatCannotRunFailsWhileTheOtherIsStillChecked(t *testing.T) {
	s := newScene(t)
	// An arm64 image on a host that cannot run it: it pulls and has a configuration, and nothing in it starts.
	s.image("linux/arm64", "published").cannotRun = true
	s.image("linux/arm64", "rebuilt").cannotRun = true
	report, err := s.run(t)
	if err == nil || !strings.Contains(err.Error(), "checks failed") {
		t.Fatalf("run = %v, want a failure naming the checks", err)
	}
	for platform, want := range map[string]string{"linux/amd64": "PASS", "linux/arm64": "FAIL: "} {
		if !strings.Contains(report, "| "+platform+" | "+want) {
			t.Errorf("the report lacks %q for %s:\n%s", want, platform, report)
		}
	}
	if line := row(t, report, "linux/arm64", "Runs as linux/arm64"); !strings.Contains(line, "FAIL: the published image: docker run: exit status 255") {
		t.Errorf("an image that cannot run passed or hid why: %s", line)
	}
	if line := row(t, report, "linux/arm64", "Refuses to start with no role named"); !strings.Contains(line, "exit status 255") {
		t.Errorf("an image that cannot start is not told apart from the server's own refusal: %s", line)
	}
	if line := row(t, report, "linux/arm64", "Labelled with the recorded commit"); !strings.Contains(line, "PASS") {
		t.Errorf("what could be seen of the image was not reported: %s", line)
	}
	// A role that ended before its port was read has none, and what it printed says why.
	if line := row(t, report, "linux/arm64", "Serves the recorded contract"); !strings.Contains(line, "No public port") || !strings.Contains(line, "fatal: no database") {
		t.Errorf("the row does not say that the role ended and what it printed: %s", line)
	}
	s.wantNothingRunning(t)
}

func TestAnImageThatCannotBePulledFailsEveryCheckOfItsPlatform(t *testing.T) {
	s := newScene(t)
	s.image("linux/arm64", "rebuilt").pullFails = "no matching manifest for linux/arm64"
	report, err := s.run(t)
	if err == nil {
		t.Fatalf("run passed:\n%s", report)
	}
	if !strings.Contains(report, "| linux/arm64 | FAIL: 11 of 11 checks failed |") || !strings.Contains(report, "| linux/amd64 | PASS |") {
		t.Errorf("the report does not fail only the platform that could not be pulled:\n%s", report)
	}
	if line := row(t, report, "linux/arm64", "FFmpeg 9.1"); !strings.Contains(line, "no matching manifest for linux/arm64") {
		t.Errorf("the pull's own message is not shown: %s", line)
	}
}

func TestARebuildOrARecordOfAnotherCommitIsCaughtOnTheImageThatShowsIt(t *testing.T) {
	for _, side := range []string{"published", "rebuilt"} {
		t.Run(side, func(t *testing.T) {
			s := newScene(t)
			s.image("linux/amd64", side).labels[labelRevision] = strings.Repeat("a", 40)
			report, err := s.run(t)
			if err == nil {
				t.Fatalf("run passed:\n%s", report)
			}
			if line := row(t, report, "linux/amd64", "Labelled with the recorded commit"); !strings.Contains(line, "FAIL: the "+side+" image") {
				t.Errorf("the row does not fail the %s image: %s", side, line)
			}
			if !strings.Contains(report, "| linux/arm64 | PASS |") {
				t.Errorf("a label on one platform failed another:\n%s", report)
			}
		})
	}
}

func TestAContractThatIsNotTheRecordedOneIsCaught(t *testing.T) {
	for _, side := range []string{"published", "rebuilt"} {
		t.Run(side, func(t *testing.T) {
			s := newScene(t)
			image := s.image("linux/arm64", side)
			image.contract = append(slices.Clone(image.contract), '\n')
			report, err := s.run(t)
			if err == nil {
				t.Fatalf("run passed:\n%s", report)
			}
			if line := row(t, report, "linux/arm64", "Serves the recorded contract"); !strings.Contains(line, "FAIL: the "+side+" image shows") {
				t.Errorf("the row does not fail the %s image: %s", side, line)
			}
		})
	}
}

func TestAnApiRoleThatEndsIsReportedAtOnceWithWhatItPrinted(t *testing.T) {
	s := newScene(t)
	// Reached only if the role's ending goes unnoticed, which the test then fails on.
	s.v.wait = waiting{limit: 5 * time.Second, every: time.Millisecond}
	s.image("linux/amd64", "rebuilt").apiEnds = true
	report, err := s.run(t)
	if err == nil {
		t.Fatalf("run passed:\n%s", report)
	}
	line := row(t, report, "linux/amd64", "Serves the recorded contract")
	if !strings.Contains(line, "the api role exited") || !strings.Contains(line, "fatal: no database") {
		t.Errorf("the row does not say that the role ended and what it printed: %s", line)
	}
	s.wantNothingRunning(t)
}

func TestAnApiRoleThatNeverAnswersIsGivenUpOn(t *testing.T) {
	s := newScene(t)
	s.v.wait = waiting{limit: 50 * time.Millisecond, every: time.Millisecond}
	s.image("linux/amd64", "rebuilt").contract = nil
	report, err := s.run(t)
	if err == nil {
		t.Fatalf("run passed:\n%s", report)
	}
	if line := row(t, report, "linux/amd64", "Serves the recorded contract"); !strings.Contains(line, "was not ready within 50ms") {
		t.Errorf("the row does not say that the role never answered: %s", line)
	}
	s.wantNothingRunning(t)
}

func TestWhatWasStartedIsRemovedWhenTheRunIsCancelledHalfway(t *testing.T) {
	s := newScene(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.fake.afterStart = cancel
	var out strings.Builder
	if err := s.v.run(ctx, &out); err == nil {
		t.Fatalf("a cancelled run passed:\n%s", out.String())
	}
	if len(s.fake.live) != 0 {
		t.Errorf("a cancelled run left %v", s.fake.live)
	}
}

// Cancelling kills the docker command, not the container its daemon made: a
// probe that was running then is found only by the label it was started with.
func TestAProbeThatWasRunningWhenTheRunIsCancelledIsRemovedWithTheRest(t *testing.T) {
	for name, cutAt := range map[string]func(args []string) bool{
		"a command run in the image":     func(args []string) bool { return slices.Contains(args, "--entrypoint") },
		"the image started with no role": func(args []string) bool { return !slices.Contains(args, "--entrypoint") },
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			cut := false
			s.fake.duringProbe = func(args []string) {
				if !cut && cutAt(args) {
					cut = true
					cancel()
				}
			}
			var out strings.Builder
			if err := s.v.run(ctx, &out); err == nil {
				t.Fatalf("a cancelled run passed:\n%s", out.String())
			}
			if !cut {
				t.Fatal("the run was never cancelled during a probe")
			}
			s.wantNothingRunning(t)
		})
	}
}

func TestAPostgresThatEndsIsReportedAtOnceWithWhatItPrinted(t *testing.T) {
	s := newScene(t)
	// Reached only if the database's ending goes unnoticed, which the test then fails on.
	s.v.wait = waiting{limit: 5 * time.Second, every: time.Millisecond}
	s.fake.postgresEnds = true
	report, err := s.run(t)
	if err == nil {
		t.Fatalf("run passed:\n%s", report)
	}
	for _, platform := range published {
		line := row(t, report, platform, "Serves the recorded contract")
		if !strings.Contains(line, "the database did not start: Postgres exited") || !strings.Contains(line, "no space left on device") {
			t.Errorf("%s: the row does not say that the database ended and what it printed: %s", platform, line)
		}
	}
	s.wantNothingRunning(t)
}

func TestAnApiRoleIsRemovedBeforeTheNextOneStarts(t *testing.T) {
	s := newScene(t)
	most := 0
	s.fake.afterStart = func() {
		running := 0
		for name, kind := range s.fake.live {
			if kind == "container" && strings.Contains(name, "-api-") {
				running++
			}
		}
		most = max(most, running)
	}
	if report, err := s.run(t); err != nil {
		t.Fatalf("run = %v\n%s", err, report)
	}
	if most != 1 {
		t.Errorf("%d api roles ran at once, want each removed before the next starts", most)
	}
}

func TestAContainerThatCannotBeRemovedIsReportedEvenWhenEveryCheckPassed(t *testing.T) {
	s := newScene(t)
	s.fake.removalFails = "removal of a container is already in progress"
	report, err := s.run(t)
	if err == nil || !strings.Contains(err.Error(), "removal of a container is already in progress") {
		t.Errorf("run = %v, want the failure to remove what it started", err)
	}
	if strings.Contains(report, "FAIL") {
		t.Errorf("the checks failed too:\n%s", report)
	}
}

func TestPlatformsThatAreNotAskedForAreNeitherRunNorMistakenForPassing(t *testing.T) {
	s := newScene(t)
	s.v.platforms = []string{"linux/amd64"}
	report, err := s.run(t)
	if err != nil {
		t.Fatalf("run = %v\n%s", err, report)
	}
	if !strings.Contains(report, "| linux/arm64 | NOT CHECKED") || strings.Contains(report, "| linux/arm64 | PASS") {
		t.Errorf("the report does not say the platform was not checked:\n%s", report)
	}
	for _, pulled := range s.fake.pulled {
		if strings.Contains(pulled, "arm64") {
			t.Errorf("pulled %q, which was not asked for", pulled)
		}
	}
}

// A rebuild that names only the host's architecture pushes an index of that
// platform's image and its attestation, which the platforms flag is there to check.
func TestARebuildOfOnePlatformIsCheckedOnThatPlatformAndFailsOnTheOther(t *testing.T) {
	one := indexOf(image("linux", "amd64", digestOf('1'), ""), attestation("unknown", "unknown", digestOf('3')))
	rebuiltOfOne := func(t *testing.T, platforms ...string) *scene {
		s := newScene(t)
		s.v.rebuilt = "localhost:5000/jellyscale-rebuild@sha256:" + hexSum(one)
		s.fake.indexes[s.v.rebuilt] = string(one)
		s.v.platforms = platforms
		return s
	}
	t.Run("asked for that platform alone", func(t *testing.T) {
		report, err := rebuiltOfOne(t, "linux/amd64").run(t)
		if err != nil || !strings.Contains(report, "| linux/amd64 | PASS |") {
			t.Errorf("run = %v, want the platform to pass:\n%s", err, report)
		}
	})
	t.Run("asked for both", func(t *testing.T) {
		report, err := rebuiltOfOne(t, published...).run(t)
		if err == nil || !strings.Contains(report, "| linux/amd64 | PASS |") {
			t.Fatalf("run = %v, want the platform it holds to pass and the run to fail:\n%s", err, report)
		}
		if line := row(t, report, "linux/arm64", "FFmpeg 9.1"); !strings.Contains(line, "FAIL: the rebuilt image: the image index holds no image for linux/arm64") {
			t.Errorf("the platform the rebuild lacks does not fail with why: %s", line)
		}
	})
}

func TestAVersionTagThatNowNamesAnotherIndexIsCaught(t *testing.T) {
	s := newScene(t)
	s.fake.indexes[s.rec.Image.Reference] += "\n"
	report, err := s.run(t)
	if err == nil || !strings.Contains(report, "| The version tag still names the recorded image index | FAIL: ghcr.io/example/jellyscale:1.2.3 names the index sha256:") {
		t.Errorf("run = %v; the report does not fail the tag:\n%s", err, report)
	}
}

func TestACheckoutThatIsNotTheRecordedCommitAsCommittedIsCaught(t *testing.T) {
	for name, tc := range map[string]struct {
		head, status string
		err          error
		want         string
	}{
		"another commit":        {head: strings.Repeat("a", 40), want: "is at " + strings.Repeat("a", 40) + ", not the recorded commit"},
		"changes not made":      {head: testCommit, status: " M internal/contract/contract.go", want: "uncommitted changes"},
		"a tree git can't read": {err: fmt.Errorf("git rev-parse: not a git repository"), want: "not a git repository"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t)
			s.v.checkout = func(context.Context) (string, string, error) { return tc.head, tc.status, tc.err }
			report, err := s.run(t)
			if err == nil || !strings.Contains(report, "| The checkout is the recorded commit, unchanged | FAIL: ") || !strings.Contains(report, tc.want) {
				t.Errorf("run = %v; the report does not fail the checkout with %q:\n%s", err, tc.want, report)
			}
		})
	}
	if got := headProblem(testCommit, testCommit, ""); got != "" {
		t.Errorf("the recorded commit, clean, is refused: %s", got)
	}
}

func TestAReleaseFileChangedAfterTheReleaseIsNamed(t *testing.T) {
	for name, tc := range map[string]struct {
		file   string
		change func(old string) string
		want   string
	}{
		"the contract":        {"contract.json", func(old string) string { return old + "\n" }, "contract.json"},
		"the sums":            {"SHA256SUMS", func(old string) string { return strings.Replace(old, "0", "1", 1) }, "SHA256SUMS"},
		"the record's hash":   {"release.json", func(old string) string { return strings.Replace(old, `"sha256": "`, `"sha256": "0`, 1) }, "release.json"},
		"the image index":     {"image-index.json", func(old string) string { return old + " " }, "hashes to"},
		"a file that is gone": {"contract.json", nil, "or missing: contract.json"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t)
			path := filepath.Join(s.v.dir, tc.file)
			old, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.change == nil {
				err = os.Remove(path)
			} else {
				err = os.WriteFile(path, []byte(tc.change(string(old))), 0o644)
			}
			if err != nil {
				t.Fatal(err)
			}
			_, in, err := readRecord(s.v.dir)
			if err != nil {
				t.Fatal(err)
			}
			if got := s.v.filesProblem(in); !strings.Contains(got, tc.want) {
				t.Errorf("filesProblem = %q, want it to hold %q", got, tc.want)
			}
		})
	}
	s := newScene(t)
	_, in, err := readRecord(s.v.dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.v.filesProblem(in); got != "" {
		t.Errorf("the files as written are refused: %s", got)
	}
}

func TestARecordThatCannotBeVerifiedStopsTheRunBeforeDockerIsAsked(t *testing.T) {
	for name, change := range map[string]func(string) string{
		"not JSON":              func(string) string { return "{" },
		"another schema":        func(old string) string { return strings.Replace(old, `"schema": 1`, `"schema": 2`, 1) },
		"no version in the tag": func(old string) string { return strings.Replace(old, "jellyscale:1.2.3", "jellyscale", 1) },
		"no commit":             func(old string) string { return strings.Replace(old, testCommit, "abc", 1) },
		// What the record names is pulled, so a value docker would read as an option is refused first.
		"a digest that is not a SHA-256": func(old string) string {
			return strings.Replace(old, buildxIndexDigest, "sha1:"+strings.Repeat("a", 40), 1)
		},
		"a digest that is an option": func(old string) string { return strings.Replace(old, buildxIndexDigest, "--privileged", 1) },
	} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t)
			path := filepath.Join(s.v.dir, "release.json")
			old, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(change(string(old))), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := s.run(t); err == nil || s.fake.asked != 0 {
				t.Errorf("run = %v after %d docker commands, want a refusal before any", err, s.fake.asked)
			}
		})
	}
	s := newScene(t)
	s.v.dir = filepath.Join(t.TempDir(), "absent")
	if _, err := s.run(t); err == nil || s.fake.asked != 0 {
		t.Errorf("run = %v after %d docker commands on a directory that is not there", err, s.fake.asked)
	}
}

func TestVerifyRefusesWhatItCouldNotRun(t *testing.T) {
	dir := t.TempDir() // Holds no release, so that nothing that gets past a refusal gets as far as docker.
	postgres := "postgres@" + digestOf('f')
	for name, tc := range map[string]struct {
		args []string
		want string // what the refusal says, since without it the missing release would refuse too
	}{
		"no flags":                           {nil, "give -release"},
		"no Postgres":                        {[]string{"-release", dir, "-rebuilt", rebuiltRef}, "give -release"},
		"a platform that is not published":   {[]string{"-release", dir, "-rebuilt", rebuiltRef, "-postgres", postgres, "-platforms", "linux/amd64,linux/s390x"}, `"linux/s390x" is not one of`},
		"something besides the flags":        {[]string{"-release", dir, "-rebuilt", rebuiltRef, "-postgres", postgres, "extra"}, `unexpected argument "extra"`},
		"a rebuilt image that is an option":  {[]string{"-release", dir, "-rebuilt", "--privileged", "-postgres", postgres}, "-rebuilt"},
		"a rebuilt image of two words":       {[]string{"-release", dir, "-rebuilt", rebuiltRef + " --privileged", "-postgres", postgres}, "-rebuilt"},
		"a rebuilt image by a tag":           {[]string{"-release", dir, "-rebuilt", "localhost:5000/jellyscale-rebuild:1.2.3", "-postgres", postgres}, "-rebuilt"},
		"a Postgres image that is an option": {[]string{"-release", dir, "-rebuilt", rebuiltRef, "-postgres", "-v=/:/host"}, "-postgres"},
		"a Postgres image of two words":      {[]string{"-release", dir, "-rebuilt", rebuiltRef, "-postgres", "postgres:18 --privileged"}, "-postgres"},
	} {
		t.Run(name, func(t *testing.T) {
			if err := run(append([]string{"verify"}, tc.args...), io.Discard); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("verify %v = %v, want a refusal that says %q", tc.args, err, tc.want)
			}
		})
	}
}

func TestTheSettingsAndSecretsItStartsAnApiRoleWithAreOnesTheServerAccepts(t *testing.T) {
	path, cleanup, err := writeSettings("a-database-host", "v1")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	clientSecret, sealKey := secrets()
	t.Setenv("JELLYSCALE_IDENTITY_CLIENT_SECRET", clientSecret)
	t.Setenv("JELLYSCALE_IDENTITY_SEAL_KEY", sealKey)
	got, err := config.Read(path)
	if err != nil {
		t.Fatalf("the server does not accept the settings: %v", err)
	}
	if got.Database.Host != "a-database-host" || !strings.HasSuffix(got.Listen, ":"+apiPort) {
		t.Errorf("the server reads host %q and listen %q from them", got.Database.Host, got.Listen)
	}
	if _, _, err := config.IdentitySecrets(); err != nil {
		t.Errorf("the server does not accept the secrets: %v", err)
	}
	// The role runs as UID 1000, who is not whoever runs this.
	for file, mode := range map[string]os.FileMode{filepath.Dir(path): 0o755, path: 0o644} {
		if info, err := os.Stat(file); err != nil || info.Mode().Perm() != mode {
			t.Errorf("%s is %v (%v), want %v", file, info.Mode().Perm(), err, mode)
		}
	}
}
