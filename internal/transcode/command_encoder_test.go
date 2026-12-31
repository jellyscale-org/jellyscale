package transcode

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
)

// after returns the value that follows the nth (from 0) occurrence of flag.
func after(args []string, flag string, nth int) string {
	for i, a := range args {
		if a == flag {
			if nth == 0 {
				return args[i+1]
			}
			nth--
		}
	}
	return "<none>"
}

// Command's seeks and drop are the plan's, for each kind of source and audio,
// with the probes held at the values the plan's table uses.
func TestCommandCutsWhereThePlanSays(t *testing.T) {
	for _, tc := range []struct {
		name              string
		p                 probes
		spec              playback.Spec
		video, aac, drops string
	}{
		{"ntsc, re-encoded audio", atZero, base, "20.009573", "19.840000", `noise=drop=lt(pts\,957440)`},
		{"shifted, re-encoded audio", shifted, base, "20.009573", "19.840000", `noise=drop=lt(pts\,1317440)`},
		{"negative start, re-encoded audio", early, base, "20.009573", "20.330667", `noise=drop=lt(pts\,956992)`},
		{"ntsc, copied audio", atZero, copied, "20.009573", "18.000000", `noise=drop=lt(pts*tb\,19.936582)`},
		{"shifted, copied audio", shifted, copied, "20.009573", "18.000000", `noise=drop=lt(pts*tb\,27.444082)`},
		{"ntsc, no audio", atZero, silent, "20.009573", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.p.shim(t)
			cmd, err := callCommand(context.Background(), "/media/film.mkv", tc.spec, 5, t.TempDir(), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := after(cmd.Args, "-ss", 0); got != tc.video {
				t.Errorf("video -ss %s, want %s", got, tc.video)
			}
			if tc.aac == "" {
				if n := strings.Count(strings.Join(cmd.Args, " "), "-i /media/film.mkv"); n != 1 {
					t.Errorf("the film is opened %d times, want 1 for a spec with no audio", n)
				}
				if slices.Contains(cmd.Args, "-bsf:a") || strings.Count(strings.Join(cmd.Args, " "), " -ss ") != 1 {
					t.Errorf("no audio, yet: %v", cmd.Args)
				}
				return
			}
			if got := after(cmd.Args, "-ss", 1); got != tc.aac {
				t.Errorf("audio -ss %s, want %s", got, tc.aac)
			}
			if got := after(cmd.Args, "-bsf:a", 0); got != tc.drops {
				t.Errorf("-bsf:a %s, want %s", got, tc.drops)
			}
		})
	}
}

// Segment 0 starts at 0 and drops nothing, for a source that starts anywhere,
// including when a burned track makes Command read the timing.
func TestCommandSegmentZeroSeeksToZeroAndDropsNothing(t *testing.T) {
	for _, p := range []probes{atZero, shifted, early} {
		for name, spec := range map[string]playback.Spec{"re-encoded": withSubtitle(base, 2), "copied": withSubtitle(copied, 2)} {
			t.Run(p.start+" "+name, func(t *testing.T) {
				p.shim(t)
				cmd, err := callCommand(context.Background(), "/media/film.mkv", spec, 0, t.TempDir(), sampleASS, nil)
				if err != nil {
					t.Fatal(err)
				}
				if got := after(cmd.Args, "-ss", 0); got != "0.000000" {
					t.Errorf("video -ss %s, want 0.000000", got)
				}
				if got := after(cmd.Args, "-ss", 1); got != "0.000000" {
					t.Errorf("audio -ss %s, want 0.000000", got)
				}
				if slices.Contains(cmd.Args, "-bsf:a") {
					t.Errorf("a drop at segment 0: %v", cmd.Args)
				}
				if strings.Contains(strings.Join(cmd.Args, " "), "-0.000000") {
					t.Errorf("a negative zero: %v", cmd.Args)
				}
			})
		}
	}
}

