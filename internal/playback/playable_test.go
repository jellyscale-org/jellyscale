package playback

import (
	"context"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
)

func readyVersion(id string) collection.Version {
	return collection.Version{
		ID:    id,
		State: "read",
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

func presentCopy(versionID string, picture *media.Picture) collection.Copy {
	return collection.Copy{
		ID: "copy-" + versionID, VersionID: versionID, Container: "mkv",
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

	hdrPicture := &media.Picture{
		Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
		FrameRate: 24, BitDepth: 10, Transfer: "smpte2084",
	}
	hdrVersion := readyVersion("v2")
	hdrCopies := []collection.Copy{presentCopy("v2", hdrPicture)}
	reencodeDevice := Device{
		Delivery: []string{"hls"},
		Video: []VideoCapability{{
			Codec: "h264", Profiles: []string{"high"}, MaxLevel: 51,
			MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"},
		}},
		// Play converts the sound when the picture is re-encoded; the device's
		// audio list does not gate that path.
		Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	if playable, known := DevicePlayable(reencodeDevice, hdrVersion, hdrCopies); !playable || !known {
		t.Fatalf("an HLS device that takes an H.264 re-encode = %v, %v; want true, true", playable, known)
	}

	noHigh := reencodeDevice
	noHigh.Video = []VideoCapability{{
		Codec: "h264", Profiles: []string{"main"}, MaxLevel: 51,
		MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"},
	}}
	if playable, known := DevicePlayable(noHigh, hdrVersion, hdrCopies); playable || !known {
		t.Fatalf("an HLS device without H.264 High = %v, %v; want false, true", playable, known)
	}

	failedReencode := reencodeDevice
	failedReencode.CannotPlay = []CannotPlay{{VersionID: "v2", Picture: "re-encoded"}}
	if playable, known := DevicePlayable(failedReencode, hdrVersion, hdrCopies); playable || !known {
		t.Fatalf("a device that failed the re-encode = %v, %v; want false, true", playable, known)
	}

	failedAsIs := reencodeDevice
	failedAsIs.CannotPlay = []CannotPlay{{VersionID: "v2"}}
	if playable, known := DevicePlayable(failedAsIs, hdrVersion, hdrCopies); !playable || !known {
		t.Fatalf("a device that failed the film's own picture but has not failed the re-encode = %v, %v; want true, true", playable, known)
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

	dv5 := &media.Picture{
		Codec: "hevc", Profile: "Main 10", Level: 153, Width: 1920, Height: 1080,
		FrameRate: 24, BitDepth: 10, Transfer: "smpte2084",
		DolbyVision: &media.DolbyVision{Profile: 5},
	}
	dv5Version := readyVersion("dv5")
	reencodeDevice := Device{
		Delivery: []string{"hls"},
		Video: []VideoCapability{{
			Codec: "h264", Profiles: []string{"high"}, MaxLevel: 51,
			MaxWidth: 1920, MaxHeight: 1080, MaxFrameRate: 60, Ranges: []string{"sdr"},
		}},
		Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	if playable, known := DevicePlayable(reencodeDevice, dv5Version, []collection.Copy{presentCopy("dv5", dv5)}); playable || !known {
		t.Fatalf("a Dolby Vision profile 5 picture with no base layer = %v, %v; want false, true", playable, known)
	}

	dv7 := &media.Picture{
		Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
		FrameRate: 24, BitDepth: 10, Transfer: "smpte2084",
		DolbyVision: &media.DolbyVision{Profile: 7, Compatibility: 6},
	}
	dv7Version := readyVersion("dv7")
	dv7Device := Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mkv"}},
		Video: []VideoCapability{{
			Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153,
			MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"hdr10"},
		}},
		Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
	}
	if playable, known := DevicePlayable(dv7Device, dv7Version, []collection.Copy{presentCopy("dv7", dv7)}); !playable || !known {
		t.Fatalf("a Dolby Vision profile 7 picture shown as its HDR10 base = %v, %v; want true, true", playable, known)
	}
}

func TestPlayableHereWithNoPoolAnswersNothing(t *testing.T) {
	answers, err := (&Service{}).PlayableHere(context.Background(), "title", []collection.Version{readyVersion("v1")}, Device{})
	if err != nil || len(answers) != 0 {
		t.Fatalf("PlayableHere without a pool = %v, %v; want empty, nil", answers, err)
	}
}
