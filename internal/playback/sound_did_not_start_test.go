package playback

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/collection"
)

// silentOn is the app's report that a track's sound did not start.
func silentOn(version collection.Version, track collection.Track) CannotPlay {
	return CannotPlay{VersionID: version.ID, TrackID: &track.ID, Reason: "sound-did-not-start"}
}

// An app that reports a track silent and drops the format that failed from its
// declaration gets the next declared format on each replay: the track as it is,
// then E-AC-3, AC-3, AAC surround and stereo AAC. Where nothing is left to drop
// the sound is stereo AAC again, as asked, with no memory of the report.
func TestEachReplayAfterSilenceTakesTheNextDeclaredFormat(t *testing.T) {
	film := collection.Track{ID: "tl.0", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}
	version, found, source := soundFixture(film)
	for _, step := range []struct {
		name     string
		reported bool
		declared []AudioCapability
		copied   bool
		codec    string
		channels int
		bitrate  int64
	}{
		{"as it is", false, []AudioCapability{{"eac3", 6}, {"ac3", 6}, {"aac", 6}, {"aac", 2}}, true, "", 0, 0},
		{"silent, no format dropped", true, []AudioCapability{{"eac3", 6}, {"ac3", 6}, {"aac", 6}, {"aac", 2}}, false, "eac3", 6, 640_000},
		{"silent as it is", true, []AudioCapability{{"ac3", 6}, {"aac", 6}, {"aac", 2}}, false, "ac3", 6, 640_000},
		{"silent as ac3", true, []AudioCapability{{"aac", 6}, {"aac", 2}}, false, "aac", 6, 384_000},
		{"silent as aac surround", true, []AudioCapability{{"aac", 2}}, false, "aac", 2, 192_000},
		{"nothing left to drop", true, []AudioCapability{{"aac", 2}}, false, "aac", 2, 192_000},
		{"every format dropped", true, nil, false, "aac", 2, 192_000},
	} {
		t.Run(step.name, func(t *testing.T) {
			device := soundDevice(step.declared...)
			if step.reported {
				device.CannotPlay = []CannotPlay{silentOn(version, film)}
			}
			choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
			if choice.track.ID != film.ID || choice.copied != step.copied {
				t.Fatalf("the sound is %+v, want the film's own track, copied %v", choice, step.copied)
			}
			if step.copied {
				return
			}
			if choice.encodeCodec != step.codec || choice.encodeChannels != step.channels || choice.encodeBitrate != step.bitrate {
				t.Errorf("the sound is encoded to %s %d at %d, want %s %d at %d",
					choice.encodeCodec, choice.encodeChannels, choice.encodeBitrate, step.codec, step.channels, step.bitrate)
			}
		})
	}
}

// A reported alternate is never copied, whatever the device still declares, and
// once its format is dropped the next same-language track the device takes is
// the one sent. With none left the default is converted.
func TestReplayAfterSilenceSkipsTheReportedAlternate(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	eac3 := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	ac3 := collection.Track{ID: "tl.2", Kind: "audio", Codec: "ac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, eac3, ac3)
	for _, step := range []struct {
		name     string
		reported []collection.Track
		declared []AudioCapability
		want     string
		copied   bool
	}{
		{"nothing reported", nil, []AudioCapability{{"eac3", 6}, {"ac3", 6}, {"aac", 2}}, eac3.ID, true},
		{"eac3 reported, still declared", []collection.Track{eac3}, []AudioCapability{{"eac3", 6}, {"ac3", 6}, {"aac", 2}}, ac3.ID, true},
		{"eac3 reported, dropped", []collection.Track{eac3}, []AudioCapability{{"ac3", 6}, {"aac", 2}}, ac3.ID, true},
		{"both reported, both dropped", []collection.Track{eac3, ac3}, []AudioCapability{{"aac", 2}}, def.ID, false},
	} {
		t.Run(step.name, func(t *testing.T) {
			device := soundDevice(step.declared...)
			for _, track := range step.reported {
				device.CannotPlay = append(device.CannotPlay, silentOn(version, track))
			}
			choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
			if choice.track.ID != step.want || choice.copied != step.copied {
				t.Errorf("the sound is %+v, want track %s, copied %v", choice, step.want, step.copied)
			}
		})
	}
}

// An explicit pick that was reported is still sent, converted to the next
// format the device declares: the viewer's pick is never swapped for another
// track.
func TestAnExplicitPickReportedSilentIsConvertedNotReplaced(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	alt := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, alt)
	device := soundDevice(AudioCapability{"ac3", 6}, AudioCapability{"aac", 2})
	device.CannotPlay = []CannotPlay{silentOn(version, alt)}

	choice := device.soundToSend(version, found, trackPicks{audio: alt, audioIndex: 2}, source.DefaultAudio(), 0)
	if choice.track.ID != alt.ID || choice.index != 2 || choice.copied || choice.encodeCodec != "ac3" || choice.encodeChannels != 6 {
		t.Errorf("the sound is %+v, want the picked track from stream 2 converted to ac3 5.1", choice)
	}
}

