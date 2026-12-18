package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

const (
	labelRevision = "org.opencontainers.image.revision"
	labelVersion  = "org.opencontainers.image.version"
)

// wanted are the encoders, the filter and the hardware acceleration the
// server's integration tests need FFmpeg to be built with.
var wanted = []string{"encoder:libx264", "encoder:libx265", "encoder:libsvtav1", "filter:subtitles", "hwaccel:vaapi"}

// amd64Driver is the Intel media driver, which only the amd64 image carries.
const amd64Driver = "iHD_drv_video.so"

// observation is what one probe saw of an image, or why it saw nothing.
type observation struct {
	value string
	err   error
}

func seen(value string) observation { return observation{value: value} }
func unseen(err error) observation  { return observation{err: err} }

// facts are what one image shows when it runs as one platform.
type facts struct {
	architecture observation // the architecture the image's own dpkg reports
	revision     observation // the revision label
	version      observation // the version label
	startsAs     observation // its entrypoint, command, user and working directory
	environment  observation // the environment it starts with
	refusal      observation // what it prints and exits with when no role is named
	ffmpeg       observation // the first line of ffmpeg -version
	ffprobe      observation // the first line of ffprobe -version
	capabilities observation // which of wanted it has
	drivers      observation // the media drivers it carries
	contract     observation // the SHA-256 of what its api role answers as the contract
}

// all lists every observation, so a failure that stops every probe can set them in one go.
func (f *facts) all() []*observation {
	return []*observation{&f.architecture, &f.revision, &f.version, &f.startsAs, &f.environment, &f.refusal,
		&f.ffmpeg, &f.ffprobe, &f.capabilities, &f.drivers, &f.contract}
}

// A check is one thing the published image and the rebuilt one are compared on.
type check struct {
	name      string
	published observation
	rebuilt   observation
	// want is what each image must show by itself. Without it, two images that
	// cannot run would both show nothing and pass for equal, and two that agree
	// on a wrong value would pass. Nil when only the two agreeing matters.
	want func(value string) error
	// same is whether both must show the same value. A patch version of FFmpeg
	// or Debian moves between builds, so only what the server needs of them is
	// compared.
	same bool
}

// problem is why the check fails, or empty when it passes.
func (c check) problem() string {
	for _, side := range []struct {
		name string
		seen observation
	}{{"published", c.published}, {"rebuilt", c.rebuilt}} {
		if side.seen.err != nil {
			return fmt.Sprintf("the %s image: %v", side.name, side.seen.err)
		}
		if c.want == nil {
			continue
		}
		if err := c.want(side.seen.value); err != nil {
			return fmt.Sprintf("the %s image %v", side.name, err)
		}
	}
	if c.same && c.published.value != c.rebuilt.value {
		return "the two images show different values"
	}
	return ""
}

// checksFor are the checks the images of one platform must pass, whatever the
// release record names: the commit, version and contract hash it records are
// what both images must show.
func checksFor(rec record, platform string, published, rebuilt facts) []check {
	_, architecture, _ := strings.Cut(platform, "/")
	// Only amd64 carries the Intel driver, and on every platform the two must agree on what they carry.
	driver := lists(amd64Driver)
	if architecture != "amd64" {
		driver = lacks(amd64Driver)
	}
	return []check{
		{"Runs as " + platform, published.architecture, rebuilt.architecture, shows(architecture), false},
		{"Labelled with the recorded commit", published.revision, rebuilt.revision, shows(rec.Commit), false},
		{"Labelled with the recorded version", published.version, rebuilt.version, shows(rec.Version), false},
		{"Starts the same way", published.startsAs, rebuilt.startsAs, startsAsJellyscale, true},
		{"Starts with the same environment", published.environment, rebuilt.environment, nil, true},
		{"Refuses to start with no role named", published.refusal, rebuilt.refusal, refuses, true},
		{"FFmpeg 9.1", published.ffmpeg, rebuilt.ffmpeg, versionIs("ffmpeg"), false},
		{"FFprobe 9.1", published.ffprobe, rebuilt.ffprobe, versionIs("ffprobe"), false},
		{"Has the encoders, filter and acceleration the server needs", published.capabilities, rebuilt.capabilities, lists(wanted...), true},
		{"Carries the same media drivers", published.drivers, rebuilt.drivers, driver, true},
		{"Serves the recorded contract", published.contract, rebuilt.contract, shows("sha256:" + rec.Contract.SHA256), false},
	}
}

func shows(want string) func(string) error {
	return func(got string) error {
		if got != want {
			return fmt.Errorf("shows %q, not %q", got, want)
		}
		return nil
	}
}

// lists wants every name to be one of the words of the value.
func lists(names ...string) func(string) error {
	return func(value string) error {
		have := strings.Fields(value)
		missing := slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(have, name) })
		if len(missing) > 0 {
			return fmt.Errorf("lacks %s", strings.Join(missing, ", "))
		}
		return nil
	}
}

// lacks wants the name not to be one of the words of the value.
func lacks(name string) func(string) error {
	return func(value string) error {
		if slices.Contains(strings.Fields(value), name) {
			return fmt.Errorf("carries %s", name)
		}
		return nil
	}
}

func versionIs(tool string) func(string) error {
	form := regexp.MustCompile("^" + tool + ` version 9\.1(\D|$)`)
	return func(line string) error {
		if !form.MatchString(line) {
			return fmt.Errorf("shows %q, not %s 9.1", line, tool)
		}
		return nil
	}
}

// startsAsJellyscale is what the documented image promises of how it starts:
// the jellyscale command, run by UID 1000.
func startsAsJellyscale(value string) error {
	var config imageConfig
	if err := json.Unmarshal([]byte(value), &config); err != nil {
		return err
	}
	if !slices.Equal(config.Entrypoint, []string{"jellyscale"}) {
		return fmt.Errorf("has the entrypoint %q, not jellyscale", config.Entrypoint)
	}
	if uid, _, _ := strings.Cut(config.User, ":"); uid != "1000" {
		return fmt.Errorf("runs as user %q, not UID 1000", config.User)
	}
	return nil
}

// refuses is what the server does when started with no role: print why and exit 1.
func refuses(value string) error {
	if !strings.HasPrefix(value, "exit 1: Not started:") {
		return fmt.Errorf("shows %q, not a refusal that exits 1 and starts with Not started:", value)
	}
	return nil
}
