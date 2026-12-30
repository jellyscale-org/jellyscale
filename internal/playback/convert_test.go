package playback

import (
	"strings"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

// A source with six or more channels gets the first declared surround
// format that takes six channels given its channel count: E-AC-3, then AC-3,
// then AAC surround. A source with fewer, a format the device did not
// declare, and one declared with fewer than six channels are never chosen
// for surround: the sound is stereo AAC, as converted sound always was.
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
		{"stereo source is stereo aac even when eac3 is declared", []AudioCapability{{"eac3", 6}, {"aac", 2}}, 2, "aac", 2, 192_000},
		{"mono source is stereo aac even when ac3 is declared", []AudioCapability{{"ac3", 6}}, 1, "aac", 2, 192_000},
		{"five channel source is stereo aac even when eac3 is declared", []AudioCapability{{"eac3", 6}, {"ac3", 6}, {"aac", 6}}, 5, "aac", 2, 192_000},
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

// soundFixture is a version, the copy it was read from and an engine source
// with one picture and one stream per track, in the same order. The default
// track is the first one, so its stream index is 1.
func soundFixture(tracks ...collection.Track) (collection.Version, collection.Copy, spec.Source) {
	version := collection.Version{ID: "11111111-2222-3333-4444-555555555555", State: "read", Tracks: tracks}
	found := collection.Copy{ID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", VersionID: version.ID}
	source := spec.Source{
		ID: "aaaabbbbccccddddeeeeeeeeeeee", Container: "mkv", Bitrate: 1_000_000, RunTimeTicks: 1_200_000,
		Keyframes: []int64{0, 400_000, 800_000}, VideoEnd: 1_200_000,
		Streams: []spec.Stream{{Index: 0, Type: "Video", Codec: "h264", Profile: "High", Level: 31,
			VideoRangeType: "SDR", Width: 320, Height: 180, AverageFrameRate: 24, BitRate: 500_000}},
	}
	for position, track := range tracks {
		found.Reading.Tracks = append(found.Reading.Tracks, media.Track{
			Index: position + 1, Kind: track.Kind, Codec: track.Codec, Profile: track.Profile, Channels: track.Channels,
			Language: track.Language, Default: track.Default,
		})
		source.Streams = append(source.Streams, spec.Stream{Index: position + 1, Type: "Audio", Codec: track.Codec,
			Profile: track.Profile, Channels: track.Channels, BitRate: 384_000, IsDefault: track.Default})
	}
	return version, found, source
}

func soundDevice(caps ...AudioCapability) Device {
	return Device{Delivery: []string{"file", "hls"}, HLS: &HLSCapability{Audio: caps}}
}

// copyParams and encodeParams are the two specs a conversion builds from its
// sound choice: the picture copied with the track, or the picture copied with
// the default encoded. The difference between their hashes is the output
// identity the playback stores.
func copyParams(choice soundChoice) spec.Params {
	params := spec.Params{SourceID: "aaaabbbbccccddddeeeeeeeeeeee", AudioIndex: choice.index, Copy: true,
		VideoBitrate: spec.Unlimited - choice.encodeBitrate, AudioBitrate: choice.encodeBitrate}
	if choice.copied {
		params.AudioCodecs, params.MaxAudioChannels = []string{choice.track.Codec}, choice.track.Channels
	}
	return params
}

// The acceptance case: a TrueHD 7.1 default with a same-language E-AC-3 5.1
// track on an E-AC-3 device is chosen and copied, its spec hashing apart from
// an encode of the default.
func TestNoPickCopiesAPlayableSameLanguageTrack(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	alt := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, alt)
	device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 2})

	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	if choice.track.ID != alt.ID || choice.index != 2 || !choice.copied {
		t.Fatalf("the chosen sound is %+v, want the E-AC-3 track copied from stream 2", choice)
	}

	made, err := spec.NewSpec(compact(version.ID), copyParams(choice), source)
	if err != nil {
		t.Fatal(err)
	}
	if made.AudioCopy != "eac3" || made.AudioIndex != 2 {
		t.Errorf("the spec copies %q from stream %d, want eac3 from 2", made.AudioCopy, made.AudioIndex)
	}
	encoded, err := spec.NewSpec(compact(version.ID), spec.Params{SourceID: "aaaabbbbccccddddeeeeeeeeeeee",
		AudioIndex: 1, Copy: true, VideoBitrate: spec.Unlimited - 640_000, AudioBitrate: 640_000}, source)
	if err != nil {
		t.Fatal(err)
	}
	encoded.AudioEncode, encoded.AudioEncodeChannels = "eac3", 6
	if made.Hash() == encoded.Hash() {
		t.Error("copying the chosen track has the same output identity as encoding the default")
	}
	inf := spec.StreamInf(made, source)
	if !strings.Contains(inf, `ec-3`) {
		t.Errorf("the variant %q does not name the copied eac3 track", inf)
	}
	if strings.Contains(inf, "EXT-X-MEDIA") || strings.Contains(inf, "LANGUAGE=") {
		t.Errorf("the variant %q has an audio rendition that could describe the default", inf)
	}
}

