//go:build integration

package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// hdrSource is a scanned HDR film, as the scan would store it: the labels, the
// keyframes and the end of the video.
func hdrSource(t *testing.T, film testenv.HDRFilm) (path string, source playback.Source) {
	t.Helper()
	testenv.FFmpeg(t)
	dir := t.TempDir()
	path = filepath.Join(dir, "film.mp4")
	if err := testenv.MakeHDRFilm(path, film); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	keyframes, err := library.ReadKeyframes(ctx, store.NewPosix(dir), "film.mp4", 1<<40, "mp4")
	if err != nil {
		t.Fatal(err)
	}
	end, err := library.ReadVideoEnd(ctx, path, keyframes[len(keyframes)-1])
	if err != nil {
		t.Fatal(err)
	}
	probe, err := library.ProbeInput(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(probe.Reading())
	if err != nil {
		t.Fatal(err)
	}
	var reading media.Reading
	if err := json.Unmarshal(raw, &reading); err != nil {
		t.Fatal(err)
	}
	return path, playback.Source{Container: "mp4", RunTimeTicks: probe.RunTimeTicks, Keyframes: keyframes, VideoEnd: end, Streams: reading.Streams()}
}

// Copying HDR video goes through the worker's own ffmpeg path (CopyCommand and
// the gatherer, as a copy job runs them): the init segment has an hvc1 sample
// entry, the picture keeps its transfer function and the HDR10 and HDR10+
// metadata of its first frame, every segment is built, and the master playlist
// says PQ or HLG, never SDR. A copy that keeps its Dolby Vision, whatever its
// converted sound, carries the source's configuration box (dvvC for profile 8,
// dvcC for 7) with the profile, level and compatibility the master names, so a
// client with a Dolby Vision decoder finds what the playlist promised; one told
// to strip it (the HDR10 base layer of a profile 7 file) carries no box.
func TestCopyOfHDRKeepsTheBaseLayerAndNamesItsRange(t *testing.T) {
	eac3Surround := playback.Spec{AudioIndex: 1, AudioBitrate: 640_000, AudioEncode: "eac3", AudioEncodeChannels: 6, Copy: true}
	stripped := playback.Spec{AudioIndex: 1, AudioBitrate: 128_000, Copy: true, StripDolbyVision: true}
	hdr10 := []string{"Mastering display metadata", "Content light level metadata"}
	hdr10Plus := append(slices.Clone(hdr10), "HDR Dynamic Metadata SMPTE2094-40 (HDR10+)")
	for _, test := range []struct {
		name     string
		film     testenv.HDRFilm
		plan     playback.Spec
		wantType string // The scan's VideoRangeType.
		wantTRC  string
		wantMeta string   // VIDEO-RANGE of the master.
		wantSupp bool     // SUPPLEMENTAL-CODECS in the master.
		wantBox  string   // The Dolby Vision box of the init segment, none for "".
		wantSEI  []string // What the first picture carries for an HDR10 or HDR10+ display.
	}{
		{name: "hdr10", film: testenv.HDRFilm{Base: "pq", Seconds: 12}, plan: copySpec,
			wantType: "HDR10", wantTRC: "smpte2084", wantMeta: "PQ", wantSEI: hdr10},
		{name: "hlg", film: testenv.HDRFilm{Base: "hlg", Seconds: 12}, plan: copySpec,
			wantType: "HLG", wantTRC: "arib-std-b67", wantMeta: "HLG"},
		{name: "dolby vision 8.1", film: testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1, Seconds: 12}, plan: copySpec,
			wantType: "DOVIWithHDR10", wantTRC: "smpte2084", wantMeta: "PQ", wantSupp: true, wantBox: "dvvC", wantSEI: hdr10},
		{name: "dolby vision 8.1 with E-AC-3 surround sound", film: testenv.HDRFilm{Base: "pq", DVProfile: 8, DVCompat: 1, Seconds: 12}, plan: eac3Surround,
			wantType: "DOVIWithHDR10", wantTRC: "smpte2084", wantMeta: "PQ", wantSupp: true, wantBox: "dvvC", wantSEI: hdr10},
		{name: "dolby vision 8.1 with HDR10+", film: testenv.HDRFilm{Base: "pq", HDR10Plus: true, DVProfile: 8, DVCompat: 1, Seconds: 12}, plan: copySpec,
			wantType: "DOVIWithHDR10Plus", wantTRC: "smpte2084", wantMeta: "PQ", wantSupp: true, wantBox: "dvvC", wantSEI: hdr10Plus},
		{name: "dolby vision 7", film: testenv.HDRFilm{Base: "pq", DVProfile: 7, DVCompat: 6, DVEnhancement: true, Seconds: 12}, plan: copySpec,
			wantType: "DOVIWithEL", wantTRC: "smpte2084", wantMeta: "PQ", wantBox: "dvcC", wantSEI: hdr10},
		{name: "dolby vision 7 stripped to its HDR10+ base layer", film: testenv.HDRFilm{Base: "pq", HDR10Plus: true, DVProfile: 7, DVCompat: 6, DVEnhancement: true, Seconds: 12}, plan: stripped,
			wantType: "DOVIWithELHDR10Plus", wantTRC: "smpte2084", wantMeta: "PQ", wantSupp: true, wantSEI: hdr10Plus},
	} {
		t.Run(test.name, func(t *testing.T) {
			input, source := hdrSource(t, test.film)
			if data, _ := os.ReadFile(input); test.film.DVProfile > 0 && !bytes.Contains(data, []byte("dvcC")) && !bytes.Contains(data, []byte("dvvC")) {
				t.Fatal("the source has no Dolby Vision box, so this test proves nothing")
			}
			if got := source.Streams[0].VideoRangeType; got != test.wantType {
				t.Fatalf("the scan labels it %q, want %q", got, test.wantType)
			}
			if !source.CanCopy() {
				t.Errorf("CanCopy is false for %s", test.wantType)
			}
			dir, layout := copySegmentsSpec(t, input, source, 0, test.plan)
			init, err := os.ReadFile(filepath.Join(dir, "init.mp4"))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(init, []byte("hvc1")) || bytes.Contains(init, []byte("hev1")) {
				t.Error("the sample entry is not hvc1")
			}
			if test.plan.AudioEncode == "eac3" && !bytes.Contains(init, []byte("dec3")) {
				t.Error("the converted sound is not E-AC-3")
			}
			for _, box := range []string{"dvcC", "dvvC"} {
				if got := bytes.Contains(init, []byte(box)); got != (box == test.wantBox) {
					t.Errorf("the init segment carries a %s box: %v", box, got)
				}
			}
			segment, err := os.ReadFile(filepath.Join(dir, "0.m4s"))
			if err != nil {
				t.Fatal(err)
			}
			video := source.Streams[0]
			out, err := ffprobeFrom(context.Background(), bytes.NewReader(append(init, segment...)), "-select_streams", "v:0",
				"-show_entries", "stream=codec_name,pix_fmt,color_transfer,color_primaries:stream_side_data=side_data_type,dv_profile,dv_level,el_present_flag,dv_bl_signal_compatibility_id", "-of", "default=nw=1", "-")
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{"codec_name=hevc", "pix_fmt=yuv420p10le", "color_transfer=" + test.wantTRC, "color_primaries=bt2020"} {
				if !strings.Contains(string(out), want) {
					t.Errorf("the copied picture lacks %s:\n%s", want, out)
				}
			}
			record := strings.Contains(string(out), "DOVI configuration record")
			if record != (test.wantBox != "") {
				t.Errorf("a Dolby Vision configuration record in the stream: %v, want %v:\n%s", record, test.wantBox != "", out)
			}
			if test.wantBox != "" {
				for _, want := range []string{
					"dv_profile=" + strconv.Itoa(media.Val(video.DvProfile)),
					"dv_level=" + strconv.Itoa(media.Val(video.DvLevel)),
					"dv_bl_signal_compatibility_id=" + strconv.Itoa(media.Val(video.DvBlSignalCompatibilityID)),
				} {
					if !strings.Contains(string(out), want+"\n") {
						t.Errorf("the Dolby Vision configuration record lacks %s:\n%s", want, out)
					}
				}
			}
			frame, err := ffprobeFrom(context.Background(), bytes.NewReader(append(init, segment...)), "-select_streams", "v:0",
				"-show_frames", "-read_intervals", "%+#1", "-show_entries", "frame=pict_type:frame_side_data=side_data_type", "-of", "default=nw=1", "-")
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range test.wantSEI {
				if !strings.Contains(string(frame), "side_data_type="+want+"\n") {
					t.Errorf("the first picture lacks %s:\n%s", want, frame)
				}
			}
			for n := 0; n < layout.Count(); n++ {
				if _, err := os.Stat(filepath.Join(dir, strconv.Itoa(n)+".m4s")); err != nil {
					t.Errorf("segment %d: %v", n, err)
				}
			}
			text := playback.Master(playback.Spec{Copy: true, Width: 640, Height: 360, VideoBitrate: 4_000_000, AudioBitrate: 128_000}, source, "q")
			first := strings.Split(strings.SplitN(text, "#EXT-X-STREAM-INF:", 2)[1], "\n")[0]
			if !strings.Contains(first, "VIDEO-RANGE="+test.wantMeta+",") || !regexp.MustCompile(`CODECS="hvc1\.2\.\d+\.L\d+\.B0,mp4a\.40\.2"`).MatchString(first) {
				t.Errorf("master: %s", first)
			}
			if got := strings.Contains(first, "SUPPLEMENTAL-CODECS="); got != test.wantSupp {
				t.Errorf("SUPPLEMENTAL-CODECS present %v, want %v: %s", got, test.wantSupp, first)
			}
		})
	}
}
