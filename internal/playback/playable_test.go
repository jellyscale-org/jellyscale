package playback

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

const firefoxAgent = "Mozilla/5.0 (X11; Linux x86_64; rv:159.0) Gecko/20100101 Firefox/159.0"

func readyVersion(id string) collection.Version {
	return collection.Version{
		ID:       id,
		State:    "read",
		LengthMs: ptrMs(2_000),
		Tracks: []collection.Track{
			{ID: id + ".0", Kind: "audio", Codec: "aac", Channels: 2, Default: true},
		},
	}
}

func sdrPicture(width, height int) *media.Picture {
	return &media.Picture{
		Codec: "h264", Profile: "High", Level: 40, Width: width, Height: height,
		FrameRate: 24, BitDepth: 8, Transfer: "",
	}
}

func hdrPicture() *media.Picture {
	return &media.Picture{
		Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
		FrameRate: 24, BitDepth: 10, Transfer: spec.PQ,
	}
}

func presentCopy(versionID string, picture *media.Picture) collection.Copy {
	return presentCopyIn(versionID, "mkv", picture)
}

func presentCopyIn(versionID, container string, picture *media.Picture) collection.Copy {
	return collection.Copy{
		ID: "copy-" + versionID, VersionID: versionID, Container: container,
		Keyframes: []int64{0, 40_000_000}, VideoEndTicks: 80_000_000,
		Reading: media.Reading{Picture: picture},
	}
}

func directDevice(containers ...string) Device {
	return Device{
		Delivery: []string{"file"},
		File:     FileCapability{Containers: containers, ChoosesAudio: true},
		Video: []VideoCapability{{
			Codec: "h264", Profiles: []string{"high"}, MaxLevel: 52,
			MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"sdr"},
		}},
		Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
}

func hlsOnly(video ...VideoCapability) Device {
	return Device{Delivery: []string{"hls"}, Video: video}
}