// A declared codec the engine cannot copy into fMP4 is not a candidate, even
// when it has more channels than a playable one.
func TestNoPickNeedsACopyableCodecNotJustADeclaredOne(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	dts := collection.Track{ID: "tl.1", Kind: "audio", Codec: "dts", Channels: 8, Language: "eng"}
	eac3 := collection.Track{ID: "tl.2", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, dts, eac3)
	device := soundDevice(AudioCapability{"dts", 8}, AudioCapability{"eac3", 6}, AudioCapability{"aac", 2})

	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	if choice.track.ID != eac3.ID || !choice.copied {
		t.Errorf("the chosen sound is %+v, want the copyable eac3 track, not the declared dts one", choice)
	}
}

// A codec the device declares still cannot be copied when its profile has no
// fMP4 name. The more-channel AAC Main track is skipped, so the copyable
// E-AC-3 5.1 track wins and is copied instead of sound being encoded.
func TestNoPickRejectsAnUncopyableAudioProfile(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	aac := collection.Track{ID: "tl.1", Kind: "audio", Codec: "aac", Channels: 8, Language: "eng"}
	eac3 := collection.Track{ID: "tl.2", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, aac, eac3)
	found.Reading.Tracks[1].Profile = "Main"
	source.Streams[2].Profile = "Main"
	device := soundDevice(AudioCapability{"aac", 8}, AudioCapability{"eac3", 6})

	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	if choice.track.ID != eac3.ID || !choice.copied {
		t.Fatalf("the chosen sound is %+v, want the copyable eac3 track, not the AAC Main one", choice)
	}
	made, err := spec.NewSpec(compact(version.ID), copyParams(choice), source)
	if err != nil {
		t.Fatal(err)
	}
	if made.AudioCopy != "eac3" {
		t.Errorf("the spec copies %q, want the eac3 track", made.AudioCopy)
	}
}

// A declared, playable codec over the engine's copy bitrate ceiling is no
// candidate: NewSpec would refuse the copy, so the E-AC-3 5.1 track wins.
func TestNoPickRejectsAnOverBitRateTrack(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	opus := collection.Track{ID: "tl.1", Kind: "audio", Codec: "opus", Channels: 8, Language: "eng"}
	eac3 := collection.Track{ID: "tl.2", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, opus, eac3)
	found.Reading.Tracks[1].BitRate = 20_000_000
	source.Streams[2].BitRate = 20_000_000
	device := soundDevice(AudioCapability{"opus", 8}, AudioCapability{"eac3", 6})

	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	if choice.track.ID != eac3.ID || !choice.copied {
		t.Fatalf("the chosen sound is %+v, want the copyable eac3 track, not the over-bit-rate opus one", choice)
	}
	made, err := spec.NewSpec(compact(version.ID), copyParams(choice), source)
	if err != nil {
		t.Fatal(err)
	}
	if made.AudioCopy != "eac3" {
		t.Errorf("the spec copies %q, want the eac3 track", made.AudioCopy)
	}
}