// What belongs to x264 is the encoder description's: a description with other
// arguments or another delay changes the arguments and the audio cut.
func TestCommandTakesTheEncoderFromItsDescription(t *testing.T) {
	// Today's description makes today's arguments.
	atZero.shim(t)
	if want := []string{"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-level", "51"}; !slices.Equal(x264.videoArgs, want) {
		t.Errorf("x264's video arguments are %v, want %v", x264.videoArgs, want)
	}
	if want := "bframes=2:b-adapt=0:open-gop=0:scenecut=0:keyint=100000"; x264.params != want {
		t.Errorf("x264's parameters are %q, want %q", x264.params, want)
	}
	if x264.reorderFrames != 2 {
		t.Errorf("x264 holds back %d frames, want 2", x264.reorderFrames)
	}

	other := encoder{
		videoArgs:     []string{"-c:v", "libx264", "-preset", "fast", "-profile:v", "main", "-level", "41"},
		params:        "bframes=3:b-adapt=0:open-gop=0:scenecut=0",
		reorderFrames: 3,
	}
	for _, copiedAudio := range []bool{false, true} {
		t.Run(fmt.Sprintf("copied audio %v", copiedAudio), func(t *testing.T) {
			spec := base
			if copiedAudio {
				spec = copied
			}
			plain, err := callCommand(context.Background(), "/media/film.mkv", spec, 5, t.TempDir(), "", nil)
			if err != nil {
				t.Fatal(err)
			}
			cmd, err := Command(context.Background(), "/media/film.mkv", spec, 5, t.TempDir(), "", nil, other, gpuDecode{})
			if err != nil {
				t.Fatal(err)
			}
			if !containsRun(cmd.Args, other.videoArgs) {
				t.Errorf("the description's video arguments are not in %v", cmd.Args)
			}
			if slices.Contains(cmd.Args, "veryfast") {
				t.Errorf("x264's preset is still in %v", cmd.Args)
			}
			if got := after(cmd.Args, "-x264-params", 0); got != other.params {
				t.Errorf("-x264-params %s, want %s", got, other.params)
			}
			// The audio is cut where this encoder's keyframe is, the plan's answer.
			// The first frame at the cut and the grid are what the stand-ins say.
			_, aac, drop := seamPlan(other, 0, ntsc, 20.02, -1024, copiedAudio, 5)
			if got := after(cmd.Args, "-bsf:a", 0); got != drop {
				t.Errorf("-bsf:a %s, want %s", got, drop)
			}
			if got := after(cmd.Args, "-ss", 1); got != seconds(aac) {
				t.Errorf("audio -ss %s, want %s", got, seconds(aac))
			}
			// And it is a different cut from x264's, so the description is read.
			if got, was := after(cmd.Args, "-bsf:a", 0), after(plain.Args, "-bsf:a", 0); got == was {
				t.Errorf("another delay cut the audio where x264's does: %s", got)
			}
		})
	}
}

// Tone-map jobs on a worker cap the encoder's threads to 1.25 times its CPUs;
// other jobs and the default encoder leave ffmpeg's thread count alone.
func TestToneMapWorkersCapEncoderThreads(t *testing.T) {
	hdr := playback.Spec{AudioIndex: 1, AudioBitrate: 192_000, SourceHeight: 2160}.
		FramedHDR(3840, 2160, 153, "hevc", "hevc", playback.PQ)
	for _, tc := range []struct {
		name string
		spec playback.Spec
		cpus float64
		want int
	}{
		{"4 CPUs", toneMap, 4, 5},
		{"6 CPUs", toneMap, 6, 8},
		{"fractional CPUs round up", toneMap, 2.5, 4},
		{"no CPUs", toneMap, 0, 0},
		{"SDR re-encode", base, 4, 0},
		{"HDR re-encode", hdr, 4, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := encoderForWorker(tc.spec, tc.cpus).threads; got != tc.want {
				t.Errorf("encoderForWorker(%+v, %v).threads = %d, want %d", tc.spec, tc.cpus, got, tc.want)
			}
		})
	}
	if got := encoderFor(toneMap).threads; got != 0 {
		t.Errorf("encoderFor(tone map).threads = %d, want 0", got)
	}
}

// -threads is a per-output option: it follows every input and filter and comes
// before the codec. In ffmpeg 9.1 a manual -threads also sizes a simple -vf
// graph's pools (video 2*N, audio N); a -filter_complex graph keeps its own
// auto-sized threads. Non-tone-map commands carry no -threads.
func TestWorkerThreadsAreAPerOutputOption(t *testing.T) {
	atZero.shim(t)
	for _, tc := range []struct {
		name   string
		spec   playback.Spec
		ass    string
		image  *playback.Stream
		filter string
	}{
		{"picture", toneMap, "", nil, "-vf"},
		{"burned subtitles", withSubtitle(toneMap, 2), sampleASS, nil, "-vf"},
		{"image track", withSubtitle(toneMap, 2), "", &playback.Stream{Index: 2, Width: 1920, Height: 1080, IsImageSubtitleStream: media.Ptr(true)}, "-filter_complex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := Command(context.Background(), "/media/film.mkv", tc.spec, 0, t.TempDir(), tc.ass, tc.image, encoderForWorker(tc.spec, 4), gpuDecode{})
			if err != nil {
				t.Fatal(err)
			}
			at := slices.Index(cmd.Args, "-threads")
			if at < 0 || at+1 >= len(cmd.Args) || cmd.Args[at+1] != "5" {
				t.Fatalf("-threads 5 missing from %v", cmd.Args)
			}
			if filter := slices.Index(cmd.Args, tc.filter); filter < 0 || at < filter {
				t.Errorf("-threads at %d is not after %s in %v", at, tc.filter, cmd.Args)
			}
			lastInput := -1
			for i, arg := range cmd.Args {
				if arg == "-i" {
					lastInput = i
				}
			}
			if lastInput < 0 || at < lastInput {
				t.Errorf("-threads at %d is not after the inputs in %v", at, cmd.Args)
			}
			if codec := slices.Index(cmd.Args, "-c:v"); codec < 0 || at > codec {
				t.Errorf("-threads at %d is not before -c:v in %v", at, cmd.Args)
			}
		})
	}
	plain, err := Command(context.Background(), "/media/film.mkv", base, 0, t.TempDir(), "", nil, encoderForWorker(base, 4), gpuDecode{})
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(plain.Args, "-threads") {
		t.Errorf("a non-tone-map command has -threads: %v", plain.Args)
	}
}

