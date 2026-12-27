package playback

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

func renditionFilm(width, height int, codec, profile string, level int, transfer string) (collection.Version, collection.Copy) {
	version := collection.Version{
		ID:       "11111111-2222-3333-4444-555555555555",
		State:    "read",
		LengthMs: ptrMs(2_000_000),
		Tracks: []collection.Track{
			{ID: "list.0", Kind: "audio", Codec: "aac", Channels: 2, Default: true},
		},
	}
	found := collection.Copy{
		ID: "copy", VersionID: version.ID, Container: "mkv", TrackList: "list",
		Keyframes: []int64{0, 40_000_000}, VideoEndTicks: 80_000_000,
		Reading: media.Reading{
			Picture: &media.Picture{
				Index: 0, Codec: codec, Profile: profile, Level: level, Width: width, Height: height,
				FrameRate: 24, BitDepth: 8, Transfer: transfer, LengthMs: 2_000_000,
			},
			Tracks: []media.Track{{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Default: true}},
		},
	}
	return version, found
}

func renditionDevice(video ...VideoCapability) Device {
	return Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true, SubtitlesByContainer: map[string][]string{"mkv": {"subrip"}}},
		Video:    video,
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
}

func renditionVideo(codec string, profiles []string, maxLevel, maxWidth, maxHeight int, ranges ...string) VideoCapability {
	return VideoCapability{Codec: codec, Profiles: profiles, MaxLevel: maxLevel,
		MaxWidth: maxWidth, MaxHeight: maxHeight, MaxFrameRate: 60, Ranges: ranges}
}