// When every other in-file track fails the copy gate, the default stays and
// is encoded, exactly as it was before the no-pick rule.
func TestNoPickEncodesWhenEveryCandidateIsRejected(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	aac := collection.Track{ID: "tl.1", Kind: "audio", Codec: "aac", Channels: 8, Language: "eng"}
	opus := collection.Track{ID: "tl.2", Kind: "audio", Codec: "opus", Channels: 8, Language: "eng"}
	version, found, source := soundFixture(def, aac, opus)
	found.Reading.Tracks[1].Profile = "Main"
	source.Streams[2].Profile = "Main"
	found.Reading.Tracks[2].BitRate = 20_000_000
	source.Streams[3].BitRate = 20_000_000
	device := soundDevice(AudioCapability{"aac", 8}, AudioCapability{"opus", 8})

	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	if choice.track.ID != def.ID || choice.copied || choice.encodeCodec != "aac" || choice.encodeChannels != 6 {
		t.Fatalf("the chosen sound is %+v, want the default encoded to six-channel aac", choice)
	}
	made, err := spec.NewSpec(compact(version.ID), copyParams(choice), source)
	if err != nil {
		t.Fatal(err)
	}
	if made.AudioCopy != "" {
		t.Errorf("the spec copies %q, want the default encoded", made.AudioCopy)
	}
}

// A playback whose sound is encoded anyway, as under a data cap, keeps the
// default: there is no copy to be had from substituting another track.
func TestDataCapDoesNotSubstituteTheTrack(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	alt := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, alt)
	device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 2})

	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 640)
	if choice.track.ID != def.ID || choice.index != 1 || choice.copied {
		t.Errorf("the chosen sound is %+v, want the default when the sound is encoded", choice)
	}
}

// A track named as commentary or audio description is not chosen silently
// even where the file gave no disposition flag.
func TestNoPickNeverChoosesATitledSpecialTrack(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	commentary := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Title: "Director commentary"}
	described := collection.Track{ID: "tl.2", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Title: "Audio-Description"}
	version, found, source := soundFixture(def, commentary, described)
	device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 2})

	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	if choice.track.ID != def.ID || choice.copied {
		t.Errorf("the chosen sound is %+v, want the default converted, not a titled special track", choice)
	}
}

// A copied chosen track is reported as sent as it is, even beside a picture
// that is converted or re-encoded.
func TestCopiedTrackIsReportedAsItIs(t *testing.T) {
	alt := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	sent := soundSentOf(alt, "eac3", "aac", convertedAudioChannels)
	if sent.Sent != "as-it-is" || sent.Codec != "eac3" || sent.Channels != 6 || sent.FilmCodec != "eac3" || sent.FilmChannels != 6 {
		t.Errorf("the sent sound is %+v, want the eac3 track as it is", sent)
	}
	encoded := soundSentOf(alt, "", "aac", convertedAudioChannels)
	if encoded.Sent != "converted" || encoded.Codec != "aac" || encoded.Channels != 2 || encoded.FilmCodec != "eac3" {
		t.Errorf("the encoded sound is %+v, want converted aac from the chosen track", encoded)
	}
}

// With no playable same-language track, the default is still converted, as it
// was before this rule.
func TestNoPickKeepsConvertingWhenNoSameLanguageTrackPlays(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	alt := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, alt)
	device := soundDevice(AudioCapability{"aac", 2})

	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	if choice.track.ID != def.ID || choice.copied || choice.encodeCodec != "aac" || choice.encodeChannels != 2 {
		t.Fatalf("the chosen sound is %+v, want the default converted to stereo aac", choice)
	}
	params := copyParams(choice)
	if len(params.AudioCodecs) != 0 {
		t.Errorf("the default is copied with %v, want it encoded", params.AudioCodecs)
	}
}

