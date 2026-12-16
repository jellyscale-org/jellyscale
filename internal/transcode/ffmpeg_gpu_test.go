package transcode

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	playback "jellyscale/internal/spec"
)

// A GPU job reaches ffmpeg through mediatool.Command, so it keeps the VAAPI
// driver variables and none of the worker's secrets.
func TestGPUCommandCarriesTheDriverEnvironmentAndNoWorkerSecret(t *testing.T) {
	t.Setenv("LIBVA_DRIVER_NAME", "iHD")
	t.Setenv("LIBVA_DRIVERS_PATH", "/usr/lib/x86_64-linux-gnu/dri")
	t.Setenv("JELLYSCALE_DATABASE_PASSWORD", "sentinel-database-password")
	spec := playback.Spec{AudioIndex: 1, VideoBitrate: 1_500_000, AudioBitrate: 128_000,
		Width: 640, Height: 360, Level: 40, SourceCodec: "hevc"}
	cmd, err := Command(context.Background(), "/media/film.mkv", spec, 0, t.TempDir(), "", nil, x264,
		gpuDecode{device: "/dev/dri/renderD128", profile: DecodeHEVC10})
	if err != nil {
		t.Fatal(err)
	}
	has := func(name string) bool {
		prefix := name + "="
		return slices.ContainsFunc(cmd.Env, func(entry string) bool { return strings.HasPrefix(entry, prefix) })
	}
	for _, name := range []string{"LIBVA_DRIVER_NAME", "LIBVA_DRIVERS_PATH"} {
		if !has(name) {
			t.Errorf("the GPU command's environment lacks %s", name)
		}
	}
	if has("JELLYSCALE_DATABASE_PASSWORD") {
		t.Error("the GPU command's environment carries the worker's database password")
	}
}

// withGPU is the CPU command's arguments with exactly the two things a GPU
// decode changes: options on the film input, and the download prefix of the
// picture chain. Everything else, including the spec and the encoder, is put
// there by the same code as the CPU path.
func withGPU(cpu []string, decode gpuDecode) []string {
	out := slices.Clone(cpu)
	at := slices.Index(out, "-i")
	out = slices.Concat(out[:at], decode.input(), out[at:])
	vf := slices.Index(out, "-vf") + 1
	out[vf] = decode.filters() + out[vf]
	return out
}

func countArg(args []string, want string) int {
	n := 0
	for _, arg := range args {
		if arg == want {
			n++
		}
	}
	return n
}

func TestGPUCommandChangesOnlyDecodeAndDownload(t *testing.T) {
	spec := playback.Spec{AudioIndex: 1, VideoBitrate: 1_500_000, AudioBitrate: 128_000,
		Width: 640, Height: 360, Level: 40, SourceCodec: "hevc"}
	hash := spec.Hash()
	dir := t.TempDir()
	cpu, err := Command(context.Background(), "/media/film.mkv", spec, 0, dir, "", nil, x264, gpuDecode{})
	if err != nil {
		t.Fatal(err)
	}
	for _, profile := range []DecodeProfile{DecodeH264, DecodeHEVC, DecodeHEVC10} {
		t.Run(string(profile), func(t *testing.T) {
			decode := gpuDecode{device: "/dev/dri/renderD128", profile: profile}
			gpu, err := Command(context.Background(), "/media/film.mkv", spec, 0, dir, "", nil, x264, decode)
			if err != nil {
				t.Fatal(err)
			}
			if want := withGPU(cpu.Args, decode); !reflect.DeepEqual(gpu.Args, want) {
				t.Fatalf("GPU arguments differ from the CPU ones beyond the decode input and download:\n got %q\nwant %q", gpu.Args, want)
			}
			if n := countArg(gpu.Args, "-hwaccel"); n != 1 {
				t.Fatalf("the film and its sound both got decode options (%d)", n)
			}
			if !slices.Contains(gpu.Args, "/dev/dri/renderD128") {
				t.Fatalf("the device is not in the arguments: %q", gpu.Args)
			}
			if spec.Hash() != hash {
				t.Fatalf("GPU decode changed the spec hash from %s to %s", hash, spec.Hash())
			}
		})
	}
}

func TestGPUCommandKeepsToneMapAndTheRestOfTheChain(t *testing.T) {
	spec := playback.Spec{AudioIndex: -1, VideoBitrate: 1_500_000,
		Width: 1920, Height: 1080, Level: 40, SourceCodec: "hevc", ToneMap: playback.PQ}
	dir := t.TempDir()
	cpu, err := Command(context.Background(), "/media/film.mkv", spec, 0, dir, "", nil, x264, gpuDecode{})
	if err != nil {
		t.Fatal(err)
	}
	decode := gpuDecode{device: "/dev/dri/renderD128", profile: DecodeHEVC10}
	gpu, err := Command(context.Background(), "/media/film.mkv", spec, 0, dir, "", nil, x264, decode)
	if err != nil {
		t.Fatal(err)
	}
	if want := withGPU(cpu.Args, decode); !reflect.DeepEqual(gpu.Args, want) {
		t.Fatalf("a tone-mapped job's GPU arguments differ from the CPU ones beyond decode and download:\n got %q\nwant %q", gpu.Args, want)
	}
	// Tone mapping is still the CPU filter chain, not a GPU tone map.
	if vf := after(gpu.Args, "-vf", 0); !strings.Contains(vf, playback.ToneMapFilter(playback.PQ)) {
		t.Fatalf("the tone-map filter is gone from %q", vf)
	}
}