// Available renditions name exactly what each choice delivers: the film's own
// picture when the device can play it, then distinct H.264 SDR re-encode steps
// below it, best first.
func TestRenditionsAreTruthfulQualityOptions(t *testing.T) {
	version, found := renditionFilm(3840, 2160, "hevc", "Main 10", 153, "smpte2084")
	device := renditionDevice(
		renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hdr10"),
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	renditions := renditionsFor(device, version, found)
	want := []struct {
		id       string
		delivery string
		sent     string
		codec    string
		width    int
		height   int
		shown    string
	}{
		{"original", "file", "as-it-is", "hevc", 3840, 2160, "hdr10"},
		{"re-encoded-hevc-hdr10-2560x1440", "hls", "re-encoded", "hevc", 2560, 1440, "hdr10"},
		{"re-encoded-hevc-hdr10-1920x1080", "hls", "re-encoded", "hevc", 1920, 1080, "hdr10"},
		{"re-encoded-hevc-hdr10-1280x720", "hls", "re-encoded", "hevc", 1280, 720, "hdr10"},
		{"re-encoded-hevc-hdr10-960x540", "hls", "re-encoded", "hevc", 960, 540, "hdr10"},
		{"re-encoded-hevc-hdr10-640x360", "hls", "re-encoded", "hevc", 640, 360, "hdr10"},
		{"re-encoded-hevc-hdr10-426x238", "hls", "re-encoded", "hevc", 426, 238, "hdr10"},
		{"re-encoded-1920x1080", "hls", "re-encoded", "h264", 1920, 1080, "sdr"},
		{"re-encoded-1280x720", "hls", "re-encoded", "h264", 1280, 720, "sdr"},
		{"re-encoded-960x540", "hls", "re-encoded", "h264", 960, 540, "sdr"},
		{"re-encoded-640x360", "hls", "re-encoded", "h264", 640, 360, "sdr"},
		{"re-encoded-426x238", "hls", "re-encoded", "h264", 426, 238, "sdr"},
	}
	if len(renditions) != len(want) {
		t.Fatalf("renditions = %+v, want %d", renditions, len(want))
	}
	for index, expected := range want {
		got := renditions[index]
		if got.ID != expected.id || got.Delivery != expected.delivery || got.Picture.Sent != expected.sent ||
			got.Picture.Codec != expected.codec || got.Picture.Width != expected.width || got.Picture.Height != expected.height ||
			got.Picture.Shown != expected.shown {
			t.Errorf("rendition %d = %+v, want %+v", index, got, expected)
		}
		if got.Picture.Sent == "re-encoded" {
			if got.Picture.FilmCodec != "hevc" || got.Picture.FilmWidth != 3840 || got.Picture.FilmHeight != 2160 {
				t.Errorf("re-encoded rendition %s film facts = %+v", got.ID, got.Picture)
			}
		}
	}
}

// A film whose own picture the device plays has no duplicate re-encode at its
// own size; when the device cannot play the film's own picture, the largest
// re-encode it takes is the first option even at the film's own size.
func TestRenditionsOmitDuplicateSizeAndKeepLargestWhenOriginalUnavailable(t *testing.T) {
	version, found := renditionFilm(1920, 1080, "h264", "High", 40, "")
	device := renditionDevice(
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	renditions := renditionsFor(device, version, found)
	if len(renditions) != 5 || renditions[0].ID != "original" ||
		renditions[1].ID != "re-encoded-1280x720" || renditions[4].ID != "re-encoded-426x238" {
		t.Fatalf("1080p H.264 renditions = %+v, want original then 720/540/360/240", renditions)
	}

	hdrVersion, hdrFound := renditionFilm(1920, 1080, "hevc", "Main 10", 153, "smpte2084")
	sdrDevice := renditionDevice(
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	hdrRenditions := renditionsFor(sdrDevice, hdrVersion, hdrFound)
	if len(hdrRenditions) != 5 || hdrRenditions[0].ID != "re-encoded-1920x1080" ||
		hdrRenditions[0].Delivery != "hls" || hdrRenditions[0].Picture.Shown != "sdr" ||
		hdrRenditions[4].ID != "re-encoded-426x238" {
		t.Fatalf("1080p HDR on SDR device renditions = %+v, want re-encoded 1080p first then lower steps", hdrRenditions)
	}
}

// A film smaller than a box is never enlarged or offered duplicate outputs,
// and a device box smaller than the engine's smallest box is still offered.
func TestRenditionsFitTheFilmShapeAndDeviceBox(t *testing.T) {
	version, found := renditionFilm(640, 360, "h264", "High", 40, "")
	device := renditionDevice(
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	renditions := renditionsFor(device, version, found)
	if len(renditions) != 2 || renditions[0].ID != "original" || renditions[1].ID != "re-encoded-426x238" ||
		renditions[1].Picture.Width != 426 || renditions[1].Picture.Height != 238 {
		t.Fatalf("640x360 renditions = %+v, want original and re-encoded-426x238", renditions)
	}

	smallDevice := renditionDevice(
		renditionVideo("h264", []string{"high"}, 31, 320, 180, "sdr"),
	)
	small := renditionsFor(smallDevice, version, found)
	if len(small) != 1 || small[0].ID != "re-encoded-320x180" || small[0].Picture.Width != 320 || small[0].Picture.Height != 180 {
		t.Fatalf("640x360 on a 320x180 device = %+v, want re-encoded-320x180", small)
	}
}

// A device that failed on the re-encode gets no re-encoded rendition.
func TestRenditionsOmitReencodeAfterFailureOnDevice(t *testing.T) {
	version, found := renditionFilm(3840, 2160, "hevc", "Main 10", 153, "smpte2084")
	device := renditionDevice(
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	device.CannotPlay = []CannotPlay{{VersionID: version.ID, Picture: "re-encoded"}}
	if renditions := renditionsFor(device, version, found); len(renditions) != 0 {
		t.Fatalf("renditions after failed re-encode = %+v, want none", renditions)
	}
}

// An explicit rendition that is not offered is refused without substitution,
// and a cap that does not hold the explicit choice is refused rather than met
// by another rendition.
func TestAnUnavailableExplicitRenditionIsRefusedWithoutSubstitution(t *testing.T) {
	version, found := renditionFilm(1920, 1080, "h264", "High", 40, "")
	device := renditionDevice(
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	ask := func(id string, maxBitrate int64) candidate {
		request := Request{TitleID: "title", Versions: []collection.Version{version}, Device: device,
			VersionID: version.ID, RenditionID: &id, MaxBitrate: maxBitrate}
		each := assess(request, version, []collection.Copy{found})
		if err := (&Service{}).withRendition(context.Background(), Who{}, request, &each); err != nil {
			t.Fatal(err)
		}
		return each
	}

	for _, tc := range []struct {
		name       string
		id         string
		maxBitrate int64
		refusal    Refusal
	}{
		{"unknown id", "re-encoded-320x180", 0, RenditionUnavailable},
		{"a duplicate of the film's own size", "re-encoded-1920x1080", 0, RenditionUnavailable},
		{"original under a data cap", "original", 4_000_000, DataCapNotMet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			each := ask(tc.id, tc.maxBitrate)
			if each.refusal != tc.refusal || each.conversion != nil {
				t.Fatalf("candidate = %+v, want refusal %s and no conversion", each, tc.refusal)
			}
		})
	}

	// The offered 720p box is not available on a device whose box is smaller.
	smaller := device
	smaller.Video = []VideoCapability{renditionVideo("h264", []string{"high"}, 40, 640, 360, "sdr")}
	id := "re-encoded-1280x720"
	request := Request{TitleID: "title", Versions: []collection.Version{version}, Device: smaller,
		VersionID: version.ID, RenditionID: &id}
	each := assess(request, version, []collection.Copy{found})
	if err := (&Service{}).withRendition(context.Background(), Who{}, request, &each); err != nil {
		t.Fatal(err)
	}
	if each.refusal != RenditionUnavailable {
		t.Fatalf("720p explicit on a 640x360 device (film 1080p) refusal = %s, want rendition-unavailable", each.refusal)
	}
}

// A cap holds an explicit rendition by the picture actually delivered, not by
// the box it was fitted in: its six bits per pixel per second, the converted
// sound of 192 kbit/s and a quarter's headroom are the least cap.
func TestRenditionCapComparesTheDeliveredPicture(t *testing.T) {
	for _, c := range []struct {
		width, height int
		least         int64
	}{
		{354, 200, 771_000},     // (354×200×6 + 192 000) × 1.25, in the 426×240 box.
		{960, 540, 4_128_000},   // (960×540×6 + 192 000) × 1.25
		{1920, 800, 11_760_000}, // (1920×800×6 + 192 000) × 1.25, in the 1920×1080 box.
	} {
		picture := Rendition{Picture: RenditionPicture{Width: c.width, Height: c.height}}
		if !renditionFitsCap(picture, c.least) {
			t.Errorf("a delivered %dx%d picture does not fit a cap of %d", c.width, c.height, c.least)
		}
		if renditionFitsCap(picture, c.least-1) {
			t.Errorf("a delivered %dx%d picture fits a cap of %d", c.width, c.height, c.least-1)
		}
	}
}

// The Play answer confirms the rendition actually delivered, matching the
// picture and delivery in how.picture.
func TestPlayAnswerConfirmsTheDeliveredRendition(t *testing.T) {
	version, found := renditionFilm(3840, 2160, "hevc", "Main 10", 153, "smpte2084")
	device := renditionDevice(
		renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
	)
	each := candidate{version: version, copy: found}
	started := answer(Request{TitleID: "title", Device: device}, each, nil, 0)
	if started.Rendition.ID != "original" || started.Rendition.Delivery != "file" ||
		started.Rendition.Picture.Codec != "hevc" || started.Rendition.Picture.Width != 3840 ||
		started.Rendition.Picture.Height != 2160 || started.Rendition.Picture.Sent != "as-it-is" {
		t.Errorf("file playback rendition = %+v, want original hevc 3840x2160 as-it-is", started.Rendition)
	}

	converted := candidate{version: version, copy: found, conversion: &conversion{
		reencoded: true,
		picture: PictureSent{Codec: "h264", Width: 1920, Height: 1080, HDR: "hdr10", Shown: "sdr",
			FilmCodec: "hevc", FilmWidth: 3840, FilmHeight: 2160},
		sound: SoundSent{Sent: "converted", Codec: "aac", Channels: 2, FilmCodec: "aac", FilmChannels: 2},
	}}
	reencoded := answer(Request{TitleID: "title", Device: device}, converted, nil, 0)
	if reencoded.Rendition.ID != "re-encoded-1920x1080" || reencoded.Rendition.Delivery != "hls" ||
		reencoded.Rendition.Picture.Sent != "re-encoded" || reencoded.Rendition.Picture.Width != 1920 ||
		reencoded.Rendition.Picture.Height != 1080 || reencoded.Rendition.Picture.Shown != "sdr" {
		t.Errorf("re-encoded playback rendition = %+v, want re-encoded-1920x1080 h264 sdr", reencoded.Rendition)
	}
}

// A refused explicit rendition writes one bounded operator line and metric
// label: the rendition id from the request never reaches either.
func TestRefusedRenditionLogsNoRequestedRenditionID(t *testing.T) {
	const title = "10000000-0000-4000-8000-000000000001"
	const version = "10000000-0000-4000-8000-000000000002"
	const dynamic = "device-typed-rendition-7f3a9c"
	id := dynamic
	lines := logged(t, func() {
		(&Service{}).logRefused(context.Background(),
			Request{TitleID: title, VersionID: version, RenditionID: &id},
			[]candidate{{version: collection.Version{ID: version}, refusal: RenditionUnavailable}},
			RenditionUnavailable)
	})
	if len(lines) != 1 {
		t.Fatalf("%d lines, want one: %v", len(lines), lines)
	}
	line := lines[0]
	if line["reason"] != "rendition-unavailable" || line["cause"] != renditionUnavailable.why ||
		line["version"] != version || line["title"] != title {
		t.Errorf("refused rendition line = %v", line)
	}
	encoded, _ := json.Marshal(line)
	if strings.Contains(string(encoded), dynamic) {
		t.Errorf("the operator line carries the requested rendition id: %s", encoded)
	}
	if got := playRefusalReason(RenditionUnavailable); got != "rendition-unavailable" {
		t.Errorf("refusal metric reason = %q", got)
	}
	if got := causeLabel(capRenditionNotMet); got != "cap_rendition_not_met" {
		t.Errorf("cap rendition cause label = %q", got)
	}
	if got := causeLabel(renditionUnavailable); got != "rendition_unavailable" {
		t.Errorf("rendition cause label = %q", got)
	}
}

// A copy whose keyframe index cannot be cut offers the re-encode at the film's
// own size, and that re-encode is what uncapped Play returns, so it is both
// listed and accepted as an explicit choice.
func TestRenditionsOfferSameSizeFallbackWhenCopyCannotBeCut(t *testing.T) {
	version, found := renditionFilm(1920, 1080, "h264", "High", 40, "")
	found.Keyframes = nil
	hlsDevice := Device{
		Delivery: []string{"hls"},
		Video:    []VideoCapability{renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr")},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	renditions := renditionsFor(hlsDevice, version, found)
	if len(renditions) == 0 || renditions[0].ID != "re-encoded-1920x1080" {
		t.Fatalf("HLS-only renditions without a keyframe index = %+v, want re-encoded-1920x1080 first", renditions)
	}
	if findRendition(renditions, "re-encoded-1920x1080") == nil {
		t.Fatal("the re-encode Play returns is not offered")
	}

	found.Keyframes = []int64{0, 40_000_000}
	renditions = renditionsFor(hlsDevice, version, found)
	if len(renditions) != 5 || renditions[0].ID != "original" ||
		findRendition(renditions, "re-encoded-1920x1080") != nil {
		t.Fatalf("HLS-only renditions with a keyframe index = %+v, want original and smaller re-encodes", renditions)
	}

	fileAndHLS := renditionDevice(renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
	found.Keyframes = nil
	renditions = renditionsFor(fileAndHLS, version, found)
	if len(renditions) == 0 || renditions[0].ID != "original" ||
		findRendition(renditions, "re-encoded-1920x1080") == nil {
		t.Fatalf("file and HLS renditions without a keyframe index = %+v, want original and the same-size HLS fallback", renditions)
	}
	found.Keyframes = []int64{0, 40_000_000}
	renditions = renditionsFor(fileAndHLS, version, found)
	if len(renditions) != 5 || renditions[0].ID != "original" ||
		findRendition(renditions, "re-encoded-1920x1080") != nil {
		t.Fatalf("file and HLS renditions with a keyframe index = %+v, want original and smaller re-encodes", renditions)
	}
}

// Re-encoded renditions are ordered best first by delivered pixel count, with
// deterministic ties, whatever order the device's entries came in.
func TestRenditionsOrderMultipleH264EntriesBestFirst(t *testing.T) {
	version, found := renditionFilm(1920, 1080, "hevc", "Main 10", 153, "smpte2084")
	cases := []struct {
		name  string
		video []VideoCapability
		want  []string
	}{
		{
			name: "two small entries out of order",
			video: []VideoCapability{
				renditionVideo("h264", []string{"high"}, 52, 320, 240, "sdr"),
				renditionVideo("h264", []string{"high"}, 52, 400, 240, "sdr"),
			},
			want: []string{"re-encoded-400x224", "re-encoded-320x180"},
		},
		{
			name: "asymmetric entries",
			video: []VideoCapability{
				renditionVideo("h264", []string{"high"}, 52, 300, 1080, "sdr"),
				renditionVideo("h264", []string{"high"}, 52, 1920, 200, "sdr"),
			},
			want: []string{"re-encoded-354x200", "re-encoded-300x168"},
		},
		{
			name: "mixed entries and engine boxes",
			video: []VideoCapability{
				renditionVideo("h264", []string{"high"}, 52, 320, 180, "sdr"),
				renditionVideo("h264", []string{"high"}, 52, 400, 226, "sdr"),
				renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"),
			},
			want: []string{
				"re-encoded-1920x1080", "re-encoded-1280x720", "re-encoded-960x540",
				"re-encoded-640x360", "re-encoded-426x238", "re-encoded-400x224", "re-encoded-320x180",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			renditions := renditionsFor(renditionDevice(tc.video...), version, found)
			got := make([]string, len(renditions))
			for index, rendition := range renditions {
				got[index] = rendition.ID
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("renditions = %v, want %v", got, tc.want)
			}
		})
	}
}

// An anamorphic copy with the same displayed size as its re-encode offers no
// duplicate re-encode, and its explicit re-encode never answers an empty why.
func TestRenditionsCompareDisplayedAreaForAnamorphicCopies(t *testing.T) {
	version, found := renditionFilm(720, 480, "h264", "High", 40, "")
	found.Reading.Picture.SampleAspectRatio = 8.0 / 9.0
	device := renditionDevice(renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
	renditions := renditionsFor(device, version, found)
	if len(renditions) != 3 || renditions[0].ID != "original" ||
		renditions[1].ID != "re-encoded-480x360" || renditions[2].ID != "re-encoded-320x240" {
		t.Fatalf("anamorphic NTSC renditions = %+v, want original then 480x360 and 320x240, no same-displayed-size 640x480", renditions)
	}
	if findRendition(renditions, "re-encoded-640x480") != nil {
		t.Fatal("an anamorphic copy offered a re-encode at its own displayed size")
	}
}

// Below the smallest cap and when re-encodes are refused, an explicit capped
// rendition gets the truthful refusal and cause.
func TestCappedRenditionRefusesBelowFloorAndWhenReencodeIsUnavailable(t *testing.T) {
	version, found := renditionFilm(1280, 720, "h264", "High", 40, "")
	device := renditionDevice(renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr"))
	id := "re-encoded-640x360"
	request := Request{TitleID: "title", Versions: []collection.Version{version}, Device: device,
		VersionID: version.ID, RenditionID: &id, MaxBitrate: 100}
	each := assess(request, version, []collection.Copy{found})
	if err := (&Service{}).withRendition(context.Background(), Who{}, request, &each); err != nil {
		t.Fatal(err)
	}
	if each.refusal != DataCapNotMet || each.cause != capTooLow {
		t.Fatalf("below-floor capped rendition = %+v, want data-cap-not-met with cap_too_low", each)
	}

	failed := device
	failed.CannotPlay = []CannotPlay{{VersionID: version.ID, Picture: "re-encoded"}}
	chosen := Rendition{ID: id, Delivery: "hls", box: spec.Box{Width: 640, Height: 360},
		Picture: RenditionPicture{Sent: "re-encoded", Codec: "h264", Width: 640, Height: 360, HDR: "sdr", Shown: "sdr"}}
	each = candidate{version: version, copy: found, rendition: &chosen}
	request.Device = failed
	request.MaxBitrate = 1_968_000
	if err := (&Service{}).cappedRendition(context.Background(), Who{}, request, &each); err != nil {
		t.Fatal(err)
	}
	if each.refusal != RenditionUnavailable {
		t.Fatalf("capped rendition when re-encode is unavailable = %+v, want rendition-unavailable", each)
	}
}
