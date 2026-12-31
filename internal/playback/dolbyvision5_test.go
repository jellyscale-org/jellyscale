package playback

import (
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

func TestNoBaseLayerDolbyVisionConversionHasNoFallback(t *testing.T) {
	for _, tc := range []struct {
		name         string
		codec        string
		profileName  string
		level        int
		dv           *media.DolbyVision
		wantFallback bool
	}{
		{
			name: "dv 5.0 has no fallback", codec: "hevc", profileName: "Main 10", level: 153,
			dv: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 0}, wantFallback: false,
		},
		{
			name: "dv 5.1 has no fallback", codec: "hevc", profileName: "Main 10", level: 153,
			dv: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 1}, wantFallback: false,
		},
		{
			name: "dv 8.0 has no fallback", codec: "hevc", profileName: "Main 10", level: 153,
			dv: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 0}, wantFallback: false,
		},
		{
			name: "dv 10.0 has no fallback", codec: "av1", profileName: "Main", level: 13,
			dv: &media.DolbyVision{Profile: 10, Level: 10, Compatibility: 0}, wantFallback: false,
		},
		{
			name: "dv 8.1 keeps fallback", codec: "hevc", profileName: "Main 10", level: 153,
			dv: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 1}, wantFallback: true,
		},
		{
			name: "dv 7.6 keeps fallback", codec: "hevc", profileName: "Main 10", level: 153,
			dv: &media.DolbyVision{Profile: 7, Level: 6, Compatibility: 6}, wantFallback: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			picture := media.Picture{
				Codec: tc.codec, Profile: tc.profileName, Level: tc.level,
				Width: 3840, Height: 2160, BitDepth: 10, FrameRate: 24,
				Transfer: spec.PQ, DolbyVision: tc.dv,
			}
			version := readyVersion("v1")
			found := presentCopyIn("v1", "mp4", &picture)
			found.Reading.Tracks = []media.Track{
				{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, Language: "eng", Default: true},
			}
			found.Keyframes = []int64{0, 20_000_000, 40_000_000}
			found.VideoEndTicks = 60_000_000
			version.Tracks = []collection.Track{
				{ID: "v1.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
			}
			length := int64(6000)
			version.LengthMs = &length
			// Use a plain copyable source only for NewSpec when verifying cut.conversion directly on
			// DV 5 / 10.0 so we prove cut.conversion itself never attaches a fallback.
			copySourceStreams := found.Reading.Streams()
			if tc.dv.Profile == 5 || tc.dv.Profile == 10 {
				plain := picture
				plain.DolbyVision = nil
				copySourceStreams = append([]media.MediaStream{plain.Stream()}, found.Reading.Streams()[1:]...)
			}
			source := spec.Source{
				ID: compact(found.ID), ETag: found.Token, Container: found.Container, Size: found.Size,
				RunTimeTicks: length * ticksPerMs, Streams: copySourceStreams,
				Keyframes: found.Keyframes, VideoEnd: found.VideoEndTicks,
			}
			layout, ok := spec.CopyLayout(found.Keyframes, found.VideoEndTicks-found.Keyframes[0])
			if !ok {
				t.Fatal("failed to build copy layout")
			}
			cut := &copySource{
				source: source, keyframes: found.Keyframes, end: found.VideoEndTicks,
				layout: layout, picture: picture, shown: "dolby-vision",
			}
			device := Device{
				Delivery: []string{"hls"},
				Video: []VideoCapability{{
					Codec: tc.codec, Profiles: []string{profileName(tc.profileName)}, MaxLevel: tc.level,
					MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60,
					Ranges: []string{"dolby-vision", "hdr10"}, DolbyVisionProfiles: []int{tc.dv.Profile},
				}},
				Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
			}
			choice := soundChoice{
				track: version.Tracks[0], index: 1, copied: true,
				encodeCodec: "aac", encodeChannels: 2, encodeBitrate: convertedAudioBitrate,
			}
			conv, err := cut.conversion(device, version, found, choice, 0)
			if err != nil {
				t.Fatalf("cut.conversion: %v", err)
			}
			if (conv.fallback != nil) != tc.wantFallback {
				t.Fatalf("conv.fallback != nil is %v, want %v (fallback=%+v)", conv.fallback != nil, tc.wantFallback, conv.fallback)
			}
		})
	}
}

