package playback

import (
	"fmt"
	"math"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// A file's init data is held before its first picture. It is no wait a viewer
// sees while it takes no longer to arrive at the cap than one segment does.
func TestAFileStartsPromptlyWhileItsInitTakesNoMoreThanASegmentAtTheCap(t *testing.T) {
	for _, c := range []struct {
		name    string
		init    int64
		maximum int64
		want    bool
	}{
		{"as much as a segment of the cap", 2_000_000, 4_000_000, true},
		{"a byte more", 2_000_001, 4_000_000, false},
		{"no init data", 0, 4_000_000, true},
		{"a cap beyond what a request can ask for counts as the most it can", 1_073_741_823, math.MaxInt64, true},
		{"and no more than that", 1_073_741_824, math.MaxInt64, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := startsPromptly(media.Peak{InitBytes: c.init}, c.maximum); got != c.want {
				t.Errorf("a file with %d bytes of init under a cap of %d starts promptly = %v, want %v", c.init, c.maximum, got, c.want)
			}
		})
	}
}

// What a copy takes at its heaviest is its picture's peak and the sound it is
// sent with, and no more than the file took, whose peak has every track the
// copy sends. A Matroska file's Cue bound has the picture alone as the whole of
// the file, so a copied track is already in it.
func TestACopysRateIsWhatItsPictureAndItsSoundTake(t *testing.T) {
	copied := spec.Spec{AudioIndex: 1, AudioCopy: "eac3", AudioBitrate: 640_000}
	encoded := spec.Spec{AudioIndex: 1, AudioBitrate: 192_000}
	noRate := spec.Spec{AudioIndex: 1, AudioCopy: "eac3"}
	silent := spec.Spec{AudioIndex: -1, AudioBitrate: 192_000}
	exact := media.Peak{Bps: 12_000_000, VideoBps: 8_000_000, Exact: true}
	// The track's declared rate and the picture's heaviest 4 s together come to more than
	// the file's heaviest 4 s, where the track is lighter than it declares there.
	tight := media.Peak{Bps: 8_100_000, VideoBps: 8_000_000, Exact: true}
	bound := media.Peak{Bps: 12_000_000, VideoBps: 12_000_000}
	for _, c := range []struct {
		name string
		peak media.Peak
		made spec.Spec
		want int64
	}{
		{"exact, a copied track at its own rate", exact, copied, 8_640_000},
		{"exact, a converted track at what the encoder is asked for", exact, encoded, 8_192_000},
		{"exact, a copied track the file gives no rate for is in the peak that measured every track", exact, noRate, 12_000_000},
		{"exact, a copied track adds no more than the file's own peak has", tight, copied, 8_100_000},
		{"exact, a converted track is not in the file's peak", tight, encoded, 8_192_000},
		{"exact, no sound", exact, silent, 8_000_000},
		{"a bound, a copied track is in it already", bound, copied, 12_000_000},
		{"a bound, a converted track comes on top of it", bound, encoded, 12_192_000},
		{"a bound, no sound", bound, silent, 12_000_000},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := copyRate(c.peak, c.made); got != c.want {
				t.Errorf("rate = %d, want %d", got, c.want)
			}
		})
	}
}

// describe names each step of sound the way a viewer's device would take it.
func describe(steps []soundChoice) []string {
	var named []string
	for _, step := range steps {
		switch {
		case step.track.ID == "":
			named = append(named, "silent")
		case step.copied:
			named = append(named, "as it is")
		default:
			named = append(named, fmt.Sprintf("%s %d at %d", step.encodeCodec, step.encodeChannels, step.encodeBitrate))
		}
	}
	return named
}

