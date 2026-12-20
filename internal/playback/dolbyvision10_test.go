package playback

import (
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// dv10Picture is a 4K AV1 Main picture with Dolby Vision profile 10 of the
// compatibility id, in the transfer its base layer has: PQ for 10.1, and for
// 10.0, which has no base layer; BT.709 for 10.2; HLG for 10.4.
func dv10Picture(compatibility int) media.Picture {
	transfer := map[int]string{0: spec.PQ, 1: spec.PQ, 2: "bt709", 4: spec.HLG}[compatibility]
	return media.Picture{
		Codec: "av1", Profile: "Main", Level: 13, Width: 3840, Height: 2160,
		FrameRate: 23.976, BitDepth: 10, Transfer: transfer,
		DolbyVision: &media.DolbyVision{Profile: 10, Level: 10, Compatibility: compatibility},
	}
}

// av1Lists is an AV1 Main entry that fits every picture here, so that what a
// device shows of one is down to the ranges and Dolby Vision profiles it lists.
func av1Lists(ranges []string, profiles ...int) VideoCapability {
	return VideoCapability{Codec: "av1", Profiles: []string{"main"}, MaxLevel: 31, MaxWidth: 3840, MaxHeight: 2160,
		MaxFrameRate: 60, Ranges: ranges, DolbyVisionProfiles: profiles}
}

// A device shows a profile 10 picture as Dolby Vision only when it lists
// profile 10, and listing profile 8 is not that. Any other device is shown its
// base layer, as for profile 8, when it lists the range that layer is in: HDR10
// for 10.1, SDR for 10.2, HLG for 10.4. Profile 10.0 has no base layer, so it is
// shown to no device that does not list profile 10. The plain pictures first
// show that the entry fits otherwise, so a picture not shown below is not shown
// for its Dolby Vision.
func TestADolbyVisionProfile10PictureIsShownAsDolbyVisionOnlyToADeviceThatListsProfile10(t *testing.T) {
	plain := func(transfer string) media.Picture {
		picture := dv10Picture(1)
		picture.Transfer, picture.DolbyVision = transfer, nil
		return picture
	}
	hdr10, hlg, sdr := av1Lists([]string{"sdr", "hdr10"}), av1Lists([]string{"sdr", "hlg"}), av1Lists([]string{"sdr"})
	profile8 := av1Lists([]string{"sdr", "hdr10", "dolby-vision"}, 8)
	profile10 := av1Lists([]string{"sdr", "hdr10", "dolby-vision"}, 10)
	for _, test := range []struct {
		name    string
		picture media.Picture
		video   VideoCapability
		shown   string // "" for a picture the device cannot show.
	}{
		{"plain hdr10 on a device that lists hdr10", plain(spec.PQ), hdr10, "hdr10"},
		{"plain hlg on a device that lists hlg", plain(spec.HLG), hlg, "hlg"},
		{"plain sdr on a device that lists sdr", plain("bt709"), sdr, "sdr"},

		{"10.1 on a device that lists hdr10", dv10Picture(1), hdr10, "hdr10"},
		{"10.4 on a device that lists hlg", dv10Picture(4), hlg, "hlg"},
		{"10.2 on a device that lists sdr", dv10Picture(2), sdr, "sdr"},
		{"10.1 on a device that lists profile 8", dv10Picture(1), profile8, "hdr10"},
		{"10.1 on a device that lists hlg", dv10Picture(1), hlg, ""},
		{"10.1 on a device that lists sdr", dv10Picture(1), sdr, ""},
		{"10.4 on a device that lists hdr10", dv10Picture(4), hdr10, ""},
		{"10.0 on a device that lists hdr10", dv10Picture(0), hdr10, ""},

		{"10.0 on a device that lists profile 10", dv10Picture(0), profile10, "dolby-vision"},
		{"10.1 on a device that lists profile 10", dv10Picture(1), profile10, "dolby-vision"},
		{"10.2 on a device that lists profile 10", dv10Picture(2), profile10, "dolby-vision"},
		{"10.4 on a device that lists profile 10", dv10Picture(4), profile10, "dolby-vision"},
	} {
		t.Run(test.name, func(t *testing.T) {
			shown, ok := test.video.shows(test.picture)
			if shown != test.shown || ok != (test.shown != "") {
				t.Errorf("shown as %q, %v; want %q, %v", shown, ok, test.shown, test.shown != "")
			}
		})
	}
}

// What a device is offered of a profile 10 film (the playable-here answer,
// which Play follows): the film as it is on a device that lists profile 10, or
// the range of its base layer, as the file where it plays the container and
// else as an HLS copy; on any other device an SDR re-encode when it takes H.264
// High over HLS, and when it does not, nothing. A device that reported the film
// failed it as it was sent is offered that re-encode, not the same copy again.
// A film with no base layer (10.0) is never re-encoded, and is no HLS copy either, because a copy has no base
// layer to name: only the file itself plays, on a device that lists profile 10.
func TestADolbyVisionProfile10FilmIsOfferedAsItIsToADeviceThatListsProfile10OrTheRangeOfItsBaseLayer(t *testing.T) {
	h264 := VideoCapability{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 52, MaxWidth: 3840, MaxHeight: 2160,
		MaxFrameRate: 60, Ranges: []string{"sdr"}}
	device := func(delivery []string, video ...VideoCapability) Device {
		return Device{Delivery: delivery, File: FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true},
			Video: video, Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}}
	}
	failed := func(device Device) Device {
		device.CannotPlay = []CannotPlay{{VersionID: "v1", Picture: "as-it-is"}}
		return device
	}
	hls, fileAndHLS := []string{"hls"}, []string{"file", "hls"}
	hdr10, hlg, sdr := av1Lists([]string{"sdr", "hdr10"}), av1Lists([]string{"sdr", "hlg"}), av1Lists([]string{"sdr"})
	profile8 := av1Lists([]string{"sdr", "hdr10", "dolby-vision"}, 8)
	profile10 := av1Lists([]string{"sdr", "hdr10", "dolby-vision"}, 10)
	for _, test := range []struct {
		name          string
		compatibility int
		device        Device
		want          string // The first rendition as "sent delivery shown"; "" when the film does not play here.
	}{
		{"10.1 on a device that lists hdr10 and takes an H.264 re-encode", 1, device(hls, hdr10, h264), "as-it-is hls hdr10"},
		{"10.4 on a device that lists hlg and takes an H.264 re-encode", 4, device(hls, hlg, h264), "as-it-is hls hlg"},
		{"10.2 on a device that lists sdr and takes an H.264 re-encode", 2, device(hls, sdr, h264), "as-it-is hls sdr"},
		{"10.1 on a device that lists profile 8 and takes an H.264 re-encode", 1, device(hls, profile8, h264), "as-it-is hls hdr10"},
		{"10.1 on a device that lists hdr10 and takes no H.264 re-encode", 1, device(hls, hdr10), "as-it-is hls hdr10"},
		{"10.1 on a device that lists profile 8 and takes no H.264 re-encode", 1, device(hls, profile8), "as-it-is hls hdr10"},
		{"10.1 on a device that lists hdr10 and plays the file", 1, device(fileAndHLS, hdr10), "as-it-is file hdr10"},
		{"10.1 on a device that lists hdr10 and reported the copy failed", 1, failed(device(hls, hdr10, h264)), "re-encoded hls hdr10"},
		{"10.1 on a device that lists hlg and takes an H.264 re-encode", 1, device(hls, hlg, h264), "re-encoded hls sdr"},
		{"10.1 on a device that lists sdr and takes an H.264 re-encode", 1, device(hls, sdr, h264), "re-encoded hls sdr"},
		{"10.1 on a device that lists hlg and takes no H.264 re-encode", 1, device(hls, hlg), ""},
		{"10.0 on a device that lists hdr10 and takes no H.264 re-encode", 0, device(hls, hdr10), ""},
		{"10.0 on a device that lists hdr10 and takes an H.264 re-encode", 0, device(hls, hdr10, h264), ""},
		{"10.0 on a device that lists hlg and takes an H.264 re-encode", 0, device(hls, hlg, h264), ""},
		{"10.0 on a device that lists sdr and takes an H.264 re-encode", 0, device(hls, sdr, h264), ""},
		{"10.0 on a device that lists profile 8 and takes an H.264 re-encode", 0, device(hls, profile8, h264), ""},

		{"10.1 over HLS on a device that lists profile 10", 1, device(hls, profile10), "as-it-is hls dolby-vision"},
		{"10.1 on a device that lists profile 10 and plays the file", 1, device(fileAndHLS, profile10), "as-it-is file dolby-vision"},
		{"10.0 over HLS on a device that lists profile 10", 0, device(hls, profile10, h264), ""},
		{"10.0 on a device that lists profile 10 and plays the file", 0, device(fileAndHLS, profile10), "as-it-is file dolby-vision"},
	} {
		t.Run(test.name, func(t *testing.T) {
			picture := dv10Picture(test.compatibility)
			version, found := readyVersion("v1"), presentCopyIn("v1", "mkv", &picture)
			got := ""
			if renditions := renditionsFor(test.device, version, found); len(renditions) > 0 {
				got = renditions[0].Picture.Sent + " " + renditions[0].Delivery + " " + renditions[0].Picture.Shown
			}
			if got != test.want {
				t.Errorf("offered %q, want %q", got, test.want)
			}
			playable, known := DevicePlayable(test.device, version, []collection.Copy{found})
			if !known || playable != (test.want != "") {
				t.Errorf("DevicePlayable = %v, %v; want %v, true", playable, known, test.want != "")
			}
		})
	}
}