// The server reads the list the app gives for HLS, even an empty one, and falls
// back to the file's list only when none is given: a replay that drops a format
// drops it from each list that names it.
func TestTheReplayReadsTheHLSListWhenOneIsGiven(t *testing.T) {
	film := collection.Track{ID: "tl.0", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}
	version, found, source := soundFixture(film)
	for name, statement := range map[string]struct {
		body  string
		codec string
	}{
		"an empty HLS list is the declaration":       {`{"audio":[{"codec":"eac3","maxChannels":6}],"hls":{"audio":[]}}`, "aac"},
		"no HLS list falls back to the file's":       {`{"audio":[{"codec":"eac3","maxChannels":6}],"hls":{}}`, "eac3"},
		"a null HLS list falls back to the file's":   {`{"audio":[{"codec":"eac3","maxChannels":6}],"hls":{"audio":null}}`, "eac3"},
		"no HLS capability falls back to the file's": {`{"audio":[{"codec":"eac3","maxChannels":6}]}`, "eac3"},
	} {
		t.Run(name, func(t *testing.T) {
			var device Device
			if err := json.Unmarshal([]byte(statement.body), &device); err != nil {
				t.Fatal(err)
			}
			device.CannotPlay = []CannotPlay{silentOn(version, film)}
			choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
			if choice.copied || choice.encodeCodec != statement.codec {
				t.Errorf("the sound is %+v, want it encoded to %s", choice, statement.codec)
			}
		})
	}
}

// Only a report that names the track and gives the reason says its sound did
// not start: the same entry without the reason, with another or with it in
// other letters, for the version, for another version or for another track is
// an ordinary report. The ids are matched whatever their case.
func TestOnlyAReportOfSilenceOnTheTrackIsSilent(t *testing.T) {
	film := collection.Track{ID: "tl.a", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Default: true}
	other := collection.Track{ID: "tl.b", Kind: "audio", Codec: "ac3", Channels: 6, Language: "fra"}
	version, found, source := soundFixture(film, other)
	version.ID = "abcdefab-2222-3333-4444-555555555555"
	upperVersion, upperTrack := strings.ToUpper(version.ID), strings.ToUpper(film.ID)
	for _, row := range []struct {
		name   string
		report CannotPlay
		silent bool
	}{
		{"the track with the reason", CannotPlay{VersionID: version.ID, TrackID: &film.ID, Reason: "sound-did-not-start"}, true},
		{"the track in capitals", CannotPlay{VersionID: upperVersion, TrackID: &upperTrack, Reason: "sound-did-not-start"}, true},
		{"the track without a reason", CannotPlay{VersionID: version.ID, TrackID: &film.ID}, false},
		{"the track for another reason", CannotPlay{VersionID: version.ID, TrackID: &film.ID, Reason: "no-picture"}, false},
		{"the reason in capitals", CannotPlay{VersionID: version.ID, TrackID: &film.ID, Reason: "SOUND-DID-NOT-START"}, false},
		{"the version with the reason", CannotPlay{VersionID: version.ID, Reason: "sound-did-not-start"}, false},
		{"another version", CannotPlay{VersionID: "another", TrackID: &film.ID, Reason: "sound-did-not-start"}, false},
		{"another track", CannotPlay{VersionID: version.ID, TrackID: &other.ID, Reason: "sound-did-not-start"}, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 2})
			device.CannotPlay = []CannotPlay{row.report}
			choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
			if choice.silent != row.silent {
				t.Errorf("silent = %v, want %v", choice.silent, row.silent)
			}
		})
	}
}