func reencodeDevice() Device {
	return Device{
		Delivery: []string{"hls"},
		Video: []VideoCapability{{
			Codec: "h264", Profiles: []string{"high"}, MaxLevel: 51,
			MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"},
		}},
		Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
}

func TestDevicePlayableUsesDirectFileConversionAndReencodeRules(t *testing.T) {
	version := readyVersion("v1")
	copies := []collection.Copy{presentCopy("v1", sdrPicture(320, 180))}

	direct := directDevice("mkv")
	if playable, known := DevicePlayable(direct, version, copies); !playable || !known {
		t.Fatalf("a device that plays the file directly = %v, %v; want true, true", playable, known)
	}

	noContainer := directDevice("mp4")
	if playable, known := DevicePlayable(noContainer, version, copies); playable || !known {
		t.Fatalf("a file-only device without the container = %v, %v; want false, true", playable, known)
	}

	hlsCopy := noContainer
	hlsCopy.Delivery = []string{"hls"}
	if playable, known := DevicePlayable(hlsCopy, version, copies); !playable || !known {
		t.Fatalf("an HLS device that shows the picture as it is = %v, %v; want true, true", playable, known)
	}

	hdrVersion := readyVersion("v2")
	hdrCopies := []collection.Copy{presentCopy("v2", hdrPicture())}
	reencode := reencodeDevice()
	if playable, known := DevicePlayable(reencode, hdrVersion, hdrCopies); !playable || !known {
		t.Fatalf("an HLS device that takes an H.264 re-encode = %v, %v; want true, true", playable, known)
	}

	noHigh := reencode
	noHigh.Video = []VideoCapability{{
		Codec: "h264", Profiles: []string{"main"}, MaxLevel: 51,
		MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"},
	}}
	if playable, known := DevicePlayable(noHigh, hdrVersion, hdrCopies); playable || !known {
		t.Fatalf("an HLS device without H.264 High = %v, %v; want false, true", playable, known)
	}

	failedReencode := reencode
	failedReencode.CannotPlay = []CannotPlay{{VersionID: "v2", Picture: "re-encoded"}}
	if playable, known := DevicePlayable(failedReencode, hdrVersion, hdrCopies); playable || !known {
		t.Fatalf("a device that failed the re-encode = %v, %v; want false, true", playable, known)
	}

	failedAsIs := reencode
	failedAsIs.CannotPlay = []CannotPlay{{VersionID: "v2"}}
	if playable, known := DevicePlayable(failedAsIs, hdrVersion, hdrCopies); !playable || !known {
		t.Fatalf("a device that failed the film's own picture but has not failed the re-encode = %v, %v; want true, true", playable, known)
	}
}

// A picture is copied in Playability exactly when spec.CanCopyPicture says it
// can be copied, and no device that cannot re-encode it is told it plays.
func TestDevicePlayableSharesStaticPictureCopyabilityWithPlay(t *testing.T) {
	dv5 := &media.Picture{
		Codec: "hevc", Profile: "Main 10", Level: 153, Width: 1920, Height: 1080,
		FrameRate: 24, BitDepth: 10, Transfer: spec.PQ, DolbyVision: &media.DolbyVision{Profile: 5},
	}
	dv5Video := VideoCapability{
		Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153,
		MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60,
		Ranges: []string{"dolby-vision"}, DolbyVisionProfiles: []int{5},
	}
	dv5Device := Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true},
		Video:    []VideoCapability{dv5Video},
		Audio:    []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	dv5Mp4Version := readyVersion("dv5-mp4")
	dv5Mp4Version.Tracks = []collection.Track{{ID: "dv5-mp4.0", Kind: "audio", Codec: "truehd", Channels: 8, Default: true}}

	vp9 := &media.Picture{
		Codec: "vp9", Profile: "Profile 0", Width: 320, Height: 180, FrameRate: 24, BitDepth: 8,
	}
	h264HDR := &media.Picture{
		Codec: "h264", Profile: "High", Level: 51, Width: 1920, Height: 1080,
		FrameRate: 24, BitDepth: 8, Transfer: spec.PQ,
	}
	hevcMain12 := &media.Picture{
		Codec: "hevc", Profile: "Main 12", Level: 153, Width: 1920, Height: 1080,
		FrameRate: 24, BitDepth: 10,
	}
	av1TwelveBit := &media.Picture{
		Codec: "av1", Profile: "Main", Level: 8, Width: 1920, Height: 1080,
		FrameRate: 24, BitDepth: 12,
	}
	dv7 := &media.Picture{
		Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
		FrameRate: 24, BitDepth: 10, Transfer: spec.PQ,
		DolbyVision: &media.DolbyVision{Profile: 7, Compatibility: 6},
	}

	cases := []struct {
		name      string
		container string
		version   collection.Version
		picture   *media.Picture
		device    Device
		copyable  bool
		playable  bool
	}{
		{
			name: "dolby vision profile 5 in MKV", container: "mkv",
			version: readyVersion("dv5-mkv"), picture: dv5, device: dv5Device,
			copyable: false, playable: false,
		},
		{
			name: "dolby vision profile 5 in MP4 with unsupported default audio", container: "mp4",
			version: dv5Mp4Version, picture: dv5, device: dv5Device,
			copyable: false, playable: false,
		},
		{
			name: "VP9 in MKV", container: "mkv",
			version: readyVersion("vp9"), picture: vp9,
			device: hlsOnly(VideoCapability{
				Codec: "vp9", Profiles: []string{"profile-0"}, MaxLevel: 62,
				MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"sdr"},
			}),
			copyable: false, playable: false,
		},
		{
			name: "H.264 HDR10 without a re-encode", container: "mkv",
			version: readyVersion("h264-hdr"), picture: h264HDR,
			device: hlsOnly(VideoCapability{
				Codec: "h264", Profiles: []string{"high"}, MaxLevel: 52,
				MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"hdr10"},
			}),
			copyable: false, playable: false,
		},
		{
			name: "HEVC Main 12 without a re-encode", container: "mkv",
			version: readyVersion("hevc-main12"), picture: hevcMain12,
			device: hlsOnly(VideoCapability{
				Codec: "hevc", Profiles: []string{"main-12"}, MaxLevel: 153,
				MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"},
			}),
			copyable: false, playable: false,
		},
		{
			name: "AV1 12-bit without a re-encode", container: "mkv",
			version: readyVersion("av1-12"), picture: av1TwelveBit,
			device: hlsOnly(VideoCapability{
				Codec: "av1", Profiles: []string{"main"}, MaxLevel: 8,
				MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"},
			}),
			copyable: false, playable: false,
		},
		{
			name: "degenerate width", container: "mkv",
			version: readyVersion("width-one"), picture: sdrPicture(1, 180),
			device: hlsOnly(VideoCapability{
				Codec: "h264", Profiles: []string{"high"}, MaxLevel: 52,
				MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"sdr"},
			}),
			copyable: false, playable: false,
		},
		{
			name: "degenerate height", container: "mkv",
			version: readyVersion("height-one"), picture: sdrPicture(320, 1),
			device: hlsOnly(VideoCapability{
				Codec: "h264", Profiles: []string{"high"}, MaxLevel: 52,
				MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"sdr"},
			}),
			copyable: false, playable: false,
		},
		{
			name: "H.264 SDR copy", container: "mkv",
			version: readyVersion("h264-sdr"), picture: sdrPicture(320, 180),
			device: hlsOnly(VideoCapability{
				Codec: "h264", Profiles: []string{"high"}, MaxLevel: 52,
				MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"sdr"},
			}),
			copyable: true, playable: true,
		},
		{
			name: "dolby vision profile 7 base copy", container: "mkv",
			version: readyVersion("dv7"), picture: dv7,
			device: hlsOnly(VideoCapability{
				Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153,
				MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"hdr10"},
			}),
			copyable: true, playable: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			copy := presentCopyIn(tc.version.ID, tc.container, tc.picture)
			copyable := spec.Source{Streams: copy.Reading.Streams()}.CanCopyPicture()
			if copyable != tc.copyable {
				t.Fatalf("CanCopyPicture = %v, want %v", copyable, tc.copyable)
			}
			playable, known := DevicePlayable(tc.device, tc.version, []collection.Copy{copy})
			if !known || playable != tc.playable {
				t.Fatalf("DevicePlayable = %v, %v; want %v, true", playable, known, tc.playable)
			}
		})
	}
}