func containsRun(args, run []string) bool {
	for i := 0; i+len(run) <= len(args); i++ {
		if slices.Equal(args[i:i+len(run)], run) {
			return true
		}
	}
	return false
}

// The version and the hashes of the specs change only with a deliberate bump
// of OutputVersion (invariant 59): 5 is the fallback encode of a copy (Spec.Recode), 6 the AV1 one (a worker of 5
// cannot make it, so it must not claim its job), 7 the 10-bit fallback of an HDR copy (a worker of 6 would store an 8-bit picture under its hash),
// 8 a restart's later segments cut where a run from the film's start cuts them (a worker of 7 cut them a frame late),
// 9 a restart of a TS or of a film whose picture starts late cut where that run cuts (a worker of 8 cut them out of step),
// 10 a re-encode signalled and named at the H.264 level its output needs, with square pixels (a worker of 9 signalled 5.1 for all),
// 11 ffmpeg 9.1 and fast_bilinear scaling for bitmap subtitle burn-in,
// 12 single-process SVT-AV1 fallback via RecodeCommand with forced keyframes and scd=0,
// 13 a copied picture's converted sound encoded to the format the device declared (E-AC-3 or AC-3
// surround, or AAC surround) instead of always stereo AAC: a worker of 12 would store stereo AAC
// under the new hash and name it in the playlist as the declared codec,
// 14 prepared renditions encoded with PreparedPreset and PreparedCRF under a prepared spec hash:
// a worker of 13 would drop the Prepared field and store live-encoded segments under the prepared hash,
// 15 live-grid 10-bit HDR re-encodes (x265 and SVT-AV1): a worker of 14 would drop VideoCodec and
// store an 8-bit x264 SDR picture under the HDR hash,
// 16 above-1080p 10-bit HDR live-grid re-encodes (1440p and 4K, x265 pools=8 above 1080p): a worker of
// 15 only priced and tuned live HDR up to 1080p,
// 17 a copy that keeps its Dolby Vision carries the file's configuration box (dvcC or dvvC, and hvcE of a
// profile 7 file): a worker of 16 would store a copy without it under the new hash,
// 18 prepared 10-bit HDR re-encodes with per-encoder prepared preset and CRF settings: a worker of
// 17 rejected prepared HDR specs in Price() and Command().
// 19 workers cap x264's output threads to 1.25 times their CPUs on tone-map jobs: a worker of 18 used
// ffmpeg's automatic 1.5 times and produced slower, different bytes.
// 20 VFR restarts pin ffmpeg's start-of-file output frame rate (and use a 2 ms boundary search slack)
// so old and new workers cannot mix init.mp4 or restart segments under one spec hash.
func TestSpecHashesAndOutputVersionAreUnchanged(t *testing.T) {
	if playback.OutputVersion != 20 {
		t.Errorf("OutputVersion is %d, want 20", playback.OutputVersion)
	}
	plain := playback.Spec{Item: "i", Source: "s", ETag: "e", AudioIndex: 1, VideoBitrate: 1_500_000, AudioBitrate: 128_000, Width: 640, Height: 360}
	if got, want := plain.Hash(), "91f9bb280b6228bc410284319e485bf5"; got != want {
		t.Errorf("hash %s, want %s", got, want)
	}
	rich := withSubtitle(toneMap, 2)
	rich.Item, rich.Source, rich.ETag, rich.AudioCopy = "i", "s", "e", "flac"
	if got, want := rich.Hash(), "9b6847b1e4318d71300e649a5e84c4d6"; got != want {
		t.Errorf("hash %s, want %s", got, want)
	}
}