// Commentary and audio description are never chosen silently, even when they
// play as-is and are the default's language.
func TestNoPickNeverChoosesCommentaryOrAudioDescription(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	commentary := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Commentary: true}
	described := collection.Track{ID: "tl.2", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", AudioDescription: true}
	version, found, source := soundFixture(def, commentary, described)
	device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 2})

	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	if choice.track.ID != def.ID || choice.copied {
		t.Errorf("the chosen sound is %+v, want the default converted, not a special track", choice)
	}
}

// The language never changes without a pick.
func TestNoPickNeverChoosesAnotherLanguage(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	french := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "fre"}
	version, found, source := soundFixture(def, french)
	device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 2})

	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	if choice.track.ID != def.ID || choice.copied {
		t.Errorf("the chosen sound is %+v, want the English default converted", choice)
	}
}

// Among playable same-language tracks, more channels win, then the codec
// preference E-AC-3, AC-3, AAC.
func TestNoPickRanksByChannelsThenCodecPreference(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	ac3 := collection.Track{ID: "tl.1", Kind: "audio", Codec: "ac3", Channels: 6, Language: "eng"}
	eac3 := collection.Track{ID: "tl.2", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, ac3, eac3)
	device := soundDevice(AudioCapability{"eac3", 8}, AudioCapability{"ac3", 8}, AudioCapability{"aac", 2})

	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	if choice.track.ID != eac3.ID {
		t.Errorf("equal channel counts chose %s, want eac3 over ac3", choice.track.ID)
	}

	wide := collection.Track{ID: "tl.3", Kind: "audio", Codec: "ac3", Channels: 8, Language: "eng"}
	version, found, source = soundFixture(def, ac3, eac3, wide)
	choice = device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	if choice.track.ID != wide.ID {
		t.Errorf("more channels chose %s, want the 8 channel ac3 track", choice.track.ID)
	}
}

// An explicit pick always wins: it is sent even where a playable same-language
// track exists, and the no-pick search never runs for it.
func TestAnExplicitPickWinsOverTheNoPickChoice(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	alt := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	french := collection.Track{ID: "tl.2", Kind: "audio", Codec: "eac3", Channels: 6, Language: "fre"}
	version, found, source := soundFixture(def, alt, french)
	device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 2})

	picks := trackPicks{audio: french, audioIndex: 3}
	choice := device.soundToSend(version, found, picks, source.DefaultAudio(), 0)
	if choice.track.ID != french.ID || choice.index != 3 {
		t.Errorf("the chosen sound is %+v, want the explicit French pick from stream 3", choice)
	}
}

// The picture is re-encoded rather than copied, but the chosen track is still
// copied into that stream and still named by its own spec hash.
func TestReencodedPictureCopiesTheChosenTrack(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	alt := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, alt)
	device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 2})

	choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
	params := copyParams(choice)
	params.Copy = false
	params.VideoBitrate, params.AudioBitrate = spec.Unlimited-convertedAudioBitrate, convertedAudioBitrate
	made, err := spec.NewSpec(compact(version.ID), params, source)
	if err != nil {
		t.Fatal(err)
	}
	made = made.Framed(320, 180, 31, "h264")
	if made.AudioCopy != "eac3" || made.AudioIndex != 2 {
		t.Errorf("the re-encoded picture carries %q from stream %d, want the chosen eac3 from 2", made.AudioCopy, made.AudioIndex)
	}
	encoded, err := spec.NewSpec(compact(version.ID), spec.Params{SourceID: "aaaabbbbccccddddeeeeeeeeeeee",
		AudioIndex: 1, Copy: false, VideoBitrate: spec.Unlimited - convertedAudioBitrate, AudioBitrate: convertedAudioBitrate}, source)
	if err != nil {
		t.Fatal(err)
	}
	encoded = encoded.Framed(320, 180, 31, "h264")
	if made.Hash() == encoded.Hash() {
		t.Error("copying the chosen track under a re-encoded picture has the same output identity as encoding the default")
	}
}