// A sound steps down to the smaller sounds its device plays over HLS, in
// order, and to nothing the device would not play.
func TestASoundStepsDownOnlyToWhatTheDevicePlays(t *testing.T) {
	surround := collection.Track{ID: "t.0", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}
	stereo := collection.Track{ID: "t.0", Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, Language: "eng", Default: true}
	for _, c := range []struct {
		name   string
		tracks []collection.Track
		device Device
		want   []string
	}{
		{"surround, a device that takes AAC in both sizes", []collection.Track{surround},
			soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 6}, AudioCapability{"aac", 2}),
			[]string{"as it is", "aac 6 at 384000", "aac 2 at 192000"}},
		{"surround, a device that takes stereo AAC only", []collection.Track{surround},
			soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 2}),
			[]string{"as it is", "aac 2 at 192000"}},
		{"surround, a device that takes no AAC", []collection.Track{surround},
			soundDevice(AudioCapability{"eac3", 6}),
			[]string{"as it is"}},
		{"stereo has no surround step", []collection.Track{stereo},
			soundDevice(AudioCapability{"aac", 6}, AudioCapability{"aac", 2}),
			[]string{"as it is", "aac 2 at 192000"}},
		{"a film without sound has nothing to step down", nil,
			soundDevice(AudioCapability{"aac", 2}),
			[]string{"silent"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			version, found, source := soundFixture(c.tracks...)
			natural := c.device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
			if got := describe(soundSteps(c.device, natural, natural)); !slices.Equal(got, c.want) {
				t.Errorf("steps = %v, want %v", got, c.want)
			}
		})
	}
}

// cutOf is the copy of the fixture's film, as copyOf would read it.
func cutOf(t *testing.T, source spec.Source) *copySource {
	t.Helper()
	layout, ok := spec.CopyLayout(source.Keyframes, source.VideoEnd-source.Keyframes[0])
	if !ok || !source.CanCopyPicture() {
		t.Fatal("the fixture's picture can't be copied")
	}
	return &copySource{source: source, keyframes: source.Keyframes, end: source.VideoEnd, layout: layout, shown: "sdr"}
}

// keptFixture is a 1080-line film with E-AC-3 5.1 at 640 kbit/s, on a device
// that takes E-AC-3 and AAC in both sizes, and its copy.
func keptFixture(t *testing.T) (Device, collection.Version, collection.Copy, *copySource) {
	t.Helper()
	surround := collection.Track{ID: "t.0", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}
	version, found, source := soundFixture(surround)
	found.Container = "mkv"
	source.Streams[0].Width, source.Streams[0].Height = 1920, 1080
	source.Streams[1].BitRate = 640_000
	device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 6}, AudioCapability{"aac", 2})
	device.File = FileCapability{Containers: []string{"mkv"}}
	return device, version, found, cutOf(t, source)
}

// A picture sent as it is keeps its place under a cap by what the sound gives
// up: the sound as it is, then AAC surround, then stereo AAC, the first that
// holds the picture and the sound under the cap with a quarter's headroom.
func TestAPictureIsKeptUnderACapByWhatTheSoundGivesUp(t *testing.T) {
	// The picture takes 8,000,000 at its heaviest. With the sound as it is
	// (640,000) the stream needs 10,800,000 to hold it, with AAC surround
	// (384,000) 10,480,000, and with stereo AAC (192,000) 10,240,000.
	peak := media.Peak{Bps: 8_700_000, VideoBps: 8_000_000, Exact: true}
	for _, c := range []struct {
		name     string
		maximum  int64
		want     string // "" when nothing holds.
		channels int
	}{
		{"the sound as it is", 10_800_000, "as-it-is", 6},
		{"a byte under what the sound as it is needs", 10_799_999, "converted", 6},
		{"AAC surround at its boundary", 10_480_000, "converted", 6},
		{"stereo AAC when surround doesn't hold", 10_479_999, "converted", 2},
		{"stereo AAC at its boundary", 10_240_000, "converted", 2},
		{"nothing when even stereo doesn't hold", 10_239_999, "", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			device, version, found, cut := keptFixture(t)
			ask := capAsk{maxBitrate: c.maximum, capWidth: 1280, peak: peak}
			kept, err := cut.under(device, version, found, trackPicks{}, ask)
			if err != nil {
				t.Fatal(err)
			}
			if c.want == "" {
				if kept != nil {
					t.Fatalf("the picture is kept with %+v under a cap of %d, want it re-encoded", kept.sound, c.maximum)
				}
				return
			}
			if kept == nil {
				t.Fatalf("the picture is not kept under a cap of %d, want it kept with the sound %s", c.maximum, c.want)
			}
			if kept.sound.Sent != c.want || kept.sound.Channels != c.channels || kept.reencoded {
				t.Errorf("sound = %+v reencoded = %v, want %s in %d channels with the picture kept", kept.sound, kept.reencoded, c.want, c.channels)
			}
			if contains(kept.why, "sound-not-played") {
				t.Errorf("why = %v: the device plays this sound, the cap is why it is converted", kept.why)
			}
		})
	}
}