func TestDevicePlayableOmitsUnknownVersionsAndRejectsUnplayablePictures(t *testing.T) {
	waiting := readyVersion("waiting")
	waiting.State = "waiting"
	if playable, known := DevicePlayable(directDevice("mkv"), waiting, []collection.Copy{presentCopy("waiting", sdrPicture(320, 180))}); playable || known {
		t.Fatalf("a version not ready = %v, %v; want false, false", playable, known)
	}

	version := readyVersion("v1")
	if playable, known := DevicePlayable(directDevice("mkv"), version, nil); playable || known {
		t.Fatalf("a version with no copy = %v, %v; want false, false", playable, known)
	}
	held := presentCopy("v1", sdrPicture(320, 180))
	held.Held = true
	if playable, known := DevicePlayable(directDevice("mkv"), version, []collection.Copy{held}); playable || known {
		t.Fatalf("a version with only a held copy = %v, %v; want false, false", playable, known)
	}

	noPicture := presentCopy("v1", nil)
	if playable, known := DevicePlayable(directDevice("mkv"), version, []collection.Copy{noPicture}); playable || !known {
		t.Fatalf("a ready copy with no picture = %v, %v; want false, true", playable, known)
	}
}

func TestDevicePlayableLearnsFirefoxMisreadsAsPlayDoes(t *testing.T) {
	t.Run("late-start MP4", func(t *testing.T) {
		version := readyVersion("v1")
		copy := presentCopyIn("v1", "mp4", sdrPicture(320, 180))
		copy.StartMs = 500

		without := directDevice("mp4")
		if playable, known := DevicePlayable(without, version, []collection.Copy{copy}); !playable || !known {
			t.Fatalf("coming from Chrome = %v, %v; want true, true", playable, known)
		}
		chrome := directDevice("mp4")
		chrome.LearnFromUserAgent("Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 Chrome/140.0.0.0 Safari/537.36")
		if chrome.MisplacesMP4EmptyEdits {
			t.Fatal("Chrome was taken for Firefox")
		}

		firefox := directDevice("mp4")
		firefox.LearnFromUserAgent(firefoxAgent)
		if !firefox.MisplacesMP4EmptyEdits {
			t.Fatal("Firefox did not learn its MP4 empty-edit misread")
		}
		if playable, known := DevicePlayable(firefox, version, []collection.Copy{copy}); playable || !known {
			t.Fatalf("file-only Firefox on a late-start MP4 = %v, %v; want false, true", playable, known)
		}

		withHLS := directDevice("mp4")
		withHLS.Delivery = []string{"file", "hls"}
		withHLS.LearnFromUserAgent(firefoxAgent)
		if playable, known := DevicePlayable(withHLS, version, []collection.Copy{copy}); !playable || !known {
			t.Fatalf("Firefox with HLS on a late-start MP4 = %v, %v; want true, true", playable, known)
		}

		quickTime := presentCopyIn("v1", "mov", sdrPicture(320, 180))
		quickTime.StartMs = 500
		withQuickTime := directDevice("mov")
		withQuickTime.LearnFromUserAgent(firefoxAgent)
		if playable, known := DevicePlayable(withQuickTime, version, []collection.Copy{quickTime}); playable || !known {
			t.Fatalf("Firefox on a late-start QuickTime file = %v, %v; want false, true", playable, known)
		}
	})

	t.Run("late-picture VP9 MP4", func(t *testing.T) {
		version := readyVersion("v2")
		copy := presentCopyIn("v2", "mp4", &media.Picture{
			Codec: "vp9", Profile: "Profile 0", Width: 320, Height: 180, FrameRate: 24, BitDepth: 8,
		})
		copy.PictureLate = true
		device := Device{
			Delivery: []string{"file", "hls"},
			File:     FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true},
			Video: []VideoCapability{{
				Codec: "vp9", Profiles: []string{"profile-0"}, MaxLevel: 62,
				MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"sdr"},
			}},
			Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		}
		if playable, known := DevicePlayable(device, version, []collection.Copy{copy}); !playable || !known {
			t.Fatalf("coming from Chrome = %v, %v; want true, true", playable, known)
		}
		device.LearnFromUserAgent(firefoxAgent)
		if playable, known := DevicePlayable(device, version, []collection.Copy{copy}); playable || !known {
			t.Fatalf("Firefox on a late-picture VP9 MP4 = %v, %v; want false, true", playable, known)
		}
	})
}