// The answer names the sent track the same truthful way on both picture paths:
// in-file with its order when the file plays, as the one in-stream entry when
// it does not.
func TestAnswerNamesTheSentTrackOnBothPicturePaths(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true}
	alt := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version, found, _ := soundFixture(def, alt)
	found.Container, found.Reading.Picture = "mp4", &media.Picture{Codec: "h264", Width: 320, Height: 180}
	request := Request{Device: Device{Delivery: []string{"file", "hls"}, File: FileCapability{Containers: []string{"mp4"}},
		Video: []VideoCapability{{Codec: "h264", Ranges: []string{"sdr"}, MaxWidth: 320, MaxHeight: 180}},
		Audio: []AudioCapability{{Codec: "eac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}}}}

	direct := answer(request, candidate{version: version, copy: found, shown: "sdr"}, nil, 0)
	if direct.Delivery != "file" || direct.Audio[0].Delivery != "in-file" || direct.Audio[1].Delivery != "unavailable" {
		t.Errorf("the file answer is %+v with audio %+v, want the default in-file", direct.Delivery, direct.Audio)
	}

	converted := answer(request, candidate{version: version, copy: found, shown: "sdr",
		conversion: &conversion{sound: SoundSent{Sent: "as-it-is", Codec: "eac3", Channels: 6},
			soundID: alt.ID, why: []string{}}}, nil, 0)
	if converted.Delivery != "hls" || converted.Audio[0].Delivery != "unavailable" || converted.Audio[1].Delivery != "in-stream" {
		t.Errorf("the converted answer is %+v with audio %+v, want the chosen track in-stream", converted.Delivery, converted.Audio)
	}
}

// A file delivery keeps every in-file track in its file order, so the default
// that plays is named as sent and the others say why they are not.
func TestFileDeliveryNamesInFileTracksWithTheirOrder(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng", Default: true}
	other := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version := collection.Version{Tracks: []collection.Track{def, other}}
	device := Device{File: FileCapability{ChoosesAudio: false}, Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}}
	audio, _ := tracksSent(device, version, "", trackPicks{}, false)
	if len(audio) != 2 {
		t.Fatalf("audio delivery has %d entries, want 2", len(audio))
	}
	if audio[0].Delivery != "in-file" || audio[0].FileOrder == nil || *audio[0].FileOrder != 0 || audio[0].Reason != "" {
		t.Errorf("the default is %+v, want the first in-file track", audio[0])
	}
	if audio[1].Delivery != "unavailable" || audio[1].FileOrder == nil || *audio[1].FileOrder != 1 {
		t.Errorf("the other track is %+v, want the second in-file entry, unavailable", audio[1])
	}
}

// The Play answer's audio list names the sent track as the one in-stream
// entry; the other in-file tracks stay unavailable.
func TestTrackDeliveryNamesTheChosenTrack(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	alt := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version := collection.Version{Tracks: []collection.Track{def, alt}}
	audio, _ := tracksInStream(version, trackPicks{}, alt.ID)
	if len(audio) != 2 {
		t.Fatalf("audio delivery has %d entries, want 2", len(audio))
	}
	if audio[0].Delivery != "unavailable" || audio[0].Reason != "not-yet" {
		t.Errorf("the unsent track is %+v, want unavailable", audio[0])
	}
	if audio[1].Delivery != "in-stream" || audio[1].Reason != "" || audio[1].FileOrder != nil {
		t.Errorf("the sent track is %+v, want the one in-stream entry", audio[1])
	}
}

func androidTVDevice() Device {
	return Device{
		Delivery: []string{"file", "hls"},
		File:     FileCapability{Containers: []string{"mkv"}, ChoosesAudio: true},
		Video:    []VideoCapability{{Codec: "h264", Profiles: []string{"high"}, MaxLevel: 52, MaxWidth: 3840, MaxHeight: 2160, MaxFrameRate: 60, Ranges: []string{"sdr"}}},
		Audio: []AudioCapability{
			{Codec: "truehd", MaxChannels: 8},
			{Codec: "dts", MaxChannels: 8},
			{Codec: "eac3", MaxChannels: 6},
			{Codec: "ac3", MaxChannels: 6},
			{Codec: "aac", MaxChannels: 2},
		},
		HLS: &HLSCapability{Audio: nil},
	}
}

func TestCanCopyAudioOverHLS(t *testing.T) {
	device := androidTVDevice()
	for _, tc := range []struct {
		name   string
		device Device
		track  collection.Track
		stream spec.Stream
		want   bool
	}{
		{
			name:   "truehd declared with nil hls.audio is not copyable over HLS",
			device: device,
			track:  collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Profile: "Dolby TrueHD + Dolby Atmos", Channels: 8},
			stream: spec.Stream{Index: 1, Type: "Audio", Codec: "truehd", Profile: "Dolby TrueHD + Dolby Atmos", Channels: 8, BitRate: 3_500_000},
			want:   false,
		},
		{
			name:   "dts declared with nil hls.audio is not copyable over HLS",
			device: device,
			track:  collection.Track{ID: "tl.1", Kind: "audio", Codec: "dts", Profile: "DTS-HD MA", Channels: 8},
			stream: spec.Stream{Index: 2, Type: "Audio", Codec: "dts", Profile: "DTS-HD MA", Channels: 8, BitRate: 2_500_000},
			want:   false,
		},
		{
			name:   "eac3 atmos 5.1 is copyable over HLS",
			device: device,
			track:  collection.Track{ID: "tl.2", Kind: "audio", Codec: "eac3", Profile: "Dolby Digital Plus + Dolby Atmos", Channels: 6},
			stream: spec.Stream{Index: 3, Type: "Audio", Codec: "eac3", Profile: "Dolby Digital Plus + Dolby Atmos", Channels: 6, BitRate: 768_000},
			want:   true,
		},
		{
			name:   "eac3 atmos 5.1 is rejected when hls.audio explicitly excludes it",
			device: Device{Delivery: []string{"file", "hls"}, Audio: device.Audio, HLS: &HLSCapability{Audio: []AudioCapability{{"aac", 2}}}},
			track:  collection.Track{ID: "tl.2", Kind: "audio", Codec: "eac3", Profile: "Dolby Digital Plus + Dolby Atmos", Channels: 6},
			stream: spec.Stream{Index: 3, Type: "Audio", Codec: "eac3", Profile: "Dolby Digital Plus + Dolby Atmos", Channels: 6, BitRate: 768_000},
			want:   false,
		},
		{
			name:   "aac LC 2ch is copyable over HLS",
			device: device,
			track:  collection.Track{ID: "tl.3", Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2},
			stream: spec.Stream{Index: 4, Type: "Audio", Codec: "aac", Profile: "LC", Channels: 2, BitRate: 192_000},
			want:   true,
		},
		{
			name:   "aac without profile is not copyable over HLS",
			device: device,
			track:  collection.Track{ID: "tl.4", Kind: "audio", Codec: "aac", Channels: 2},
			stream: spec.Stream{Index: 5, Type: "Audio", Codec: "aac", Channels: 2, BitRate: 192_000},
			want:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.device.canCopyAudioOverHLS(tc.stream, tc.track); got != tc.want {
				t.Errorf("canCopyAudioOverHLS = %v, want %v", got, tc.want)
			}
			if got := canCopySeparateAudio(tc.device, tc.stream, tc.track, 0); got != tc.want {
				t.Errorf("canCopySeparateAudio(maxBitrate=0) = %v, want %v", got, tc.want)
			}
			if got := canCopySeparateAudio(tc.device, tc.stream, tc.track, 8_000_000); got {
				t.Errorf("canCopySeparateAudio(maxBitrate>0) = true, want false")
			}
		})
	}
}