// The cap is why a copy was made of a film the device plays as the file, and
// why a sound was converted; it is not why a copy was made of a film whose file
// the device can't play.
func TestACapIsWhyOnlyWhereItChangedWhatIsSent(t *testing.T) {
	peak := media.Peak{Bps: 8_700_000, VideoBps: 8_000_000, Exact: true}
	for _, c := range []struct {
		name      string
		maximum   int64
		playsFile bool
		want      bool
	}{
		{"the file would have played and its picture is copied instead", 10_800_000, true, true},
		{"the copy is what played without the cap", 10_800_000, false, false},
		{"the cap converted the sound of a copy that played anyway", 10_479_999, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			device, version, found, cut := keptFixture(t)
			kept, err := cut.under(device, version, found, trackPicks{}, capAsk{maxBitrate: c.maximum, capWidth: 1280, peak: peak, playsFile: c.playsFile})
			if err != nil || kept == nil {
				t.Fatalf("kept = %v, err = %v, want the picture kept", kept, err)
			}
			if got := contains(kept.why, "data-cap"); got != c.want {
				t.Errorf("why = %v, data-cap = %v, want %v", kept.why, got, c.want)
			}
		})
	}
}

// A Matroska file's Cue bound is no peak: a copy whose bound fits is kept with
// the sound it carries, as the bound already holds it.
func TestACueBoundHoldsACopiedSoundAlready(t *testing.T) {
	device, version, found, cut := keptFixture(t)
	bound := media.Peak{Bps: 9_000_000, VideoBps: 9_000_000}
	// 9,000,000 and a quarter's headroom is 11,250,000; counting the track
	// again on top of the bound would need 12,050,000.
	kept, err := cut.under(device, version, found, trackPicks{}, capAsk{maxBitrate: 11_250_000, capWidth: 1280, peak: bound})
	if err != nil || kept == nil || kept.sound.Sent != "as-it-is" {
		t.Fatalf("kept = %+v, err = %v, want the picture kept with its sound as it is", kept, err)
	}
}

// A copied track whose file gives no rate is in the peak that measured every
// track: what holds the peak holds the track, with no 6 Mbit/s counted for it
// that nothing measured.
func TestACopiedSoundOfNoKnownRateIsHeldByTheFilmsPeak(t *testing.T) {
	device, version, found, cut := keptFixture(t)
	cut.source.Streams[1].BitRate = 0
	peak := media.Peak{Bps: 400_000, VideoBps: 400_000}
	kept, err := cut.under(device, version, found, trackPicks{}, capAsk{maxBitrate: 1_500_000, capWidth: 426, peak: peak})
	if err != nil || kept == nil || kept.sound.Sent != "as-it-is" {
		t.Fatalf("kept = %+v, err = %v, want the picture kept with its sound as it is", kept, err)
	}
	// (426x240x6 + 400,000) and a quarter's headroom is 1,266,800: the smallest box holds the fallback.
	if kept.fallback == nil || kept.fallback.VideoBitrate > 426*240*6 {
		t.Errorf("fallback = %+v, want one held to the smallest box's ceiling", kept.fallback)
	}
}

// A copy that falls back to an encode where its index proves wrong is held to
// the ceiling of the box the cap gives, not to the box of the film, and an
// encode held lower is another spec than the one made without a cap, so a
// viewer under a cap is never sent segments made with none.
func TestAKeptCopysFallbackIsHeldToTheCapsBox(t *testing.T) {
	peak := media.Peak{Bps: 8_700_000, VideoBps: 8_000_000, Exact: true}
	for _, c := range []struct {
		name           string
		maximum        int64
		want           int64
		sameAsUncapped bool
	}{
		{"a cap that gives the film's own box leaves it", 20_000_000, 1920 * 1080 * 6, true},
		{"a cap that gives 720 lines holds it to that box's ceiling", 10_300_000, 1280 * 720 * 6, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			device, version, found, cut := keptFixture(t)
			kept, err := cut.under(device, version, found, trackPicks{}, capAsk{maxBitrate: c.maximum, capWidth: 1280, peak: peak})
			if err != nil || kept == nil || kept.fallback == nil {
				t.Fatalf("kept = %+v, err = %v, want the picture kept with a fallback", kept, err)
			}
			if kept.fallback.VideoBitrate != c.want {
				t.Errorf("fallback video bitrate = %d, want %d", kept.fallback.VideoBitrate, c.want)
			}
			uncapped, err := cut.conversion(device, version, found, device.soundToSend(version, found, trackPicks{}, cut.source.DefaultAudio(), 0), 0)
			if err != nil || uncapped.fallback == nil {
				t.Fatalf("uncapped = %+v, err = %v, want the copy with a fallback", uncapped, err)
			}
			if same := kept.fallback.Hash() == uncapped.fallback.Hash(); same != c.sameAsUncapped {
				t.Errorf("the fallback is the spec of the one made without a cap: %t, want %t", same, c.sameAsUncapped)
			}
		})
	}
}