func TestFallbackAllowedRejectsNoBaseLayerDolbyVision(t *testing.T) {
	dv5 := media.Picture{Codec: "hevc", Width: 3840, Height: 2160, Transfer: spec.PQ, DolbyVision: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 0}}
	dv51 := media.Picture{Codec: "hevc", Width: 3840, Height: 2160, Transfer: spec.PQ, DolbyVision: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 1}}
	dv80 := media.Picture{Codec: "hevc", Width: 3840, Height: 2160, Transfer: spec.PQ, DolbyVision: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 0}}
	dv100 := media.Picture{Codec: "av1", Width: 3840, Height: 2160, Transfer: spec.PQ, DolbyVision: &media.DolbyVision{Profile: 10, Level: 10, Compatibility: 0}}
	dv81 := media.Picture{Codec: "hevc", Width: 3840, Height: 2160, Transfer: spec.PQ, DolbyVision: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 1}}

	for _, tc := range []struct {
		name   string
		stream PlanStream
		want   bool
	}{
		{"nil fallback", PlanStream{}, false},
		{"dv5 source", PlanStream{Fallback: &PlanFallback{Source: &dv5}}, false},
		{"dv5.1 source", PlanStream{Fallback: &PlanFallback{Source: &dv51}}, false},
		{"dv8.0 source", PlanStream{Fallback: &PlanFallback{Source: &dv80}}, false},
		{"dv10.0 source", PlanStream{Fallback: &PlanFallback{Source: &dv100}}, false},
		{"dv8.1 source", PlanStream{Fallback: &PlanFallback{Source: &dv81}}, true},
		{"nil source defers to db check", PlanStream{Fallback: &PlanFallback{}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := fallbackAllowed(tc.stream); got != tc.want {
				t.Errorf("fallbackAllowed = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDolbyVisionProfile5NeverReencodesOrCopiesAcrossDeviceStates(t *testing.T) {
	dv5 := media.Picture{
		Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
		BitDepth: 10, FrameRate: 24, Transfer: spec.PQ, LengthMs: 120_000,
		DolbyVision: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 0},
	}
	version := readyVersion("v1")
	version.Tracks = []collection.Track{
		{ID: "v1.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true},
	}
	found := presentCopyIn("v1", "mp4", &dv5)
	found.Reading.Tracks = []media.Track{
		{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, Language: "eng", Default: true},
	}
	length := int64(120_000)
	version.LengthMs = &length
	found.Keyframes = []int64{0, 20_000_000, 40_000_000}
	found.VideoEndTicks = length * ticksPerMs

	hevcDV5 := VideoCapability{
		Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153,
		MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60,
		Ranges: []string{"sdr", "hdr10", "dolby-vision"}, DolbyVisionProfiles: []int{5},
	}
	hevcHDR := VideoCapability{
		Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153,
		MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60,
		Ranges: []string{"sdr", "hdr10", "dolby-vision"}, DolbyVisionProfiles: []int{8},
	}
	h264SDR := VideoCapability{
		Codec: "h264", Profiles: []string{"high"}, MaxLevel: 52,
		MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60,
		Ranges: []string{"sdr"},
	}
	audio := []AudioCapability{{Codec: "aac", MaxChannels: 2}}
	audioID := "v1.0"

	if opts := automaticReencodeOptions(Device{Delivery: []string{"hls"}, Video: []VideoCapability{hevcDV5, h264SDR}, Audio: audio}, dv5, 0, reencodeFailures{}); len(opts) != 0 {
		t.Fatalf("automaticReencodeOptions returned %+v for DV5, want empty", opts)
	}
	if _, _, ok := hdrReencodeTarget(dv5); ok {
		t.Fatal("hdrReencodeTarget returned ok=true for DV5")
	}
	dv5NonZeroCompat := dv5
	dv5NonZeroCompat.DolbyVision = &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 1}
	dv51Found := found
	dv51Found.Reading.Picture = &dv5NonZeroCompat
	if why := (Device{Delivery: []string{"file", "hls"}, File: FileCapability{Containers: []string{"mp4"}}, Video: []VideoCapability{hevcHDR, h264SDR}, Audio: audio}).reencodeFact(version, dv51Found); why != "no-base-layer" {
		t.Fatalf("reencodeFact for DV 5.1 = %q, want no-base-layer", why)
	}
	if opts := automaticReencodeOptions(Device{Delivery: []string{"hls"}, Video: []VideoCapability{hevcDV5, h264SDR}, Audio: audio}, dv5NonZeroCompat, 0, reencodeFailures{}); len(opts) != 0 {
		t.Fatalf("automaticReencodeOptions returned %+v for DV 5.1, want empty", opts)
	}
	if _, _, ok := hdrReencodeTarget(dv5NonZeroCompat); ok {
		t.Fatal("hdrReencodeTarget returned ok=true for DV 5.1")
	}
	if renditions := renditionsForWithFailures(Device{Delivery: []string{"file", "hls"}, File: FileCapability{Containers: []string{"mp4"}}, Video: []VideoCapability{hevcHDR, h264SDR}, Audio: audio}, version, dv51Found, reencodeFailures{}); len(renditions) != 0 {
		t.Fatalf("expected no renditions for DV 5.1 on non-DV5 client, got %+v", renditions)
	}

	for _, tc := range []struct {
		name     string
		device   Device
		wantOrig bool
	}{
		{
			name: "dv5 capable file and hls offers only direct play original",
			device: Device{
				Delivery: []string{"file", "hls"},
				File:     FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true},
				Video:    []VideoCapability{hevcDV5, h264SDR},
				Audio:    audio,
			},
			wantOrig: true,
		},
		{
			name: "dv5 capable hls only is refused",
			device: Device{
				Delivery: []string{"hls"},
				Video:    []VideoCapability{hevcDV5, h264SDR},
				Audio:    audio,
			},
			wantOrig: false,
		},
		{
			name: "dv5 capable with version as-it-is cannotPlay is refused",
			device: Device{
				Delivery:   []string{"file", "hls"},
				File:       FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true},
				Video:      []VideoCapability{hevcDV5, h264SDR},
				Audio:      audio,
				CannotPlay: []CannotPlay{{VersionID: "v1", Picture: "as-it-is"}},
			},
			wantOrig: false,
		},
		{
			name: "dv5 capable with version re-encoded cannotPlay is refused",
			device: Device{
				Delivery:   []string{"file", "hls"},
				File:       FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true},
				Video:      []VideoCapability{hevcDV5, h264SDR},
				Audio:      audio,
				CannotPlay: []CannotPlay{{VersionID: "v1", Picture: "re-encoded"}},
			},
			wantOrig: false,
		},
		{
			name: "dv5 capable with sound-did-not-start on default audio is refused",
			device: Device{
				Delivery:   []string{"file", "hls"},
				File:       FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true},
				Video:      []VideoCapability{hevcDV5, h264SDR},
				Audio:      audio,
				CannotPlay: []CannotPlay{{VersionID: "v1", TrackID: &audioID, Reason: soundDidNotStart}},
			},
			wantOrig: false,
		},
		{
			name: "non-dv5 client with hdr10 and dv8 is refused",
			device: Device{
				Delivery: []string{"file", "hls"},
				File:     FileCapability{Containers: []string{"mp4"}, ChoosesAudio: true},
				Video:    []VideoCapability{hevcHDR, h264SDR},
				Audio:    audio,
			},
			wantOrig: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			renditions := renditionsForWithFailures(tc.device, version, found, reencodeFailures{})
			if !tc.wantOrig {
				if len(renditions) != 0 {
					t.Fatalf("expected no renditions, got %+v", renditions)
				}
				return
			}
			if len(renditions) != 1 || renditions[0].ID != originalRenditionID || renditions[0].Delivery != "file" {
				t.Fatalf("expected sole direct-play original rendition, got %+v", renditions)
			}
			if why := tc.device.reencodeFact(version, found); why != "no-base-layer" {
				t.Errorf("reencodeFact = %q, want no-base-layer", why)
			}
		})
	}
}