func TestAndroidTVHLSFallbackCopiesEAC3AtmosOverTrueHD(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Profile: "Dolby TrueHD + Dolby Atmos", Channels: 8, Language: "eng", Default: true}
	plain := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	atmos := collection.Track{ID: "tl.2", Kind: "audio", Codec: "eac3", Profile: "Dolby Digital Plus + Dolby Atmos", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, plain, atmos)
	found.TrackList = "tl"
	device := androidTVDevice()

	t.Run("no pick copies E-AC-3 Atmos over TrueHD and plain E-AC-3", func(t *testing.T) {
		choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
		if choice.track.ID != atmos.ID || choice.index != 3 || !choice.copied {
			t.Fatalf("soundToSend = %+v, want E-AC-3 Atmos track %s copied from stream 3", choice, atmos.ID)
		}
		converted, err := cutOf(t, source).conversion(device, version, found, choice, 0)
		if err != nil {
			t.Fatal(err)
		}
		if converted.made.AudioCopy != "eac3" || converted.made.AudioIndex != 3 || converted.soundID != atmos.ID || converted.sound.Sent != "as-it-is" {
			t.Errorf("conversion = {audioCopy:%q audioIndex:%d soundID:%q sent:%+v}, want copied eac3 stream 3 (%s)",
				converted.made.AudioCopy, converted.made.AudioIndex, converted.soundID, converted.sound, atmos.ID)
		}
	})

	t.Run("language hint copies E-AC-3 Atmos over TrueHD and plain E-AC-3", func(t *testing.T) {
		atmosFirst := atmos
		atmosFirst.ID = "tl.1"
		plainSecond := plain
		plainSecond.ID = "tl.2"
		for _, tc := range []struct {
			name      string
			tracks    []collection.Track
			wantID    string
			wantIndex int
		}{
			{"plain before atmos", []collection.Track{def, plain, atmos}, "tl.2", 3},
			{"atmos before plain", []collection.Track{def, atmosFirst, plainSecond}, "tl.1", 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				v, f, s := soundFixture(tc.tracks...)
				f.TrackList = "tl"
				picked, ok := preferredConvertedAudio(device, v, f, "eng")
				if !ok || picked.ID != tc.wantID || picked.Codec != "eac3" || picked.Profile != atmos.Profile {
					t.Fatalf("preferredConvertedAudio = (%+v, %v), want E-AC-3 Atmos %q", picked, ok, tc.wantID)
				}
				picks := trackPicks{audio: picked}
				if !picks.bind(f) || picks.audioIndex != tc.wantIndex {
					t.Fatalf("bind(%s) = index %d, want stream %d", picked.ID, picks.audioIndex, tc.wantIndex)
				}
				choice := device.soundToSend(v, f, picks, s.DefaultAudio(), 0)
				if choice.track.ID != tc.wantID || choice.index != tc.wantIndex || !choice.copied {
					t.Fatalf("soundToSend = %+v, want E-AC-3 Atmos %s copied from stream %d", choice, tc.wantID, tc.wantIndex)
				}
				converted, err := cutOf(t, s).conversion(device, v, f, choice, 0)
				if err != nil {
					t.Fatal(err)
				}
				if converted.made.AudioCopy != "eac3" || converted.made.AudioIndex != tc.wantIndex || converted.soundID != tc.wantID || converted.sound.Sent != "as-it-is" {
					t.Errorf("conversion = {audioCopy:%q audioIndex:%d soundID:%q sent:%+v}, want copied eac3 stream %d (%s)",
						converted.made.AudioCopy, converted.made.AudioIndex, converted.soundID, converted.sound, tc.wantIndex, tc.wantID)
				}
			})
		}
	})

	t.Run("explicit audioTrackId remains authoritative", func(t *testing.T) {
		choice := device.soundToSend(version, found, trackPicks{audio: def, audioIndex: 1}, source.DefaultAudio(), 0)
		if choice.track.ID != def.ID || choice.index != 1 || choice.copied || choice.encodeCodec != "eac3" || choice.encodeChannels != 6 {
			t.Fatalf("explicit TrueHD pick = %+v, want TrueHD stream 1 encoded to eac3 6ch", choice)
		}
		converted, err := cutOf(t, source).conversion(device, version, found, choice, 0)
		if err != nil {
			t.Fatal(err)
		}
		if converted.made.AudioCopy != "" || converted.made.AudioEncode != "eac3" || converted.made.AudioEncodeChannels != 6 || converted.soundID != def.ID {
			t.Errorf("explicit TrueHD conversion = {copy:%q encode:%q ch:%d soundID:%q}, want encoded eac3 6ch on %s",
				converted.made.AudioCopy, converted.made.AudioEncode, converted.made.AudioEncodeChannels, converted.soundID, def.ID)
		}

		plainChoice := device.soundToSend(version, found, trackPicks{audio: plain, audioIndex: 2}, source.DefaultAudio(), 0)
		if plainChoice.track.ID != plain.ID || plainChoice.index != 2 || !plainChoice.copied {
			t.Fatalf("explicit plain E-AC-3 pick = %+v, want plain E-AC-3 stream 2 copied", plainChoice)
		}
	})

	t.Run("no compatible fallback re-encodes TrueHD cleanly", func(t *testing.T) {
		dts := collection.Track{ID: "tl.1", Kind: "audio", Codec: "dts", Profile: "DTS-HD MA", Channels: 8, Language: "eng"}
		v, f, s := soundFixture(def, dts)
		f.TrackList = "tl"
		choice := device.soundToSend(v, f, trackPicks{}, s.DefaultAudio(), 0)
		if choice.track.ID != def.ID || choice.index != 1 || choice.copied || choice.encodeCodec != "eac3" || choice.encodeChannels != 6 || choice.encodeBitrate != surroundBitrate {
			t.Fatalf("soundToSend without copyable fallback = %+v, want TrueHD encoded to eac3 6ch at 640kbps", choice)
		}
		converted, err := cutOf(t, s).conversion(device, v, f, choice, 0)
		if err != nil {
			t.Fatal(err)
		}
		if converted.made.AudioCopy != "" || converted.made.AudioEncode != "eac3" || converted.made.AudioEncodeChannels != 6 || converted.sound.Sent != "converted" {
			t.Errorf("conversion = {copy:%q encode:%q ch:%d sent:%+v}, want converted eac3 6ch",
				converted.made.AudioCopy, converted.made.AudioEncode, converted.made.AudioEncodeChannels, converted.sound)
		}
	})
}