// An AV1 copy's fallback is an encode with no rate ceiling, so no cap is held
// by it: such a copy is never kept under one.
func TestAnAV1CopyIsNotKeptUnderACap(t *testing.T) {
	device, version, found, cut := keptFixture(t)
	peak := media.Peak{Bps: 1_000_000, VideoBps: 800_000, Exact: true}
	ask := capAsk{maxBitrate: 20_000_000, capWidth: 1280, peak: peak}
	if kept, err := cut.under(device, version, found, trackPicks{}, ask); err != nil || kept == nil {
		t.Fatalf("the H.264 control is not kept: %+v, %v", kept, err)
	}
	cut.source.Streams[0].Codec = "av1"
	if kept, err := cut.under(device, version, found, trackPicks{}, ask); err != nil || kept != nil {
		t.Errorf("an AV1 copy is kept: %+v, %v", kept, err)
	}
}

// What the viewer picked is what is sent: a cap converts the sound of the
// track picked and substitutes no other.
func TestACapSubstitutesNoTrackForOnePicked(t *testing.T) {
	picked := collection.Track{ID: "t.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	other := collection.Track{ID: "t.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(picked, other)
	found.Container = "mkv"
	device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 2})
	cut := cutOf(t, source)
	peak := media.Peak{Bps: 1_000_000, VideoBps: 800_000, Exact: true}
	pick := trackPicks{audio: picked, audioIndex: 1}
	kept, err := cut.under(device, version, found, pick, capAsk{maxBitrate: 20_000_000, capWidth: 1280, peak: peak})
	if err != nil || kept == nil {
		t.Fatalf("kept = %+v, err = %v, want the picture kept", kept, err)
	}
	if kept.soundID != picked.ID || kept.made.AudioIndex != 1 {
		t.Errorf("the sound sent is %q from stream %d, want the picked %q from stream 1", kept.soundID, kept.made.AudioIndex, picked.ID)
	}
}

