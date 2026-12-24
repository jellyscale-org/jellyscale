package spec

import (
	"reflect"
	"strings"
	"testing"

	"jellyscale/internal/media"
)

func stream(kind, codec string, index int) Stream {
	return Stream{Index: index, Type: kind, Codec: codec}
}

func film(container, videoCodec string, audioCodecs ...string) Source {
	video := Stream{Index: 0, Type: "Video", Codec: videoCodec, Profile: "High", Level: 41, VideoRangeType: "SDR", Width: 1280, Height: 720, AverageFrameRate: 24}
	source := Source{Container: container, Bitrate: 2_000_000, RunTimeTicks: 900_000_000, Streams: []Stream{video}}
	for i, codec := range audioCodecs {
		audio := stream("Audio", codec, i+1)
		audio.IsDefault = i == 0
		audio.Channels = 2
		source.Streams = append(source.Streams, audio)
	}
	return source
}

const sourceID = "0123456789abcdef0123456789abcdef"

func TestSpecHash(t *testing.T) {
	source := film("mkv", "h264", "aac", "aac")
	source.ETag = "e1"
	makeSpec := func(audioIndex int, videoBitrate, audioBitrate int64) Spec {
		s, err := NewSpec("11111111-2222-3333-4444-555555555555", Params{
			SourceID: sourceID, AudioIndex: audioIndex,
			VideoBitrate: videoBitrate, AudioBitrate: audioBitrate,
		}, source)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	base := makeSpec(1, Unlimited-192_000, 192_000)
	if base.Hash() != makeSpec(1, Unlimited-192_000, 192_000).Hash() {
		t.Error("the same request must hash the same")
	}
	// Auto and a 120 Mbps cap encode alike, so they share segments.
	if makeSpec(1, 2147291647, 192_000).Hash() != makeSpec(1, 119808000, 192_000).Hash() {
		t.Error("caps above what the picture can use must share a hash")
	}
	for name, other := range map[string]Spec{
		"audio track":   makeSpec(2, Unlimited-192_000, 192_000),
		"video bitrate": makeSpec(1, 1_000_000, 192_000),
		"audio bitrate": makeSpec(1, Unlimited-192_000, 64_000),
		"resolution":    makeSpec(1, 400_000, 192_000),
	} {
		if other.Hash() == base.Hash() {
			t.Errorf("a different %s must hash differently", name)
		}
	}
	changed := source
	changed.ETag = "e2"
	p := Params{SourceID: sourceID, AudioIndex: 1, VideoBitrate: Unlimited - 192_000, AudioBitrate: 192_000}
	if s, _ := NewSpec("11111111-2222-3333-4444-555555555555", p, changed); s.Hash() == base.Hash() {
		t.Error("a changed file must not reuse old segments")
	}
}

func TestOutputSizeFollowsTheBitrate(t *testing.T) {
	video := Stream{Width: 1920, Height: 1080}
	for bitrate, want := range map[int64][2]int{
		50_000_000: {1920, 1080},
		1_500_000:  {1280, 720}, // A 1.56 Mpixel budget holds 720p, not 1080p.
		576_000:    {960, 540},
		200_000:    {426, 240},
	} {
		if w, h := outputSize(video, bitrate); w != want[0] || h != want[1] {
			t.Errorf("%d bps: %dx%d, want %dx%d", bitrate, w, h, want[0], want[1])
		}
	}
	if w, h := outputSize(Stream{Width: 853, Height: 481}, 50_000_000); w != 850 || h != 480 {
		t.Errorf("odd sizes: %dx%d", w, h)
	}
}

func TestOutputSizeNeverExceedsMaxHeight(t *testing.T) {
	if w, h := outputSize(Stream{Width: 3840, Height: 2160}, Unlimited); w != 1920 || h != 1080 {
		t.Errorf("4K at no cap: %dx%d, want 1920x1080", w, h)
	}
	if w, h := outputSize(Stream{Width: 4096, Height: 1716}, Unlimited); h != 1080 || w != 2576 {
		t.Errorf("scope 4K: %dx%d", w, h)
	}
}

func TestTicksStopAtTheEndOfTheVideo(t *testing.T) {
	// 20 s of video under 28 s of audio: the format runs 28 s, and ffmpeg
	// cuts segments only while video lasts, so the playlist must stop at 20 s.
	source := Source{RunTimeTicks: 280_000_000, Streams: []Stream{{Type: "Video", DurationTicks: 200_000_000}}}
	if got := EncodedLayout(source.Ticks()).Count(); got != 5 {
		t.Errorf("%d segments, want 5", got)
	}
	for name, s := range map[string]Source{
		"no video duration":     {RunTimeTicks: 280_000_000, Streams: []Stream{{Type: "Video"}}},
		"video longer than all": {RunTimeTicks: 280_000_000, Streams: []Stream{{Type: "Video", DurationTicks: 290_000_000}}},
	} {
		if s.Ticks() != 280_000_000 {
			t.Errorf("%s: %d", name, s.Ticks())
		}
	}
}

func TestSegmentCount(t *testing.T) {
	for seconds, want := range map[float64]int{0.5: 1, 4: 1, 4.5: 1, 5: 2, 8: 2, 90.021: 23, 90.9: 23} {
		if got := EncodedLayout(int64(seconds * ticksPerSecond)).Count(); got != want {
			t.Errorf("%.3f s: %d segments, want %d", seconds, got, want)
		}
	}
	// A tail under a second joins the segment before it.
	joined := EncodedLayout(880_210_000)
	if _, length := joined.Segment(joined.Count() - 1); length != 40_210_000 {
		t.Errorf("last segment length = %d, want 40210000", length)
	}
}

// withSubtitles adds a text track (10), a bitmap one that nothing draws (11), and
// the image tracks a transcode can draw: PGS (12) and VobSub (13).
func withSubtitles(source Source) Source {
	text, unlisted := stream("Subtitle", "subrip", 10), stream("Subtitle", "hdmv_text_subtitle", 11)
	pgs, vobsub := stream("Subtitle", "PGSSUB", 12), stream("Subtitle", "DVDSUB", 13)
	text.IsTextSubtitleStream = true
	pgs.IsImageSubtitleStream, vobsub.IsImageSubtitleStream = media.Ptr(true), media.Ptr(true)
	source.Streams = append(source.Streams, text, unlisted, pgs, vobsub)
	return source
}

// Only a subtitle track has a subtitle codec: the index of an audio stream, and one the file lacks, name none.
func TestSubtitleCodecIsOfASubtitleTrack(t *testing.T) {
	source := withSubtitles(film("mkv", "h264", "aac"))
	for index, want := range map[int]string{10: "subrip", 12: "PGSSUB", 13: "DVDSUB", 1: "", 99: ""} {
		if got := source.SubtitleCodec(index); got != want {
			t.Errorf("track %d: codec %q, want %q", index, got, want)
		}
	}
}

func TestImageSubtitleIdentifiesImageTracks(t *testing.T) {
	source := withSubtitles(film("mkv", "h264", "aac"))
	for index, want := range map[int]bool{12: true, 13: true, 10: false, 1: false} {
		if got := source.ImageSubtitle(index); got != want {
			t.Errorf("track %d: ImageSubtitle %v, want %v", index, got, want)
		}
	}
}

func TestSubtitleIsInTheSpec(t *testing.T) {
	source := withSubtitles(film("mkv", "h264", "aac"))
	source.ETag = "e1"
	makeSpec := func(subtitle *int) (Spec, error) {
		return NewSpec("11111111-2222-3333-4444-555555555555", Params{
			SourceID: sourceID, AudioIndex: 1, Subtitle: subtitle,
			VideoBitrate: Unlimited - 192_000, AudioBitrate: 192_000,
		}, source)
	}
	plain, _ := makeSpec(nil)
	burnt, err := makeSpec(media.Ptr(10))
	if err != nil || burnt.Hash() == plain.Hash() {
		t.Fatalf("a burnt subtitle must change the hash: %v", err)
	}
	if other, _ := makeSpec(media.Ptr(10)); other.Hash() != burnt.Hash() {
		t.Error("the same request must hash the same")
	}
	// An image track is another picture from the text one, and from the other image track.
	pgs, err := makeSpec(media.Ptr(12))
	vobsub, err2 := makeSpec(media.Ptr(13))
	if err != nil || err2 != nil || pgs.Subtitle == nil || *pgs.Subtitle != 12 || pgs.Hash() == burnt.Hash() || pgs.Hash() == vobsub.Hash() || pgs.Hash() == plain.Hash() {
		t.Errorf("image tracks: %v %v %+v", err, err2, pgs)
	}
}

// seconds turns keyframe times into ticks.
func seconds(times ...float64) []int64 {
	ticks := make([]int64, len(times))
	for i, t := range times {
		ticks[i] = int64(t * ticksPerSecond)
	}
	return ticks
}

// capturedKeyframes are those of the fixture file the Jellyfin captures were made on.
var capturedKeyframes = seconds(0, 3, 7, 13, 18, 26, 31, 39, 44, 52, 57, 65, 70, 78, 83)

func TestCopyLayoutCutsOnKeyframes(t *testing.T) {
	layout, ok := CopyLayout(capturedKeyframes, 900_000_000)
	if !ok {
		t.Fatal("the captured keyframes make a layout")
	}
	// The captured playlist: the 3 s keyframe skipped, every later one a cut.
	var lengths []float64
	for n := range layout.Count() {
		_, length := layout.Segment(n)
		lengths = append(lengths, float64(length)/ticksPerSecond)
	}
	if want := []float64{7, 6, 5, 8, 5, 8, 5, 8, 5, 8, 5, 8, 5, 7}; !reflect.DeepEqual(lengths, want) {
		t.Errorf("lengths %v, want %v", lengths, want)
	}
	// Everything counts from the first keyframe, which need not be 0.
	late, _ := CopyLayout(seconds(600, 603, 607), 100_000_000)
	if start, length := late.Segment(1); start != 70_000_000 || length != 30_000_000 {
		t.Errorf("shifted layout: segment 1 at %d for %d", start, length)
	}
	// The playlist says so: the sum of lengths is the video, and the target is
	// the longest segment rounded up.
	text := Playlist(layout)
	if !strings.Contains(text, "#EXT-X-TARGETDURATION:8\n") || strings.Count(text, "#EXTINF:") != 14 {
		t.Errorf("playlist:\n%s", text)
	}
	if !strings.Contains(text, "#EXTINF:8.000000,\n3.mp4\n") {
		t.Errorf("segment 3:\n%s", text)
	}
	if layout.At(0) != 0 || layout.At(69_999_999) != 0 || layout.At(70_000_000) != 1 || layout.At(1<<60) != 13 {
		t.Errorf("At: %d %d %d %d", layout.At(0), layout.At(69_999_999), layout.At(70_000_000), layout.At(1<<60))
	}
}

func TestCopyLayoutRefusesWhatItCannotCut(t *testing.T) {
	for name, c := range map[string]struct {
		keyframes []int64
		end       int64
		ok        bool
	}{
		"no keyframes":           {nil, 900_000_000, false},
		"a gap over the limit":   {seconds(0, 3, 20, 24), 300_000_000, false},
		"a tail over the limit":  {seconds(0, 4, 8), 300_000_000, false},
		"the limit itself":       {seconds(0, 12), 240_000_000, true},
		"gaps 3 and 11":          {seconds(0, 3, 14, 17, 28), 300_000_000, true},
		"a scene cut and a GOP":  {seconds(0, 2, 12.4, 22.8, 33.2), 440_000_000, true},
		"keyframes 3.75 s apart": {seconds(0, 3.75, 7.5, 11.25, 15), 150_000_000, true},
	} {
		if _, ok := CopyLayout(c.keyframes, c.end); ok != c.ok {
			t.Errorf("%s: ok %v", name, ok)
		}
	}
}

// A segment is cut short of 4 s only to stay within MaxCopySegment, and then no
// segment is over it, though one can be longer than any gap between keyframes.
func TestCopyLayoutKeepsSegmentsWithinTheLimit(t *testing.T) {
	layout, ok := CopyLayout(seconds(0, 3, 14, 17, 28), 300_000_000)
	var lengths []float64
	for n := range layout.Count() {
		_, length := layout.Segment(n)
		lengths = append(lengths, float64(length)/ticksPerSecond)
	}
	if want := []float64{3, 11, 3, 11, 2}; !ok || !reflect.DeepEqual(lengths, want) {
		t.Errorf("ok %v, lengths %v, want %v", ok, lengths, want)
	}
	// Two gaps under the limit make a segment longer than either.
	layout, _ = CopyLayout(seconds(0, 3.75, 7.5, 11.25), 150_000_000)
	if _, length := layout.Segment(0); length != 75_000_000 {
		t.Errorf("segment 0 is %d ticks, want 7.5 s", length)
	}
}

func copyable(container string, audio ...string) Source {
	source := film(container, "h264", audio...)
	source.Keyframes = capturedKeyframes
	source.VideoEnd = 900_000_000
	source.RunTimeTicks = 900_000_000
	source.Size = 22_500_000
	return source
}

func TestCopySpecNeverMixesWithAnEncodedOne(t *testing.T) {
	source := copyable("mkv", "ac3")
	source.ID, source.ETag = "0123456789abcdef0123456789abcdef", "etag"
	encoded := Params{SourceID: source.ID, AudioIndex: 1, VideoBitrate: Unlimited - 192_000, AudioBitrate: 192_000}
	copied := Params{SourceID: source.ID, AudioIndex: 1, VideoBitrate: Unlimited - 192_000, AudioBitrate: 192_000, Copy: true}
	a, err := NewSpec("item", encoded, source)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewSpec("item", copied, source)
	if err != nil {
		t.Fatal(err)
	}
	if a.Hash() == b.Hash() || !b.Copy || b.Width != 1280 || b.Height != 720 {
		t.Errorf("%+v %+v", a, b)
	}
	// A cap changes nothing in a copy, so Auto and a cap share segments.
	capped := copied
	capped.VideoBitrate = 6_000_000
	if c, _ := NewSpec("item", capped, source); c.Hash() != b.Hash() {
		t.Error("a cap above the file split the copied segments")
	}
	// Asking to copy what can't be copied is refused.
	source.Keyframes = nil
	if _, err := NewSpec("item", copied, source); err == nil {
		t.Error("copy asked for a file with no index")
	}
	source.Keyframes = capturedKeyframes
	source.Streams[0].Codec = "hevc"
	if _, err := NewSpec("item", copied, source); err == nil {
		t.Error("copy asked for HEVC")
	}
}

// The video lasts from its first keyframe to where its last frame ends, which
// is not the film's run time when the video starts late.
func TestCopyLayoutCountsTheVideoFromItsFirstKeyframe(t *testing.T) {
	source := copyable("mkv", "ac3")
	source.Keyframes = seconds(5, 8, 12)
	source.VideoEnd = 95 * ticksPerSecond
	source.RunTimeTicks = 95 * ticksPerSecond
	layout := source.Layout(true)
	if _, length := layout.Segment(layout.Count() - 1); layout.Starts[layout.Count()-1]+length != 90*ticksPerSecond {
		t.Errorf("the playlist is %d ticks long, want 90 s", layout.Starts[layout.Count()-1]+length)
	}
}

// A 130 GB film is 1.7 Gbps over 10 minutes, and a file over 107 GiB overflowed
// the product of its size and the tick rate.
func TestFileBitrateDoesNotOverflow(t *testing.T) {
	source := copyable("mkv", "ac3")
	source.Size = 130_000_000_000
	source.RunTimeTicks = 600 * ticksPerSecond
	source.Streams[0].DurationTicks = 0
	if got, want := source.FileBitrate(), int64(1_733_333_333); got < want-1 || got > want+1 {
		t.Errorf("FileBitrate is %d, want %d", got, want)
	}
}

// A subtitle can't be burnt into a copy; asking for both is refused like any
// other invalid copy.
func TestCopyWithABurntSubtitleIsRefused(t *testing.T) {
	source := copyable("mkv", "ac3")
	source.ID, source.ETag = "0123456789abcdef0123456789abcdef", "etag"
	source.Streams = append(source.Streams, Stream{Index: 2, Type: "Subtitle", Codec: "subrip", IsTextSubtitleStream: true})
	params := Params{SourceID: source.ID, AudioIndex: 1, Subtitle: media.Ptr(2), Copy: true, VideoBitrate: Unlimited - 192_000, AudioBitrate: 192_000}
	if _, err := NewSpec("item", params, source); err == nil {
		t.Error("a copy that also burns a subtitle was accepted")
	}
}

func TestMasterNamesTheCopiedProfile(t *testing.T) {
	source := copyable("mkv", "ac3")
	source.Streams[0].Profile, source.Streams[0].Level = "Main", 40
	spec := Spec{Copy: true, Width: 1280, Height: 720, VideoBitrate: 5_000_000, AudioBitrate: 192_000}
	if text := StreamInf(spec, source); !strings.Contains(text, `CODECS="avc1.4D0028,mp4a.40.2"`) || !strings.Contains(text, "RESOLUTION=1280x720") || !strings.Contains(text, "BANDWIDTH=5192000") {
		t.Errorf("StreamInf:\n%s", text)
	}
	if text := StreamInf(Spec{Width: 960, Height: 540, VideoBitrate: 1_000_000, AudioBitrate: 128_000}, source); !strings.Contains(text, `CODECS="avc1.640033,mp4a.40.2"`) {
		t.Errorf("an encoded stream is High 5.1:\n%s", text)
	}
}

// A subtitle file beside the film has its own ETag in the hash, so segments
// drawn from its old text are not served after it is edited; a track inside the
// film hashes as it did before files could be tracks.
func TestSubtitleFingerprintIsInTheSpec(t *testing.T) {
	source := film("mkv", "h264", "aac")
	inside, beside := stream("Subtitle", "subrip", 10), stream("Subtitle", "ass", 12)
	inside.IsTextSubtitleStream, beside.IsTextSubtitleStream = true, true
	beside.Fingerprint = "f1"
	source.Streams = append(source.Streams, inside, beside)
	makeSpec := func(src Source, index int) Spec {
		s, err := NewSpec("11111111-2222-3333-4444-555555555555", Params{
			SourceID: sourceID, AudioIndex: 1, Subtitle: &index,
			VideoBitrate: Unlimited - 192_000, AudioBitrate: 192_000,
		}, src)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	a, b := makeSpec(source, 12), makeSpec(source, 10)
	if a.SubtitleFingerprint != "f1" || b.SubtitleFingerprint != "" {
		t.Fatalf("ETags %q and %q", a.SubtitleFingerprint, b.SubtitleFingerprint)
	}
	edited := source
	edited.Streams = append([]Stream(nil), source.Streams...)
	edited.Streams[len(edited.Streams)-1].Fingerprint = "f2"
	if makeSpec(edited, 12).Hash() == a.Hash() {
		t.Error("an edited subtitle file kept its spec hash")
	}
	if makeSpec(edited, 10).Hash() != b.Hash() {
		t.Error("editing another file moved the hash of a track inside the film")
	}
}

// HEVC and AV1 are copied when the master playlist can name the stream: HEVC Main and Main 10, AV1 profile 0 at 8 or 10
// bits, in SDR or HDR10. A source scanned before the range was recorded is re-encoded.
func TestCopyOfHEVCAndAV1(t *testing.T) {
	source := func(codec, profile string, level, depth int, mutate ...func(*Stream)) Source {
		s := copyable("mkv", "ac3")
		v := &s.Streams[0]
		v.Codec, v.Profile, v.Level, v.BitDepth = codec, profile, level, depth
		for _, m := range mutate {
			m(v)
		}
		return s
	}
	for _, test := range []struct {
		name   string
		source Source
		copy   bool
		codecs string
	}{
		{"hevc main", source("hevc", "Main", 120, 8), true, "hvc1.1.6.L120.B0"},
		{"hevc main 10", source("hevc", "Main 10", 153, 10), true, "hvc1.2.4.L153.B0"},
		{"av1 8 bit", source("av1", "Main", 8, 8), true, "av01.0.08M.08"},
		{"av1 10 bit", source("av1", "Main", 9, 10), true, "av01.0.09M.10"},
		{"hevc hdr10", source("hevc", "Main 10", 153, 10, func(v *Stream) { v.VideoRangeType = "HDR10" }), true, "hvc1.2.4.L153.B0"},
		{"av1 hdr10", source("av1", "Main", 8, 10, func(v *Stream) { v.VideoRangeType = "HDR10" }), true, "av01.0.08M.10"},
		{"hevc, range not scanned yet", source("hevc", "Main", 120, 8, func(v *Stream) { v.VideoRangeType = "" }), false, "hvc1.1.6.L120.B0"},
		// Profiles the master playlist can't name are re-encoded.
		{"hevc rext", source("hevc", "Rext", 120, 12), false, ""},
		{"av1 12 bit", source("av1", "Main", 8, 12), false, ""},
		{"av1 depth not scanned yet", source("av1", "Main", 8, 0), false, ""},
		{"av1 professional", source("av1", "Professional", 8, 10), false, ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.source.codecs() != test.codecs {
				t.Errorf("codecs %q, want %q", test.source.codecs(), test.codecs)
			}
			if test.source.CanCopyPicture() != test.copy {
				t.Errorf("CanCopyPicture %v, want %v", !test.copy, test.copy)
			}
		})
	}
}

// A copy is cut on the file's keyframes, so a file with no index to read, or with gaps too long to cut segments on,
// is not copied.
func TestCanCopyNeedsKeyframesThatCanBeCut(t *testing.T) {
	noIndex := copyable("mkv", "ac3")
	noIndex.Keyframes = nil
	emptyIndex := copyable("mkv", "ac3")
	emptyIndex.Keyframes = []int64{}
	longGap := copyable("mkv", "ac3")
	longGap.Keyframes = seconds(0, 30, 60, 90)
	for name, test := range map[string]struct {
		source Source
		copy   bool
	}{
		"keyframes every few seconds":  {copyable("mkv", "ac3"), true},
		"no index":                     {noIndex, false},
		"a file with no index to read": {emptyIndex, false},
		"keyframes too far apart":      {longGap, false},
	} {
		t.Run(name, func(t *testing.T) {
			_, cut := test.source.copyLayout()
			if (cut && test.source.CanCopyPicture()) != test.copy {
				t.Errorf("can copy %v, want %v", !test.copy, test.copy)
			}
		})
	}
}

func TestMasterNamesTheCopiedCodec(t *testing.T) {
	source := copyable("mkv", "ac3")
	source.Streams[0].Codec, source.Streams[0].Profile, source.Streams[0].Level = "hevc", "Main 10", 153
	spec := Spec{Copy: true, Width: 1280, Height: 720, VideoBitrate: 5_000_000, AudioBitrate: 128_000}
	if text := StreamInf(spec, source); !strings.Contains(text, `CODECS="hvc1.2.4.L153.B0,mp4a.40.2"`) {
		t.Errorf("StreamInf %s", text)
	}
}

func TestCopyCodecsAreTheOnesTheScanIndexes(t *testing.T) {
	for _, codec := range []string{"h264", "hevc", "av1"} {
		if !CopyCodec(codec) {
			t.Errorf("%s is not copied", codec)
		}
	}
	for _, codec := range []string{"vp9", "mpeg4", "vc1", ""} {
		if CopyCodec(codec) {
			t.Errorf("%s is copied", codec)
		}
	}
}