func TestBetterSoundPrefersImmersiveAudioAtSameChannels(t *testing.T) {
	eac3Atmos := collection.Track{Kind: "audio", Codec: "eac3", Profile: "Dolby Digital Plus + Dolby Atmos", Channels: 6}
	eac3AtmosLower := collection.Track{Kind: "audio", Codec: "eac3", Profile: "dolby digital plus + dolby atmos", Channels: 6}
	eac3Plain := collection.Track{Kind: "audio", Codec: "eac3", Channels: 6}
	ac3Plain := collection.Track{Kind: "audio", Codec: "ac3", Channels: 6}
	ac3PlainWide := collection.Track{Kind: "audio", Codec: "ac3", Channels: 8}
	dtsx := collection.Track{Kind: "audio", Codec: "ac3", Profile: "DTS-HD MA + DTS:X", Channels: 6}

	if !betterSound(eac3Atmos, eac3Plain) {
		t.Error("expected E-AC-3 Atmos 5.1 to beat plain E-AC-3 5.1")
	}
	if !betterSound(eac3AtmosLower, eac3Plain) {
		t.Error("expected lowercase Dolby Atmos profile to beat plain E-AC-3 5.1")
	}
	if betterSound(eac3Plain, eac3Atmos) {
		t.Error("expected plain E-AC-3 5.1 not to beat E-AC-3 Atmos 5.1")
	}
	if !betterSound(dtsx, eac3Plain) {
		t.Error("expected immersive audio to beat codecRank at equal channels")
	}
	if !betterSound(ac3PlainWide, eac3Atmos) {
		t.Error("expected more channels to beat immersive audio")
	}
	if !betterSound(eac3Plain, ac3Plain) {
		t.Error("expected codecRank tie-breaker between non-immersive tracks")
	}
	if betterSound(eac3Atmos, eac3AtmosLower) || betterSound(eac3AtmosLower, eac3Atmos) {
		t.Error("expected equal immersive tracks of same codec and channels to tie")
	}
}