// A sound the cap converts is the default's, as is any sound encoded anyway. The
// same-language track a Play without a cap sends in the default's place is sent
// as it is where that holds the cap, and is not the one converted when it does
// not: that would send the wrong track, from the film's other sound, and leave
// out what the viewer is told of the default's.
func TestACapConvertsTheDefaultAndNotTheTrackSentInItsPlace(t *testing.T) {
	trueHD := collection.Track{ID: "t.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	flac := collection.Track{ID: "t.0", Kind: "audio", Codec: "flac", Channels: 2, Language: "eng", Default: true}
	eac3 := collection.Track{ID: "t.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	ac3 := collection.Track{ID: "t.2", Kind: "audio", Codec: "ac3", Channels: 6, Language: "eng"}
	// The picture takes 8,000,000 at its heaviest and the tracks sent in the
	// default's place 640,000: as they are they need a cap of 10,800,000, as AAC
	// surround 10,480,000, as stereo AAC 10,240,000.
	peak := media.Peak{Bps: 8_700_000, VideoBps: 8_000_000, Exact: true}
	for _, c := range []struct {
		name    string
		tracks  []collection.Track
		silent  []string // The tracks the app reported with sound-did-not-start.
		maximum int64
		want    SoundSent
		wantID  string
		wantAt  int // The stream sent.
		wantWhy []string
	}{
		{"the track sent in its place, as it is, where that holds the cap", []collection.Track{trueHD, eac3}, nil, 10_800_000,
			SoundSent{Sent: "as-it-is", Codec: "eac3", Channels: 6, FilmCodec: "eac3", FilmChannels: 6}, "t.1", 2, []string{}},
		{"a surround default converted to AAC surround", []collection.Track{trueHD, eac3}, nil, 10_480_000,
			SoundSent{Sent: "converted", Codec: "aac", Channels: 6, FilmCodec: "truehd", FilmChannels: 8}, "t.0", 1,
			[]string{"data-cap", "sound-not-played", "fewer-channels"}},
		{"a stereo default converted to stereo AAC, not the surround track to surround", []collection.Track{flac, eac3}, nil, 10_480_000,
			SoundSent{Sent: "converted", Codec: "aac", Channels: 2, FilmCodec: "flac", FilmChannels: 2}, "t.0", 1,
			[]string{"data-cap", "sound-not-played"}},
		{"a track the app reported silent is still why", []collection.Track{trueHD, eac3, ac3}, []string{"t.1"}, 10_480_000,
			SoundSent{Sent: "converted", Codec: "aac", Channels: 6, FilmCodec: "truehd", FilmChannels: 8}, "t.0", 1,
			[]string{"data-cap", "sound-did-not-start", "sound-not-played", "fewer-channels"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			version, found, source := soundFixture(c.tracks...)
			found.Container = "mkv"
			source.Streams[0].Width, source.Streams[0].Height = 1920, 1080
			for at := 1; at < len(source.Streams); at++ {
				source.Streams[at].BitRate = 640_000
			}
			device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"ac3", 6}, AudioCapability{"aac", 6}, AudioCapability{"aac", 2})
			device.File = FileCapability{Containers: []string{"mkv"}}
			for _, id := range c.silent {
				device.CannotPlay = append(device.CannotPlay, CannotPlay{VersionID: version.ID, TrackID: &id, Reason: soundDidNotStart})
			}
			kept, err := cutOf(t, source).under(device, version, found, trackPicks{}, capAsk{maxBitrate: c.maximum, capWidth: 1280, peak: peak})
			if err != nil || kept == nil {
				t.Fatalf("kept = %+v, err = %v, want the picture kept", kept, err)
			}
			if kept.soundID != c.wantID || kept.made.AudioIndex != c.wantAt {
				t.Errorf("the sound sent is %q from stream %d, want %q from stream %d", kept.soundID, kept.made.AudioIndex, c.wantID, c.wantAt)
			}
			if kept.sound != c.want {
				t.Errorf("sound = %+v, want %+v", kept.sound, c.want)
			}
			if !slices.Equal(kept.why, c.wantWhy) {
				t.Errorf("why = %v, want %v", kept.why, c.wantWhy)
			}
		})
	}
}

// A Play under a cap is counted as what it delivered: the file, a copy of the
// picture, a prepared rendition, or a re-encode with the reason the film's own
// picture was not sent.
func TestACappedPlaysResultNamesWhatWasDelivered(t *testing.T) {
	for _, c := range []struct {
		name   string
		chosen candidate
		want   string
	}{
		{"the file", candidate{}, "file"},
		{"a copy of the picture", candidate{conversion: &conversion{}}, "copy"},
		{"a prepared rendition", candidate{conversion: &conversion{reencoded: true, prepared: true}, capReason: capOverCap}, "prepared"},
		{"a re-encode of a film over the cap", candidate{conversion: &conversion{reencoded: true}, capReason: capOverCap}, capOverCap},
		{"a re-encode of a film not measured", candidate{conversion: &conversion{reencoded: true}, capReason: capUnmeasured}, capUnmeasured},
		{"a re-encode of a film being counted", candidate{conversion: &conversion{reencoded: true}, capReason: capCounting}, capCounting},
		{"a re-encode of a film with no copy to keep", candidate{conversion: &conversion{reencoded: true}, capReason: capNoCopy}, capNoCopy},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := cappedResult(c.chosen); got != c.want {
				t.Errorf("result = %q, want %q", got, c.want)
			}
		})
	}
}

// Only a Play that left its delivery to the server is counted under a cap: one
// that chose a rendition did not.
func TestAPlayIsCountedUnderACapOnlyWhereTheServerChoseItsDelivery(t *testing.T) {
	rendition := "original"
	for _, c := range []struct {
		name    string
		request Request
		counted float64
	}{
		{"no cap", Request{}, 0},
		{"a cap", Request{MaxBitrate: 2_000_000}, 1},
		{"a cap and a rendition", Request{MaxBitrate: 2_000_000, RenditionID: &rendition}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := counterValue(t, playCapped.WithLabelValues("file"))
			countCappedPlay(c.request, candidate{})
			if got := counterValue(t, playCapped.WithLabelValues("file")) - before; got != c.counted {
				t.Errorf("counted %v Plays, want %v", got, c.counted)
			}
		})
	}
}
