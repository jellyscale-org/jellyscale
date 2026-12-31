package playback

import (
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

func dv7LayerPicture(layer string) media.Picture {
	return media.Picture{
		Codec: "hevc", Profile: "Main 10", Level: 153, Width: 3840, Height: 2160,
		FrameRate: 23.976, BitDepth: 10, Transfer: spec.PQ,
		DolbyVision: &media.DolbyVision{
			Profile: 7, Level: 6, Compatibility: 6,
			EnhancementLayer: layer,
		},
	}
}

func dv7VersionWithAudio(id, codec, profile string, channels int) collection.Version {
	return collection.Version{
		ID:       id,
		State:    "read",
		LengthMs: ptrMs(2_000),
		Tracks: []collection.Track{
			{ID: id + ".0", Kind: "audio", Codec: codec, Profile: profile, Channels: channels, Default: true},
		},
	}
}

func octaveAndroidDV7Device(transforms ...DolbyVisionTransformation) Device {
	return Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mkv", "mp4"}, ChoosesAudio: true},
		Video: []VideoCapability{{
			Codec: "hevc", Profiles: []string{"main", "main-10"}, MaxLevel: 153,
			MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Interlaced: false,
			Ranges:                     []string{"sdr", "hdr10", "dolby-vision"},
			DolbyVisionProfiles:        []int{5, 8},
			DolbyVisionTransformations: transforms,
		}},
		Audio: []AudioCapability{
			{Codec: "truehd", MaxChannels: 8},
			{Codec: "dts", MaxChannels: 8},
			{Codec: "eac3", MaxChannels: 8},
			{Codec: "aac", MaxChannels: 2},
		},
		// Octave Android may declare nothing in device.hls.audio; Direct Play
		// reads only device.audio and must still preserve lossless audio.
		HLS: &HLSCapability{Audio: []AudioCapability{}},
	}
}

func defaultDV7Transforms() []DolbyVisionTransformation {
	return []DolbyVisionTransformation{
		{From: "7.6", To: "8.1", EnhancementLayers: []string{"mel"}, Containers: []string{"mkv"}},
		{From: "7.6", To: "hdr10", Containers: []string{"mkv"}},
	}
}