// A default the device cannot play is replaced by a same-language track it can,
// or converted. Either follows from a report of silence when the report is on
// the default, or on the track that would have taken its place: the app was
// sent that track, so it is the one it reports. A report on a track that was
// never a candidate, or without the reason, changes nothing about why.
func TestAReportOnTheTrackPassedOverMakesTheConversionSilent(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	alt := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	alt2 := collection.Track{ID: "tl.2", Kind: "audio", Codec: "ac3", Channels: 6, Language: "eng"}
	commentary := collection.Track{ID: "tl.3", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng", Commentary: true}
	french := collection.Track{ID: "tl.4", Kind: "audio", Codec: "eac3", Channels: 6, Language: "fra"}
	const reason = "sound-did-not-start"
	for _, row := range []struct {
		name     string
		tracks   []collection.Track
		declared []AudioCapability
		reported []collection.Track
		reason   string
		want     collection.Track
		copied   bool
		silent   bool
	}{
		{"the default was reported", []collection.Track{def, alt},
			[]AudioCapability{{"truehd", 8}, {"eac3", 6}, {"aac", 2}}, []collection.Track{def}, reason, alt, true, true},
		{"the alternate was reported and its format dropped", []collection.Track{def, alt},
			[]AudioCapability{{"ac3", 6}, {"aac", 2}}, []collection.Track{alt}, reason, def, false, true},
		{"the alternate was reported and its format kept", []collection.Track{def, alt},
			[]AudioCapability{{"eac3", 6}, {"aac", 2}}, []collection.Track{alt}, reason, def, false, true},
		{"another alternate takes the reported one's place", []collection.Track{def, alt, alt2},
			[]AudioCapability{{"eac3", 6}, {"ac3", 6}, {"aac", 2}}, []collection.Track{alt}, reason, alt2, true, true},
		{"nothing was reported", []collection.Track{def, alt},
			[]AudioCapability{{"eac3", 6}, {"aac", 2}}, nil, reason, alt, true, false},
		{"the alternate was reported without the reason", []collection.Track{def, alt},
			[]AudioCapability{{"ac3", 6}, {"aac", 2}}, []collection.Track{alt}, "", def, false, false},
		{"commentary was reported", []collection.Track{def, commentary},
			[]AudioCapability{{"eac3", 6}, {"aac", 2}}, []collection.Track{commentary}, reason, def, false, false},
		{"another language was reported", []collection.Track{def, french},
			[]AudioCapability{{"eac3", 6}, {"aac", 2}}, []collection.Track{french}, reason, def, false, false},
		{"the default plays as it is", []collection.Track{def, alt},
			[]AudioCapability{{"truehd", 8}, {"aac", 2}}, []collection.Track{alt}, reason, def, true, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			version, found, source := soundFixture(row.tracks...)
			device := soundDevice(row.declared...)
			for _, track := range row.reported {
				device.CannotPlay = append(device.CannotPlay, CannotPlay{VersionID: version.ID, TrackID: &track.ID, Reason: row.reason})
			}
			choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 0)
			if choice.track.ID != row.want.ID || choice.copied != row.copied || choice.silent != row.silent {
				t.Errorf("the sound is %+v, want track %s copied %v silent %v", choice, row.want.ID, row.copied, row.silent)
			}
		})
	}
}

