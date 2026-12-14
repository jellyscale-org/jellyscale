package playback

import (
	"testing"

	"jellyscale/internal/collection"
)

// Converted sound is the first declared format that takes the source's
// channels, capped at six: E-AC-3, then AC-3, then AAC surround only when
// both the source and the declaration have six or more, else stereo AAC. A
// format the device did not declare, or declared with fewer channels than
// it would be encoded with, is never chosen.
func TestConvertedSoundFollowsTheDeclaredOrder(t *testing.T) {
	for _, c := range []struct {
		name     string
		declared []AudioCapability
		channels int
		codec    string
		out      int
		bitrate  int64
	}{
		{"eac3 declared", []AudioCapability{{"eac3", 6}, {"ac3", 6}, {"aac", 6}}, 6, "eac3", 6, 640_000},
		{"ac3 when eac3 undeclared", []AudioCapability{{"ac3", 6}, {"aac", 6}}, 6, "ac3", 6, 640_000},
		{"aac surround when only aac takes six", []AudioCapability{{"aac", 6}}, 6, "aac", 6, 384_000},
		{"stereo aac when aac takes only two", []AudioCapability{{"aac", 2}}, 6, "aac", 2, 192_000},
		{"stereo source keeps two in eac3", []AudioCapability{{"eac3", 6}, {"aac", 2}}, 2, "eac3", 2, 192_000},
		{"7.1 source downmixed to six in eac3", []AudioCapability{{"eac3", 8}, {"aac", 2}}, 8, "eac3", 6, 640_000},
		{"7.1 source downmixed to six in aac", []AudioCapability{{"aac", 8}}, 8, "aac", 6, 384_000},
		{"eac3 declared for two takes no six channel sound", []AudioCapability{{"eac3", 2}, {"aac", 2}}, 6, "aac", 2, 192_000},
		{"undeclared formats are not chosen", []AudioCapability{{"mp3", 2}, {"aac", 2}}, 6, "aac", 2, 192_000},
		{"no channels stated is stereo aac", []AudioCapability{{"eac3", 6}}, 0, "aac", 2, 192_000},
	} {
		t.Run(c.name, func(t *testing.T) {
			device := Device{Audio: c.declared}
			codec, channels, bitrate := device.convertedSound(collection.Track{Codec: "dts", Channels: c.channels})
			if codec != c.codec || channels != c.out || bitrate != c.bitrate {
				t.Errorf("converted sound is %s %d at %d, want %s %d at %d", codec, channels, bitrate, c.codec, c.out, c.bitrate)
			}
		})
	}
}

// Over HLS the declaration is the HLS list when the device gives one, as
// playsOverHLS reads it.
func TestConvertedSoundReadsTheHLSDeclaration(t *testing.T) {
	device := Device{
		Audio: []AudioCapability{{"aac", 2}},
		HLS:   &HLSCapability{Audio: []AudioCapability{{"eac3", 6}, {"aac", 2}}},
	}
	codec, channels, _ := device.convertedSound(collection.Track{Codec: "dts", Channels: 6})
	if codec != "eac3" || channels != 6 {
		t.Errorf("converted sound is %s %d, want eac3 6 from the HLS declaration", codec, channels)
	}
}
