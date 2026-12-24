package transcode

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"jellyscale/internal/mediatool"
	playback "jellyscale/internal/spec"
)

// A worker's rehearsal is a short live 4K HDR to 1080p SDR tone map of a generated picture, run when its probe is. The
// probe reads one CPU; a tone map is held by how its filters and x264 share all of them, so a worker of a few fast CPUs
// that keeps one in real time is told from one whose every CPU is slow.
const (
	// rehearsalFrames is 2 s of film at 24 fps.
	rehearsalFrames = 48
	// rehearsalTimeout bounds a rehearsal: one that runs past it made the picture no faster than a fifth of real time.
	rehearsalTimeout = 10 * time.Second
	// rehearsalToFilm turns the rehearsal's speed into a film's, which also has to be decoded and holds more detail.
	// On the reference machine held to one CPU a rehearsal ran at 0.73 times real time beside 0.47 for a test film's
	// conversion, and held to four, 1.9 beside 0.98 to 1.11.
	rehearsalToFilm = 0.6
)

// benchTime is ffmpeg's own clock for a run (-benchmark), which leaves out its start-up.
var benchTime = regexp.MustCompile(`rtime=([0-9.]+)s`)

// Rehearse is how many times real time the rehearsal ran on the worker's CPUs.
func (k *osKernel) Rehearse(ctx context.Context) (float64, error) {
	return rehearse(ctx, k.Allotment(), rehearsalTimeout)
}

func rehearse(parent context.Context, cpus float64, timeout time.Duration) (float64, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	res, err := mediatool.Run(ctx, "ffmpeg", rehearsalArgs(cpus), mediatool.Options{OfTranscode: true})
	film := float64(rehearsalFrames) / 24
	switch {
	case parent.Err() != nil: // The caller's end is not the rehearsal's own: it measured nothing.
		return 0, fmt.Errorf("the tone-map rehearsal was cut off: %w", parent.Err())
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return film / timeout.Seconds(), nil // It ran no faster than this.
	case err != nil:
		return 0, fmt.Errorf("the tone-map rehearsal's ffmpeg failed: %w", err)
	}
	match := benchTime.FindSubmatch(res.Stderr)
	if match == nil {
		return 0, errors.New("the tone-map rehearsal's ffmpeg said nothing of the time it took")
	}
	seconds, err := strconv.ParseFloat(string(match[1]), 64)
	if err != nil || seconds <= 0 {
		return 0, fmt.Errorf("the tone-map rehearsal's ffmpeg said it took %q seconds", match[1])
	}
	return film / seconds, nil
}

// rehearsalArgs is the tone map Command makes of a 4K HDR film, of a generated picture: the same filter chain, encoder
// settings, bitrate cap and thread cap, nothing written.
func rehearsalArgs(cpus float64) []string {
	enc := encoderForWorker(rehearsedSpec, cpus)
	size := fmt.Sprintf("%d:%d", rehearsedSpec.Width, rehearsedSpec.Height)
	bitrate := playback.SDRBitsPerPixel * int64(rehearsedSpec.Width*rehearsedSpec.Height)
	args := []string{"-nostdin", "-hide_banner", "-nostats", "-benchmark", "-v", "info",
		"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24", "-frames:v", strconv.Itoa(rehearsalFrames),
		"-vf", "format=yuv420p10le,setparams=color_primaries=bt2020:color_trc=" + rehearsedSpec.ToneMap +
			":colorspace=bt2020nc:range=tv,scale=" + size + ":flags=bicubic," + playback.ToneMapFilter(rehearsedSpec.ToneMap),
		"-threads", strconv.Itoa(enc.threads)}
	args = append(args, enc.videoArgs...)
	return append(args, "-crf", "23", "-maxrate", strconv.FormatInt(bitrate, 10), "-bufsize", strconv.FormatInt(2*bitrate, 10),
		"-x264-params", enc.params, "-forced-idr", "1", "-f", "null", "-")
}