// A viewer's explicit pick is silent only when it was itself reported: another
// track's report, even a same-language one the app was last sent, is not why
// the pick is converted.
func TestAnExplicitPickIsSilentOnlyWhenItWasReported(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	alt := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	picked := collection.Track{ID: "tl.2", Kind: "audio", Codec: "ac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, alt, picked)
	for name, reported := range map[string][]collection.Track{
		"the pick was reported":     {picked},
		"the default was reported":  {def},
		"an alternate was reported": {alt},
		"all were reported":         {def, alt, picked},
		"nothing was reported":      nil,
	} {
		t.Run(name, func(t *testing.T) {
			device := soundDevice(AudioCapability{"ac3", 6}, AudioCapability{"aac", 2})
			for _, track := range reported {
				device.CannotPlay = append(device.CannotPlay, silentOn(version, track))
			}
			choice := device.soundToSend(version, found, trackPicks{audio: picked, audioIndex: 3}, source.DefaultAudio(), 0)
			want := slices.ContainsFunc(reported, func(track collection.Track) bool { return track.ID == picked.ID })
			if choice.track.ID != picked.ID || choice.silent != want {
				t.Errorf("the sound is %+v, want the picked track, silent %v", choice, want)
			}
		})
	}
}

// Under a data cap the sound is encoded whatever the report says and no track
// takes the default's place, so only the default's own report is why.
func TestUnderACapOnlyTheDefaultsReportIsSilent(t *testing.T) {
	def := collection.Track{ID: "tl.0", Kind: "audio", Codec: "truehd", Channels: 8, Language: "eng", Default: true}
	alt := collection.Track{ID: "tl.1", Kind: "audio", Codec: "eac3", Channels: 6, Language: "eng"}
	version, found, source := soundFixture(def, alt)
	for name, row := range map[string]struct {
		reported collection.Track
		silent   bool
	}{
		"the default was reported":  {def, true},
		"an alternate was reported": {alt, false},
	} {
		t.Run(name, func(t *testing.T) {
			device := soundDevice(AudioCapability{"eac3", 6}, AudioCapability{"aac", 2})
			device.CannotPlay = []CannotPlay{silentOn(version, row.reported)}
			choice := device.soundToSend(version, found, trackPicks{}, source.DefaultAudio(), 640)
			if choice.track.ID != def.ID || choice.silent != row.silent {
				t.Errorf("the sound is %+v, want the default, silent %v", choice, row.silent)
			}
		})
	}
}

// The sound's reasons come after the picture's, with the silence first: it is
// why the sound was changed, and the rest say what changing it cost.
func TestSoundDidNotStartLeadsTheSoundsReasons(t *testing.T) {
	device := soundDevice(AudioCapability{"aac", 2})
	version := collection.Version{ID: "11111111-2222-3333-4444-555555555555"}
	film := collection.Track{ID: "tl.0", Codec: "eac3", Channels: 6}
	converted := SoundSent{Sent: "converted", Codec: "aac", Channels: 2}
	copied := SoundSent{Sent: "as-it-is", Codec: "eac3", Channels: 6}
	for _, row := range []struct {
		name      string
		before    []string
		silent    bool
		audioCopy string
		sent      SoundSent
		prepared  bool
		want      []string
	}{
		{"converted", nil, true, "", converted, false, []string{"sound-did-not-start", "sound-not-played", "fewer-channels"}},
		{"after the picture's reasons", []string{"fewer-lines"}, true, "", converted, false,
			[]string{"fewer-lines", "sound-did-not-start", "sound-not-played", "fewer-channels"}},
		{"copied", nil, true, "eac3", copied, false, []string{"sound-did-not-start"}},
		{"not silent", nil, false, "", converted, false, []string{"sound-not-played", "fewer-channels"}},
		{"prepared", nil, true, "", converted, true, []string{"sound-did-not-start", "sound-not-played", "fewer-channels"}},
	} {
		t.Run(row.name, func(t *testing.T) {
			got := soundWhy(slices.Clone(row.before), row.silent, film, row.audioCopy, row.sent, 0, row.prepared, device, version)
			if !slices.Equal(got, row.want) {
				t.Errorf("why = %v, want %v", got, row.want)
			}
		})
	}
}