func TestDevicePlayableReencodeRequiresPositivePictureLength(t *testing.T) {
	base := readyVersion("v1")
	base.LengthMs = nil
	device := reencodeDevice()
	cases := []struct {
		name          string
		pictureLength int64
		versionLength *int64
		videoEnd      int64
		startMs       int64
		want          bool
	}{
		{"unknown length everywhere", 0, nil, 0, 0, false},
		{"picture length one millisecond", 1, nil, 0, 0, true},
		{"picture length zero with no version length", 0, nil, 0, 100, false},
		{"version length zero", 0, ptrMs(0), 0, 0, false},
		{"version length one millisecond", 0, ptrMs(1), 0, 0, true},
		{"measured picture ends where it starts", 5_000, ptrMs(9_000), 1_000_000, 100, false},
		{"measured picture ends one tick after it starts", 5_000, ptrMs(9_000), 1_000_001, 100, true},
		{"measured start with no positive end", 5_000, nil, 100, 300, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			picture := hdrPicture()
			picture.LengthMs = tc.pictureLength
			version := base
			version.LengthMs = tc.versionLength
			copy := presentCopy("v1", picture)
			copy.VideoEndTicks = tc.videoEnd
			copy.PictureStartMs = tc.startMs

			if got := reencodeLengthKnown(picture, version, copy); got != tc.want {
				t.Fatalf("reencodeLengthKnown = %v, want %v", got, tc.want)
			}
			if playable, known := DevicePlayable(device, version, []collection.Copy{copy}); playable != tc.want || !known {
				t.Fatalf("DevicePlayable = %v, %v; want %v, true", playable, known, tc.want)
			}
		})
	}
}

func TestPlayableHereWithNoPoolAnswersNothing(t *testing.T) {
	answers, err := (&Service{}).PlayableHere(context.Background(), "", "title", []collection.Version{readyVersion("v1")}, Device{})
	if err != nil || len(answers) != 0 {
		t.Fatalf("PlayableHere without a pool = %v, %v; want empty, nil", answers, err)
	}
}

// No read version means no question for Postgres: a lazy pool whose dial would
// fail must never be dialled.
func TestPlayableHereReturnsBeforeQueryingWhenNoVersionIsRead(t *testing.T) {
	settings, err := pgxpool.ParseConfig("postgres://test:test@127.0.0.1:1/test")
	if err != nil {
		t.Fatal(err)
	}
	var dials atomic.Int64
	settings.ConnConfig.DialFunc = func(context.Context, string, string) (net.Conn, error) {
		dials.Add(1)
		return nil, errors.New("no database is needed for a version that is not read")
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), settings)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	before := dials.Load()
	service := &Service{Pool: pool}
	versions := []collection.Version{
		{ID: "waiting", State: "waiting"},
		{ID: "failed", State: "failed", Reason: "unreadable"},
		{ID: "unsupported", State: "unsupported"},
	}
	answers, err := service.PlayableHere(context.Background(), "", "title", versions, Device{Delivery: []string{"hls"}})
	if err != nil || len(answers) != 0 {
		t.Fatalf("PlayableHere with no read version = %v, %v; want empty, nil", answers, err)
	}
	if got := dials.Load(); got != before {
		t.Fatalf("PlayableHere dialled Postgres %d times for no read version", got-before)
	}
}