func TestProfile7FidelityOrderedRouting(t *testing.T) {
	t.Run("native Profile 7 takes priority over declared transforms even in later video entry", func(t *testing.T) {
		device := octaveAndroidDV7Device(defaultDV7Transforms()...)
		device.Video = append(device.Video, VideoCapability{
			Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153,
			MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60,
			Ranges: []string{"dolby-vision"}, DolbyVisionProfiles: []int{7},
		})
		pic := dv7LayerPicture(media.DolbyVisionMEL)
		version := dv7VersionWithAudio("v1", "truehd", "Dolby Atmos", 8)
		found := presentCopyIn("v1", "mkv", &pic)

		chosen := assess(Request{TitleID: "t1", Device: device}, version, []collection.Copy{found})
		if chosen.refusal != "" {
			t.Fatalf("assess refused native P7: %s", chosen.refusal)
		}
		started := answer(Request{TitleID: "t1", Device: device}, chosen, nil, 0)
		if started.Delivery != "file" || started.Picture.Shown != "dolby-vision" || started.Picture.HDR != "dolby-vision" {
			t.Fatalf("got delivery=%q hdr=%q shown=%q, want file dolby-vision dolby-vision",
				started.Delivery, started.Picture.HDR, started.Picture.Shown)
		}
		if started.Picture.RangePreservation != "full-preservation" {
			t.Errorf("rangePreservation = %q, want full-preservation", started.Picture.RangePreservation)
		}
		if started.Picture.SourceProfile != "7.6" || started.Picture.DeliveredProfile != "7.6" ||
			started.Picture.EnhancementLayer != "mel" || started.Picture.Transform != "" {
			t.Errorf("unexpected DV metadata: %+v", started.Picture)
		}
	})

	t.Run("Profile 8 plus HDR10 never infers native Profile 7.6", func(t *testing.T) {
		device := octaveAndroidDV7Device() // No transforms, only DV [5, 8] + HDR10.
		pic := dv7LayerPicture(media.DolbyVisionMEL)
		version := dv7VersionWithAudio("v1", "truehd", "Dolby Atmos", 8)
		found := presentCopyIn("v1", "mkv", &pic)

		if _, transform, why := device.fileFactTransform(version, found, collection.Track{}); why == "" {
			t.Fatalf("Profile 8 + HDR10 unexpectedly allowed Direct Play (transform=%q)", transform)
		}
		renditions := renditionsFor(device, version, found)
		if len(renditions) == 0 || renditions[0].Delivery != "hls" {
			t.Fatalf("renditions = %+v, want stripped HLS copy first", renditions)
		}
		if renditions[0].Picture.RangePreservation != "base-layer-preservation" ||
			renditions[0].Picture.SourceProfile != "7.6" ||
			renditions[0].Picture.DeliveredProfile != "hdr10" ||
			renditions[0].Picture.Transform != "" {
			t.Errorf("unexpected stripped HLS rendition picture: %+v", renditions[0].Picture)
		}
	})

	for _, tc := range []struct {
		name              string
		layer             string
		container         string
		audioCodec        string
		audioProfile      string
		audioChannels     int
		transforms        []DolbyVisionTransformation
		failed            []FailedTransformation
		wantDelivery      string
		wantHDR           string
		wantShown         string
		wantPreservation  string
		wantSourceProfile string
		wantLayer         string
		wantDelivered     string
		wantTransform     string
	}{
		{
			name:  "MEL chooses client-side 7.6 -> 8.1 Direct Play with TrueHD Atmos",
			layer: media.DolbyVisionMEL, container: "mkv",
			audioCodec: "truehd", audioProfile: "Dolby Atmos", audioChannels: 8,
			transforms:        defaultDV7Transforms(),
			wantDelivery:      "file",
			wantHDR:           "dolby-vision",
			wantShown:         "dolby-vision",
			wantPreservation:  "dynamic-metadata-preservation",
			wantSourceProfile: "7.6",
			wantLayer:         "mel",
			wantDelivered:     "8.1",
			wantTransform:     "7.6->8.1",
		},
		{
			name:  "unknown chooses client-side 7.6 -> 8.1 Direct Play marked unknown with DTS-HD MA",
			layer: media.DolbyVisionUnknown, container: "mkv",
			audioCodec: "dts", audioProfile: "DTS-HD MA", audioChannels: 8,
			transforms:        defaultDV7Transforms(),
			wantDelivery:      "file",
			wantHDR:           "dolby-vision",
			wantShown:         "dolby-vision",
			wantPreservation:  "dynamic-metadata-preservation",
			wantSourceProfile: "7.6",
			wantLayer:         "unknown",
			wantDelivered:     "8.1",
			wantTransform:     "7.6->8.1",
		},
		{
			name:  "empty pre-upgrade enhancementLayer normalizes to unknown and offers 7.6 -> 8.1",
			layer: "", container: "mkv",
			audioCodec: "truehd", audioProfile: "Dolby Atmos", audioChannels: 8,
			transforms:        defaultDV7Transforms(),
			wantDelivery:      "file",
			wantHDR:           "dolby-vision",
			wantShown:         "dolby-vision",
			wantPreservation:  "dynamic-metadata-preservation",
			wantSourceProfile: "7.6",
			wantLayer:         "unknown",
			wantDelivered:     "8.1",
			wantTransform:     "7.6->8.1",
		},
		{
			name:  "FEL skips MEL-only 8.1 and selects client-side 7.6 -> hdr10 Direct Play",
			layer: media.DolbyVisionFEL, container: "mkv",
			audioCodec: "truehd", audioProfile: "Dolby Atmos", audioChannels: 8,
			transforms:        defaultDV7Transforms(),
			wantDelivery:      "file",
			wantHDR:           "dolby-vision",
			wantShown:         "hdr10",
			wantPreservation:  "base-layer-preservation",
			wantSourceProfile: "7.6",
			wantLayer:         "fel",
			wantDelivered:     "hdr10",
			wantTransform:     "7.6->hdr10",
		},
		{
			name:  "FEL still skips 8.1 even if client advertises fel in enhancementLayers",
			layer: media.DolbyVisionFEL, container: "mkv",
			audioCodec: "truehd", audioProfile: "Dolby Atmos", audioChannels: 8,
			transforms: []DolbyVisionTransformation{
				{From: "7.6", To: "8.1", EnhancementLayers: []string{"mel", "fel"}, Containers: []string{"mkv"}},
				{From: "7.6", To: "hdr10", Containers: []string{"mkv"}},
			},
			wantDelivery:      "file",
			wantHDR:           "dolby-vision",
			wantShown:         "hdr10",
			wantPreservation:  "base-layer-preservation",
			wantSourceProfile: "7.6",
			wantLayer:         "fel",
			wantDelivered:     "hdr10",
			wantTransform:     "7.6->hdr10",
		},
		{
			name:  "failed 7.6 -> 8.1 transform falls back cleanly to 7.6 -> hdr10 Direct Play",
			layer: media.DolbyVisionMEL, container: "mkv",
			audioCodec: "truehd", audioProfile: "Dolby Atmos", audioChannels: 8,
			transforms: defaultDV7Transforms(),
			failed: []FailedTransformation{
				{VersionID: "v1", From: "7.6", To: "8.1", Reason: "fel-detected"},
			},
			wantDelivery:      "file",
			wantHDR:           "dolby-vision",
			wantShown:         "hdr10",
			wantPreservation:  "base-layer-preservation",
			wantSourceProfile: "7.6",
			wantLayer:         "mel",
			wantDelivered:     "hdr10",
			wantTransform:     "7.6->hdr10",
		},
		{
			name:  "transform failure on another version does not exclude this version",
			layer: media.DolbyVisionMEL, container: "mkv",
			audioCodec: "truehd", audioProfile: "Dolby Atmos", audioChannels: 8,
			transforms: defaultDV7Transforms(),
			failed: []FailedTransformation{
				{VersionID: "other-version", From: "7.6", To: "8.1", Reason: "transform-failed"},
			},
			wantDelivery:      "file",
			wantHDR:           "dolby-vision",
			wantShown:         "dolby-vision",
			wantPreservation:  "dynamic-metadata-preservation",
			wantSourceProfile: "7.6",
			wantLayer:         "mel",
			wantDelivered:     "8.1",
			wantTransform:     "7.6->8.1",
		},
		{
			name:  "both transforms failed falls through to stripped HLS copy",
			layer: media.DolbyVisionMEL, container: "mkv",
			audioCodec: "truehd", audioProfile: "Dolby Atmos", audioChannels: 8,
			transforms: defaultDV7Transforms(),
			failed: []FailedTransformation{
				{VersionID: "v1", From: "7.6", To: "8.1", Reason: "transform-failed"},
				{VersionID: "v1", From: "7.6", To: "hdr10", Reason: "hdr10-failed"},
			},
			wantDelivery:      "hls",
			wantHDR:           "hdr10",
			wantShown:         "hdr10",
			wantPreservation:  "base-layer-preservation",
			wantSourceProfile: "7.6",
			wantLayer:         "mel",
			wantDelivered:     "hdr10",
			wantTransform:     "",
		},
		{
			name:  "container mismatch MP4 does not select MKV-only transform",
			layer: media.DolbyVisionMEL, container: "mp4",
			audioCodec: "truehd", audioProfile: "Dolby Atmos", audioChannels: 8,
			transforms:        defaultDV7Transforms(),
			wantDelivery:      "hls",
			wantHDR:           "hdr10",
			wantShown:         "hdr10",
			wantPreservation:  "base-layer-preservation",
			wantSourceProfile: "7.6",
			wantLayer:         "mel",
			wantDelivered:     "hdr10",
			wantTransform:     "",
		},
		{
			name:  "MP4 selects 7.6 -> 8.1 when MP4 is explicitly declared",
			layer: media.DolbyVisionMEL, container: "mp4",
			audioCodec: "aac", audioProfile: "", audioChannels: 2,
			transforms: []DolbyVisionTransformation{
				{From: "7.6", To: "8.1", EnhancementLayers: []string{"mel"}, Containers: []string{"mp4"}},
			},
			wantDelivery:      "file",
			wantHDR:           "dolby-vision",
			wantShown:         "dolby-vision",
			wantPreservation:  "dynamic-metadata-preservation",
			wantSourceProfile: "7.6",
			wantLayer:         "mel",
			wantDelivered:     "8.1",
			wantTransform:     "7.6->8.1",
		},
		{
			name:  "7.6 -> 8.1 without mel in enhancementLayers does not match",
			layer: media.DolbyVisionMEL, container: "mkv",
			audioCodec: "truehd", audioProfile: "Dolby Atmos", audioChannels: 8,
			transforms: []DolbyVisionTransformation{
				{From: "7.6", To: "8.1", Containers: []string{"mkv"}},
			},
			wantDelivery:      "hls",
			wantHDR:           "hdr10",
			wantShown:         "hdr10",
			wantPreservation:  "base-layer-preservation",
			wantSourceProfile: "7.6",
			wantLayer:         "mel",
			wantDelivered:     "hdr10",
			wantTransform:     "",
		},
		{
			name:  "7.6 -> hdr10 restricted to mel does not match fel",
			layer: media.DolbyVisionFEL, container: "mkv",
			audioCodec: "truehd", audioProfile: "Dolby Atmos", audioChannels: 8,
			transforms: []DolbyVisionTransformation{
				{From: "7.6", To: "hdr10", EnhancementLayers: []string{"mel"}, Containers: []string{"mkv"}},
			},
			wantDelivery:      "hls",
			wantHDR:           "hdr10",
			wantShown:         "hdr10",
			wantPreservation:  "base-layer-preservation",
			wantSourceProfile: "7.6",
			wantLayer:         "fel",
			wantDelivered:     "hdr10",
			wantTransform:     "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			device := octaveAndroidDV7Device(tc.transforms...)
			device.FailedTransformations = tc.failed
			pic := dv7LayerPicture(tc.layer)
			version := dv7VersionWithAudio("v1", tc.audioCodec, tc.audioProfile, tc.audioChannels)
			found := presentCopyIn("v1", tc.container, &pic)

			if device.cannot("v1", "") || device.failedOnReencode("v1") {
				t.Fatalf("failedTransformations leaked into cannotPlay checks")
			}

			renditions := renditionsFor(device, version, found)
			if len(renditions) == 0 {
				t.Fatalf("renditionsFor returned no renditions")
			}
			got := renditions[0]
			if got.ID != originalRenditionID || got.Delivery != tc.wantDelivery {
				t.Fatalf("rendition = {id:%q delivery:%q}, want {id:%q delivery:%q}",
					got.ID, got.Delivery, originalRenditionID, tc.wantDelivery)
			}
			if got.Picture.HDR != tc.wantHDR || got.Picture.Shown != tc.wantShown {
				t.Errorf("hdr/shown = %q/%q, want %q/%q", got.Picture.HDR, got.Picture.Shown, tc.wantHDR, tc.wantShown)
			}
			if got.Picture.RangePreservation != tc.wantPreservation {
				t.Errorf("rangePreservation = %q, want %q", got.Picture.RangePreservation, tc.wantPreservation)
			}
			if got.Picture.SourceProfile != tc.wantSourceProfile ||
				got.Picture.EnhancementLayer != tc.wantLayer ||
				got.Picture.DeliveredProfile != tc.wantDelivered ||
				got.Picture.Transform != tc.wantTransform {
				t.Errorf("DV fields = {source:%q layer:%q delivered:%q transform:%q}, want {%q %q %q %q}",
					got.Picture.SourceProfile, got.Picture.EnhancementLayer, got.Picture.DeliveredProfile, got.Picture.Transform,
					tc.wantSourceProfile, tc.wantLayer, tc.wantDelivered, tc.wantTransform)
			}

			if tc.wantDelivery == "file" {
				chosen := assess(Request{TitleID: "t1", Device: device}, version, []collection.Copy{found})
				if chosen.refusal != "" {
					t.Fatalf("assess refused Direct Play: %s", chosen.refusal)
				}
				started := answer(Request{TitleID: "t1", Device: device}, chosen, nil, 0)
				if started.Delivery != "file" || started.Sound.Sent != "as-it-is" {
					t.Fatalf("started = {delivery:%q sound:%+v}, want file with untouched audio", started.Delivery, started.Sound)
				}
				if len(started.Audio) != 1 || started.Audio[0].Delivery != "in-file" {
					t.Errorf("audio = %+v, want single in-file untouched audio track", started.Audio)
				}
				how := HowOf(started)
				if how.Picture.RangePreservation != tc.wantPreservation ||
					how.Picture.SourceProfile != tc.wantSourceProfile ||
					how.Picture.EnhancementLayer != tc.wantLayer ||
					how.Picture.DeliveredProfile != tc.wantDelivered ||
					how.Picture.Transform != tc.wantTransform {
					t.Errorf("HowOf picture = %+v, want match with rendition %+v", how.Picture, got.Picture)
				}
				if started.Rendition.Picture != got.Picture {
					t.Errorf("started.Rendition.Picture = %+v, want %+v", started.Rendition.Picture, got.Picture)
				}
			}
		})
	}
}

