package playback

import (
	"fmt"
	"slices"
	"strings"
)

// ReadinessProfile pairs a stable profile name with the Device capability
// statement evaluated during a readiness audit.
type ReadinessProfile struct {
	Name   string
	Device Device
	Custom bool
}

// BuiltinReadinessProfileNames lists the canonical built-in profile names in
// default evaluation order.
var BuiltinReadinessProfileNames = []string{
	"web-sdr",
	"tv-4k-hdr",
	"home-theater-earc",
}

// BuiltinReadinessProfiles returns the canonical built-in v1 Device profiles.
func BuiltinReadinessProfiles() []ReadinessProfile {
	return []ReadinessProfile{
		{Name: "web-sdr", Device: webSDRDevice()},
		{Name: "tv-4k-hdr", Device: tv4KHDRDevice()},
		{Name: "home-theater-earc", Device: homeTheaterEARCDevice()},
	}
}

// ResolveReadinessProfiles selects built-in profiles by name and appends any
// custom profiles loaded from --device files. Unknown built-in names return an
// error naming the valid options.
func ResolveReadinessProfiles(names []string, custom []ReadinessProfile) ([]ReadinessProfile, error) {
	builtins := BuiltinReadinessProfiles()
	byName := make(map[string]ReadinessProfile, len(builtins))
	for _, p := range builtins {
		byName[p.Name] = p
	}
	var out []ReadinessProfile
	seen := map[string]bool{}
	for _, raw := range names {
		name := strings.TrimSpace(strings.ToLower(raw))
		if name == "" {
			continue
		}
		p, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("unknown profile %q (valid built-in profiles: %s)", raw, strings.Join(BuiltinReadinessProfileNames, ", "))
		}
		if seen[p.Name] {
			continue
		}
		seen[p.Name] = true
		out = append(out, p)
	}
	for _, c := range custom {
		if c.Name == "" || seen[c.Name] {
			continue
		}
		seen[c.Name] = true
		c.Custom = true
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no profiles selected (specify --profile or --device)")
	}
	return out, nil
}

func webSDRDevice() Device {
	video := []VideoCapability{{
		Codec:        "h264",
		Profiles:     []string{"constrained-baseline", "baseline", "main", "high"},
		MaxLevel:     51,
		MaxWidth:     1920,
		MaxHeight:    1080,
		MaxFrameRate: 60,
		Ranges:       []string{"sdr"},
	}}
	audio := []AudioCapability{
		{Codec: "aac", MaxChannels: 2},
		{Codec: "opus", MaxChannels: 2},
	}
	return Device{
		Delivery: []string{"file", "hls"},
		File: FileCapability{
			Containers:   []string{"mp4", "webm"},
			ChoosesAudio: true,
		},
		Video: video,
		Audio: audio,
		HLS: &HLSCapability{
			Video:         slices.Clone(video),
			Audio:         slices.Clone(audio),
			SeparateAudio: true,
		},
		Subtitles: LinkedSubtitles{
			ExternalText:   []string{"webvtt"},
			ExternalBitmap: []string{bitmapCuesPNG},
		},
	}
}

func tv4KHDRVideo() []VideoCapability {
	return []VideoCapability{
		{
			Codec:        "h264",
			Profiles:     []string{"constrained-baseline", "baseline", "main", "high"},
			MaxLevel:     51,
			MaxWidth:     3840,
			MaxHeight:    2160,
			MaxFrameRate: 60,
			Ranges:       []string{"sdr"},
		},
		{
			Codec:               "hevc",
			Profiles:            []string{"main", "main-10"},
			MaxLevel:            153,
			MaxWidth:            3840,
			MaxHeight:           2160,
			MaxFrameRate:        60,
			Ranges:              []string{"sdr", "hdr10", "hdr10-plus", "hlg", "dolby-vision"},
			DolbyVisionProfiles: []int{5, 8, 10},
			DolbyVisionTransformations: []DolbyVisionTransformation{
				{
					From:              dvProfile76,
					To:                dvProfile81,
					EnhancementLayers: []string{"mel"},
					Containers:        []string{"mkv"},
				},
				{
					From:       dvProfile76,
					To:         dvTargetHDR10,
					Containers: []string{"mkv"},
				},
			},
		},
		{
			Codec:               "av1",
			Profiles:            []string{"main"},
			MaxLevel:            13,
			MaxWidth:            3840,
			MaxHeight:           2160,
			MaxFrameRate:        60,
			Ranges:              []string{"sdr", "hdr10", "hdr10-plus", "hlg", "dolby-vision"},
			DolbyVisionProfiles: []int{5, 8, 10},
		},
	}
}

func tv4KFileCapability() FileCapability {
	return FileCapability{
		Containers:   []string{"mkv", "mp4"},
		ChoosesAudio: true,
		SubtitlesByContainer: map[string][]string{
			"mkv": {"subrip", "ass", "ssa", "webvtt", "hdmv_pgs_subtitle", "dvd_subtitle", "dvb_subtitle"},
		},
	}
}

func tv4KHDRDevice() Device {
	video := tv4KHDRVideo()
	audio := []AudioCapability{
		{Codec: "aac", MaxChannels: 8},
		{Codec: "ac3", MaxChannels: 8},
		{Codec: "eac3", MaxChannels: 8},
	}
	return Device{
		Delivery: []string{"file", "hls"},
		File:     tv4KFileCapability(),
		Video:    video,
		Audio:    audio,
		HLS: &HLSCapability{
			Video:         slices.Clone(video),
			Audio:         slices.Clone(audio),
			SeparateAudio: true,
		},
		Subtitles: LinkedSubtitles{
			ExternalText:   []string{"webvtt"},
			ExternalBitmap: []string{bitmapCuesPNG},
		},
	}
}

func homeTheaterEARCDevice() Device {
	video := tv4KHDRVideo()
	return Device{
		Delivery: []string{"file", "hls"},
		File:     tv4KFileCapability(),
		Video:    video,
		Audio: []AudioCapability{
			{Codec: "aac", MaxChannels: 8},
			{Codec: "ac3", MaxChannels: 8},
			{Codec: "eac3", MaxChannels: 8},
			{Codec: "truehd", MaxChannels: 8},
			{Codec: "dts", MaxChannels: 8},
			{Codec: "flac", MaxChannels: 8},
			{Codec: "alac", MaxChannels: 8},
			{Codec: "pcm_s24le", MaxChannels: 8},
		},
		HLS: &HLSCapability{
			Video: slices.Clone(video),
			Audio: []AudioCapability{
				{Codec: "eac3", MaxChannels: 8},
				{Codec: "ac3", MaxChannels: 8},
				{Codec: "aac", MaxChannels: 8},
				{Codec: "flac", MaxChannels: 8},
				{Codec: "opus", MaxChannels: 8},
			},
			SeparateAudio: true,
		},
		Subtitles: LinkedSubtitles{
			ExternalText:   []string{"webvtt"},
			ExternalBitmap: []string{bitmapCuesPNG},
		},
	}
}

// declaresLosslessAudio reports whether device lists at least one lossless or
// bitstream codec that cannot be carried unchanged in fMP4 HLS.
func (device Device) declaresLosslessAudio() bool {
	return slices.ContainsFunc(device.Audio, func(a AudioCapability) bool {
		c := strings.ToLower(a.Codec)
		return c == "truehd" || c == "dts" || c == "flac" || c == "alac" || strings.HasPrefix(c, "pcm_")
	})
}