func TestProfile7TransformRequiresTargetCapability(t *testing.T) {
	pic := dv7LayerPicture(media.DolbyVisionMEL)
	version := dv7VersionWithAudio("v1", "aac", "", 2)
	found := presentCopyIn("v1", "mkv", &pic)

	t.Run("7.6 -> 8.1 without profile 8 or dolby-vision range is rejected", func(t *testing.T) {
		noP8 := Device{
			Delivery: []string{"file"},
			File:     FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true},
			Video: []VideoCapability{{
				Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153,
				MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60,
				Ranges:              []string{"hdr10"},
				DolbyVisionProfiles: []int{},
				DolbyVisionTransformations: []DolbyVisionTransformation{
					{From: "7.6", To: "8.1", EnhancementLayers: []string{"mel"}, Containers: []string{"mkv"}},
				},
			}},
			Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		}
		if _, _, why := noP8.fileFactTransform(version, found, collection.Track{}); why == "" {
			t.Fatal("7.6 -> 8.1 allowed without dolby-vision range and profile 8")
		}
	})

	t.Run("7.6 -> hdr10 without hdr10 range is rejected", func(t *testing.T) {
		noHDR10 := Device{
			Delivery: []string{"file"},
			File:     FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true},
			Video: []VideoCapability{{
				Codec: "hevc", Profiles: []string{"main-10"}, MaxLevel: 153,
				MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60,
				Ranges: []string{"sdr"},
				DolbyVisionTransformations: []DolbyVisionTransformation{
					{From: "7.6", To: "hdr10", Containers: []string{"mkv"}},
				},
			}},
			Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}},
		}
		if _, _, why := noHDR10.fileFactTransform(version, found, collection.Track{}); why == "" {
			t.Fatal("7.6 -> hdr10 allowed without hdr10 range")
		}
	})
}

func TestRangePreservationForClientTransforms(t *testing.T) {
	pic := dv7LayerPicture(media.DolbyVisionMEL)
	if got := rangePreservationFor(pic, "dolby-vision", false, dvTransform76To81); got != "dynamic-metadata-preservation" {
		t.Errorf("7.6->8.1 = %q, want dynamic-metadata-preservation", got)
	}
	if got := rangePreservationFor(pic, "hdr10", false, dvTransform76HDR); got != "base-layer-preservation" {
		t.Errorf("7.6->hdr10 = %q, want base-layer-preservation", got)
	}
	if got := rangePreservationFor(pic, "dolby-vision", false, ""); got != "full-preservation" {
		t.Errorf("native 7.6 = %q, want full-preservation", got)
	}
	if got := rangePreservationFor(pic, "sdr", false, dvTransform76To81); got != "unknown" {
		t.Errorf("7.6->8.1 shown sdr = %q, want unknown", got)
	}
}
