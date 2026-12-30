package playback

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
)

type planPlayer struct {
	name   string
	device Device
}

type planFilm struct {
	name    string
	version collection.Version
	found   collection.Copy
}

// planPlayers are players that take a file, HLS or both, with and without 10-bit
// HDR, and players that have failed on the film.
func planPlayers() []planPlayer {
	h264 := renditionVideo("h264", []string{"high"}, 52, 1920, 1080, "sdr")
	h264in4K := renditionVideo("h264", []string{"high"}, 52, 3840, 2160, "sdr")
	hevc := renditionVideo("hevc", []string{"main", "main-10"}, 153, 3840, 2160, "sdr", "hdr10", "hlg")
	av1 := renditionVideo("av1", []string{"main"}, 13, 3840, 2160, "sdr", "hdr10", "hlg")
	dolbyVision := renditionVideo("hevc", []string{"main-10"}, 153, 3840, 2160, "sdr", "hdr10", "dolby-vision")
	dolbyVision.DolbyVisionProfiles = []int{5, 7, 8}
	film, _ := renditionFilm(1920, 1080, "h264", "High", 40, "")

	with := func(device Device, change func(*Device)) Device {
		change(&device)
		return device
	}
	// A player that cannot read its decoder's level or frame rate says 0 for both.
	declaresNeither := func(video VideoCapability) VideoCapability {
		video.MaxLevel, video.MaxFrameRate = 0, 0
		return video
	}
	return []planPlayer{
		{"file only", with(renditionDevice(h264, hevc), func(d *Device) { d.Delivery = []string{"file"} })},
		{"hls only, SDR 1080p", with(renditionDevice(h264), func(d *Device) { d.Delivery = []string{"hls"} })},
		{"file and hls, SDR 4K", renditionDevice(h264in4K)},
		{"file and hls, HEVC HDR", renditionDevice(hevc, h264)},
		{"file and hls, HEVC and AV1 HDR", renditionDevice(hevc, av1, h264)},
		{"Dolby Vision", renditionDevice(dolbyVision, h264)},
		{"surround sound", with(renditionDevice(hevc, h264), func(d *Device) {
			d.Audio = []AudioCapability{{Codec: "ac3", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}}
		})},
		{"plays DTS", with(renditionDevice(hevc, h264), func(d *Device) {
			d.Audio = []AudioCapability{{Codec: "dts", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}}
		})},
		{"declares no level", renditionDevice(declaresNeither(hevc), declaresNeither(av1), declaresNeither(h264))},
		{"hls list of its own", with(renditionDevice(hevc, h264), func(d *Device) {
			d.HLS = &HLSCapability{Video: []VideoCapability{renditionVideo("h264", []string{"high"}, 40, 1280, 720, "sdr")},
				Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}}
		})},
		{"failed on the film", with(renditionDevice(hevc, h264), func(d *Device) {
			d.CannotPlay = []CannotPlay{{VersionID: film.ID}}
		})},
		{"failed on the film's re-encode", with(renditionDevice(hevc, h264), func(d *Device) {
			d.CannotPlay = []CannotPlay{{VersionID: film.ID, Picture: "re-encoded"}}
		})},
		{"silent on the film's sound", with(renditionDevice(hevc, h264), func(d *Device) {
			d.CannotPlay = []CannotPlay{silentOn(film, film.Tracks[0])}
		})},
		{"misplaces an MP4's empty edit", with(renditionDevice(h264), func(d *Device) {
			d.MisplacesMP4EmptyEdits, d.File.Containers = true, []string{"mkv", "mp4"}
		})},
	}
}

// planFilms are films that differ in what decides how they are delivered: the
// picture, the sound, the container and what the reading knows of the index.
func planFilms() []planFilm {
	type change = func(*collection.Version, *collection.Copy)
	var films []planFilm
	add := func(name string, version collection.Version, found collection.Copy, changes ...change) {
		// A library reads the profile of AAC, which a playlist needs to name it.
		for at := range found.Reading.Tracks {
			if found.Reading.Tracks[at].Codec == "aac" {
				found.Reading.Tracks[at].Profile = "LC"
			}
		}
		for _, each := range changes {
			each(&version, &found)
		}
		films = append(films, planFilm{name, version, found})
	}
	sdr := func(name string, changes ...change) {
		version, found := renditionFilm(1920, 1080, "h264", "High", 40, "")
		add(name, version, found, changes...)
	}
	hevc := func(name string, width, height int, transfer string, changes ...change) {
		version, found := renditionFilm(width, height, "hevc", "Main 10", 153, transfer)
		add(name, version, found, changes...)
	}
	dolbyVision := func(name, transfer string, profile, compatibility int) {
		version, found := ranged(transfer, false, &media.DolbyVision{Profile: profile, Level: 6, Compatibility: compatibility})
		add(name, version, found)
	}
	surround := func(version *collection.Version, found *collection.Copy) {
		version.Tracks = []collection.Track{
			{ID: "list.0", Kind: "audio", Codec: "ac3", Channels: 6, Language: "eng", Default: true},
			{ID: "list.1", Kind: "audio", Codec: "aac", Channels: 2, Language: "eng"},
		}
		found.Reading.Tracks = []media.Track{
			{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, Default: true},
			{Index: 2, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2},
		}
	}
	// sound is a film whose one track is in codec, in six channels.
	sound := func(codec string) change {
		return func(version *collection.Version, found *collection.Copy) {
			version.Tracks = []collection.Track{{ID: "list.0", Kind: "audio", Codec: codec, Channels: 6, Default: true}}
			found.Reading.Tracks = []media.Track{{Index: 1, Kind: "audio", Codec: codec, Channels: 6, Default: true}}
		}
	}
	picture := func(set func(*media.Picture)) change {
		return func(_ *collection.Version, found *collection.Copy) { set(found.Reading.Picture) }
	}
	copied := func(set func(*collection.Copy)) change {
		return func(_ *collection.Version, found *collection.Copy) { set(found) }
	}

	sdr("SDR 1080p")
	sdr("AAC without a profile", copied(func(c *collection.Copy) { c.Reading.Tracks[0].Profile = "" }))
	sdr("DTS sound", sound("dts"))
	sdr("no sound", func(version *collection.Version, found *collection.Copy) {
		version.Tracks, found.Reading.Tracks = nil, nil
	})
	hevc("SDR 4K HEVC", 3840, 2160, "")
	hevc("HDR10 4K HEVC with surround", 3840, 2160, spec.PQ, surround)
	hevc("HDR10 4K HEVC with surround, no keyframe index", 3840, 2160, spec.PQ, surround, copied(func(c *collection.Copy) { c.Keyframes = nil }))
	hevc("HDR10 4K HEVC with DTS sound", 3840, 2160, spec.PQ, sound("dts"))
	hevc("HDR10 1080p HEVC", 1920, 1080, spec.PQ)
	hevc("HLG 1080p HEVC", 1920, 1080, spec.HLG)
	hevc("HDR10+ 4K HEVC", 3840, 2160, spec.PQ, picture(func(p *media.Picture) { p.HDR10Plus = true }))
	dolbyVision("Dolby Vision profile 5", spec.PQ, 5, 0)
	dolbyVision("Dolby Vision profile 7", spec.PQ, 7, 6)
	dolbyVision("Dolby Vision profile 8.1", spec.PQ, 8, 1)
	dolbyVision("Dolby Vision profile 8.2", "bt709", 8, 2)
	sdr("HDR10 H.264", picture(func(p *media.Picture) { p.Transfer = spec.PQ }))
	sdr("interlaced", picture(func(p *media.Picture) { p.Interlaced = true }))
	sdr("120 frames a second", picture(func(p *media.Picture) { p.FrameRate = 120 }))
	// No engine level holds either at its own size, so a re-encode steps down.
	sdr("260 frames a second", picture(func(p *media.Picture) { p.FrameRate = 260 }))
	hevc("HDR10 4K HEVC at 144 frames a second", 3840, 2160, spec.PQ, picture(func(p *media.Picture) { p.FrameRate = 144 }))
	sdr("anamorphic", picture(func(p *media.Picture) { p.Width, p.SampleAspectRatio = 1440, 4.0/3 }))
	sdr("MP4 that starts late", copied(func(c *collection.Copy) { c.Container, c.StartMs = "mp4", 500 }))
	sdr("no keyframe index", copied(func(c *collection.Copy) { c.Keyframes = nil }))
	sdr("keyframes too far apart", copied(func(c *collection.Copy) { c.Keyframes, c.VideoEndTicks = []int64{0}, 60_000_000_000 }))
	sdr("no picture end measured", copied(func(c *collection.Copy) { c.VideoEndTicks = 0 }))
	sdr("no length at all", func(v *collection.Version, c *collection.Copy) {
		v.LengthMs, c.VideoEndTicks, c.Reading.Picture.LengthMs = nil, 0, 0
	})
	sdr("no picture", copied(func(c *collection.Copy) { c.Reading.Picture = nil }))
	return films
}

// planFailures are the re-encode histories a plan is made under.
func planFailures(device Device, versionID string) []planFailureCase {
	return []planFailureCase{
		{"no failures", reencodeFailures{}},
		{"the statement's", defaultReencodeFailures(device, versionID)},
		{"HDR withheld", reencodeFailures{withholdHDR: true}},
		{"H.264 failed", reencodeFailures{failed: map[string]bool{"h264:sdr": true}}},
		{"HEVC HDR10 failed", reencodeFailures{failed: map[string]bool{"hevc:hdr10": true}}},
		{"everything failed", reencodeFailures{failed: map[string]bool{"h264:sdr": true, "hevc:hdr10": true, "hevc:hlg": true, "av1:hdr10": true, "av1:hlg": true}}},
	}
}

type planFailureCase struct {
	name     string
	failures reencodeFailures
}

// eachPlanCase calls check for every player, film and re-encode history.
func eachPlanCase(check func(label string, device Device, version collection.Version, found collection.Copy, failures reencodeFailures)) {
	for _, player := range planPlayers() {
		for _, film := range planFilms() {
			for _, history := range planFailures(player.device, film.version.ID) {
				check(player.name+" / "+film.name+" / "+history.name, player.device, film.version, film.found, history.failures)
			}
		}
	}
}

// The kept record of a decision ranks ways by rankOfOption, so that order must
// be the one the plan, and Play, take them in.
func TestTheRecordRanksWaysInThePlansOrder(t *testing.T) {
	eachPlanCase(func(label string, device Device, version collection.Version, found collection.Copy, failures reencodeFailures) {
		options := planVersion(device, version, found, failures).options
		if !slices.IsSortedFunc(options, func(a, b deliveryOption) int { return rankOfOption(a).compare(rankOfOption(b)) }) {
			t.Errorf("%s: the record ranks the ways in another order than the plan: %+v", label, options)
		}
	})
}

// A plan lists the deliveries its menu offers, in the order Play weighs them,
// and gives the same plan whenever it is made.
func TestAPlanAndItsMenuListTheSameDeliveries(t *testing.T) {
	eachPlanCase(func(label string, device Device, version collection.Version, found collection.Copy, failures reencodeFailures) {
		plan := planVersion(device, version, found, failures)
		menu := renditionsForWithFailures(device, version, found, failures)
		if again := planVersion(device, version, found, failures); !reflect.DeepEqual(plan, again) {
			t.Errorf("%s: two plans of the same inputs differ:\n%+v\n%+v", label, plan, again)
		}

		var file, copied bool
		var chain []deliveryOption
		for _, each := range plan.options {
			switch each.kind {
			case deliverFile:
				file = true
			case deliverRemux, deliverAudio:
				copied = true
			default:
				chain = append(chain, each)
			}
		}
		// The film's own picture heads the menu when the file plays or a copy is made.
		original := len(menu) > 0 && menu[0].ID == originalRenditionID
		if original != (file || copied) || original && (menu[0].Delivery == "file") != file {
			t.Errorf("%s: the menu leads with the film's own picture: %v; the plan permits the file: %v, a copy: %v", label, original, file, copied)
		}

		// Play takes the first re-encode of each picture kind the menu lists first,
		// in the menu's order, and steps down to the smaller sizes of a kind. Where
		// a copy is permitted the menu leaves out the re-encodes the copy outranks,
		// so only the order is left to hold.
		var chosen, listed, kinds []string
		for _, each := range chain {
			kind := each.reencode.target.codec + ":" + each.shown
			if !slices.Contains(kinds, kind) {
				kinds, chosen = append(kinds, kind), append(chosen, reencodedRenditionID(each.reencode.target.codec, each.shown, each.width, each.height))
			}
		}
		kinds = nil
		for _, each := range menu {
			kind := each.Picture.Codec + ":" + each.Picture.Shown
			if each.Picture.Sent == "re-encoded" && !slices.Contains(kinds, kind) {
				kinds, listed = append(kinds, kind), append(listed, each.ID)
			}
		}
		if !copied && !slices.Equal(chosen, listed) {
			t.Errorf("%s: Play takes re-encodes %v; the menu lists %v first", label, chosen, listed)
		}
		// Without a copy to outrank them, every size Play may step down to is one a
		// viewer can ask for.
		for _, each := range chain {
			id := reencodedRenditionID(each.reencode.target.codec, each.shown, each.width, each.height)
			if !copied && !slices.ContainsFunc(menu, func(offered Rendition) bool { return offered.ID == id }) {
				t.Errorf("%s: Play may step down to %s, which the menu does not list", label, id)
			}
		}
		for at := 1; at < len(chain); at++ {
			if chain[at-1].delivered().compare(chain[at].delivered()) > 0 {
				t.Errorf("%s: re-encode %v is weighed after %v", label, chain[at-1], chain[at])
			}
		}

		for _, each := range plan.rejected {
			if each.why == "no-frame-fits" {
				t.Errorf("%s: %+v is ruled out for a reason the gates before it leave no room for", label, each)
			}
		}
		if (plan.ranked != "") != (len(plan.options) > 0) {
			t.Errorf("%s: options %v ranked because %q", label, plan.options, plan.ranked)
		}
		if !slices.Contains(plan.unknown, unknownPicks) || !slices.Contains(plan.unknown, unknownCap) {
			t.Errorf("%s: a plan for Preview does not say it cannot know the picks and the cap: %v", label, plan.unknown)
		}
	})
}

// described is a plan as a reader sees it: each option by kind, range and size,
// each way ruled out by kind and reason.
func described(plan versionPlan) (options, rejected []string) {
	for _, each := range plan.rejected {
		name := string(each.kind)
		if each.target.codec != "" {
			name += " " + each.target.codec + " " + each.target.shown
		}
		rejected = append(rejected, name+": "+each.why)
	}
	return describedOptions(plan.options), rejected
}

func describedOptions(options []deliveryOption) []string {
	var listed []string
	for _, each := range options {
		kind := string(each.kind)
		if each.kind == deliverLive {
			kind += " " + each.reencode.target.codec
		}
		listed = append(listed, fmt.Sprintf("%s %s %dx%d", kind, each.shown, each.width, each.height))
	}
	return listed
}

func playerNamed(t *testing.T, name string) Device {
	t.Helper()
	for _, each := range planPlayers() {
		if each.name == name {
			return each.device
		}
	}
	t.Fatalf("no player is named %q", name)
	return Device{}
}

func filmNamed(t *testing.T, name string) planFilm {
	t.Helper()
	for _, each := range planFilms() {
		if each.name == name {
			return each
		}
	}
	t.Fatalf("no film is named %q", name)
	return planFilm{}
}

// A plan says what it permits, in the order Play takes it, why it rules out the
// rest, and why the first stands first.
func TestAPlanSaysWhatItPermitsAndWhyItRulesOutTheRest(t *testing.T) {
	const surround, dts = "HDR10 4K HEVC with surround", "HDR10 4K HEVC with DTS sound"
	// A 4K HDR10 picture is re-encoded at its own size first, then stepped down
	// through the sizes below it, then to H.264 SDR.
	ladder := []string{"live hevc hdr10 3840x2160", "live hevc hdr10 2560x1440", "live hevc hdr10 1920x1080", "live h264 sdr 1920x1080", "live h264 sdr 1280x720"}
	for _, c := range []struct {
		name, player, film string
		failures           reencodeFailures
		options, rejected  []string
		ranked             string
	}{
		{name: "a player that takes only the file", player: "file only", film: "SDR 1080p",
			options: []string{"file sdr 1920x1080"}, rejected: []string{"remux: hls-not-offered", "live: hls-not-offered"}, ranked: "only-option"},
		{name: "a player that takes only HLS is sent the picture copied", player: "hls only, SDR 1080p", film: "SDR 1080p",
			options: []string{"remux sdr 1920x1080", "live h264 sdr 1920x1080"}, rejected: []string{"file: container-not-played"}, ranked: "picture-copied"},
		{name: "a sound a playlist cannot name is converted", player: "hls only, SDR 1080p", film: "AAC without a profile",
			options: []string{"audio-conversion sdr 1920x1080", "live h264 sdr 1920x1080"}, rejected: []string{"file: container-not-played"}, ranked: "picture-copied"},
		{name: "a sound the engine cannot copy is converted though the player plays it", player: "plays DTS", film: "DTS sound",
			options: []string{"file sdr 1920x1080", "audio-conversion sdr 1920x1080", "live h264 sdr 1920x1080"}, ranked: "plays-as-it-is"},
		{name: "a player that failed on the film is sent a re-encode", player: "failed on the film", film: "SDR 1080p",
			options: []string{"live h264 sdr 1920x1080"}, rejected: []string{"file: failed-on-device", "remux: failed-on-device"}, ranked: "only-option"},
		{name: "a film without a picture", player: "file and hls, HEVC HDR", film: "no picture",
			rejected: []string{"file: no-picture", "remux: no-picture", "live: no-picture"}},
		{name: "a player that misreads the file is sent the picture copied", player: "misplaces an MP4's empty edit", film: "MP4 that starts late",
			options: []string{"remux sdr 1920x1080", "live h264 sdr 1920x1080"}, rejected: []string{"file: player-misreads-file"}, ranked: "picture-copied"},
		{name: "a sound the player cannot play beside a picture it can copy", player: "file and hls, HEVC HDR", film: dts,
			options:  append([]string{"audio-conversion hdr10 3840x2160"}, ladder...),
			rejected: []string{"file: sound-not-played", "live av1 hdr10: no-box-fits"}, ranked: "picture-copied"},
		{name: "another track the player plays is sent as it is", player: "file and hls, HEVC HDR", film: surround,
			options:  append([]string{"remux hdr10 3840x2160"}, ladder...),
			rejected: []string{"file: sound-not-played", "live av1 hdr10: no-box-fits"}, ranked: "picture-copied"},
		{name: "a player that plays the sound is sent the file", player: "surround sound", film: surround,
			options:  append([]string{"file hdr10 3840x2160", "remux hdr10 3840x2160"}, ladder...),
			rejected: []string{"live av1 hdr10: no-box-fits"}, ranked: "plays-as-it-is"},
		{name: "a picture the player cannot show is tone-mapped", player: "file and hls, SDR 4K", film: "HDR10 1080p HEVC",
			options:  []string{"live h264 sdr 1920x1080"},
			rejected: []string{"file: picture-not-played", "remux: picture-not-played", "live av1 hdr10: no-box-fits", "live hevc hdr10: no-box-fits"}, ranked: "only-option"},
		{name: "a film with no keyframe index is not copied", player: "file and hls, SDR 4K", film: "no keyframe index",
			options: []string{"file sdr 1920x1080", "live h264 sdr 1920x1080"}, rejected: []string{"remux: no-keyframe-index"}, ranked: "plays-as-it-is"},
		{name: "a film whose keyframes are too far apart is not copied", player: "file and hls, SDR 4K", film: "keyframes too far apart",
			options: []string{"file sdr 1920x1080", "live h264 sdr 1920x1080"}, rejected: []string{"remux: keyframes-not-cuttable"}, ranked: "plays-as-it-is"},
		{name: "a film of no length is not re-encoded", player: "file and hls, SDR 4K", film: "no length at all",
			options: []string{"file sdr 1920x1080"}, rejected: []string{"remux: keyframes-not-cuttable", "live: length-unknown"}, ranked: "only-option"},
		{name: "Dolby Vision without a picture of its own beneath it", player: "file and hls, HEVC HDR", film: "Dolby Vision profile 5",
			rejected: []string{"file: picture-not-played", "remux: picture-not-played", "live: no-base-layer"}},
		{name: "Dolby Vision the player shows but the engine cannot copy", player: "Dolby Vision", film: "Dolby Vision profile 5",
			options: []string{"file dolby-vision 3840x2160"}, rejected: []string{"remux: picture-not-copyable", "live: no-base-layer"}, ranked: "only-option"},
		{name: "a re-encode that failed is withheld", player: "file and hls, HEVC HDR", film: dts,
			failures: reencodeFailures{failed: map[string]bool{"h264:sdr": true}},
			options:  []string{"audio-conversion hdr10 3840x2160", "live hevc hdr10 3840x2160", "live hevc hdr10 2560x1440", "live hevc hdr10 1920x1080"},
			rejected: []string{"file: sound-not-played", "live av1 hdr10: no-box-fits", "live h264 sdr: withheld-after-failure"}, ranked: "picture-copied"},
		{name: "HDR is withheld where the re-encode failed", player: "failed on the film's re-encode", film: surround,
			failures: reencodeFailures{withholdHDR: true},
			options:  []string{"live h264 sdr 1920x1080", "live h264 sdr 1280x720"},
			rejected: []string{"file: failed-on-device", "remux: failed-on-device", "live av1 hdr10: withheld-after-failure", "live hevc hdr10: withheld-after-failure"}, ranked: "larger-picture"},
		{name: "HDR ranks before SDR", player: "failed on the film's re-encode", film: "HDR10 1080p HEVC",
			options:  []string{"live hevc hdr10 1920x1080", "live h264 sdr 1920x1080"},
			rejected: []string{"file: failed-on-device", "remux: failed-on-device", "live av1 hdr10: no-box-fits"}, ranked: "hdr-before-sdr"},
		{name: "a larger HDR picture ranks before the sizes below it", player: "failed on the film's re-encode", film: surround,
			options:  ladder,
			rejected: []string{"file: failed-on-device", "remux: failed-on-device", "live av1 hdr10: no-box-fits"}, ranked: "larger-picture"},
		{name: "AV1 stands before HEVC where they tie", player: "file and hls, HEVC and AV1 HDR", film: surround + ", no keyframe index",
			options: []string{"live av1 hdr10 3840x2160", "live hevc hdr10 3840x2160", "live av1 hdr10 2560x1440", "live hevc hdr10 2560x1440",
				"live av1 hdr10 1920x1080", "live hevc hdr10 1920x1080", "live h264 sdr 1920x1080", "live h264 sdr 1280x720"},
			rejected: []string{"file: sound-not-played", "remux: no-keyframe-index"}, ranked: "listed-first"},
		{name: "a sound the player stopped on is converted", player: "silent on the film's sound", film: "SDR 1080p",
			options: []string{"audio-conversion sdr 1920x1080", "live h264 sdr 1920x1080"}, rejected: []string{"file: sound-not-played"}, ranked: "picture-copied"},
	} {
		t.Run(c.name, func(t *testing.T) {
			film, player := filmNamed(t, c.film), playerNamed(t, c.player)
			plan := planVersion(player, film.version, film.found, c.failures)
			options, rejected := described(plan)
			if !slices.Equal(options, c.options) || !slices.Equal(rejected, c.rejected) || plan.ranked != c.ranked {
				t.Errorf("the plan permits %q, rules out %q, ranked because %q;\nwant %q, %q, %q",
					options, rejected, plan.ranked, c.options, c.rejected, c.ranked)
			}
		})
	}
}

// A plan says what it leaves to a Play.
func TestAPlanSaysWhatItCannotKnow(t *testing.T) {
	const surround = "HDR10 4K HEVC with surround"
	for _, c := range []struct {
		name, player, film string
		failures           reencodeFailures
		want               []string
	}{
		{name: "Preview of a file", player: "file only", film: "SDR 1080p",
			want: []string{"track-picks", "data-cap"}},
		{name: "Preview of a conversion", player: "hls only, SDR 1080p", film: "SDR 1080p",
			want: []string{"track-picks", "data-cap", "capacity", "conversion-record", "prepared-rendition"}},
		{name: "Preview where only HDR is converted", player: "file and hls, HEVC HDR", film: surround,
			failures: reencodeFailures{failed: map[string]bool{"h264:sdr": true}},
			want:     []string{"track-picks", "data-cap", "capacity", "conversion-record", "prepared-rendition"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			film, player := filmNamed(t, c.film), playerNamed(t, c.player)
			if plan := planVersion(player, film.version, film.found, c.failures); !slices.Equal(plan.unknown, c.want) {
				t.Errorf("the plan cannot know %q; want %q", plan.unknown, c.want)
			}
		})
	}
}

// A plan names the sound of a copy as the conversion Play makes of it does.
func TestAPlanNamesTheSoundOfACopyAsPlaysConversionDoes(t *testing.T) {
	seen := map[deliveryKind]bool{}
	for _, player := range planPlayers() {
		for _, film := range planFilms() {
			device, version, found := player.device, film.version, film.found
			cut, why := device.copyFact(version, found)
			if why != "" {
				continue
			}
			converted, err := cut.conversion(device, version, found, device.soundToSend(version, found, trackPicks{}, cut.source.DefaultAudio(), 0), 0)
			if err != nil {
				t.Fatalf("%s / %s: the copy cannot be made: %v", player.name, film.name, err)
			}
			want := deliverRemux
			if converted.soundID != "" && converted.made.AudioCopy == "" {
				want = deliverAudio
			}
			if got := cut.soundKind(device, version, found); got != want {
				t.Errorf("%s / %s: the plan sends the sound by %s; Play's conversion by %s", player.name, film.name, got, want)
			}
			seen[want] = true
		}
	}
	if !seen[deliverRemux] || !seen[deliverAudio] {
		t.Errorf("the players and films make copies sent by %v: both a remux and an audio conversion are wanted", seen)
	}
}

// The reason a picture is ranked ahead names the criterion Play weighs the
// pictures by, and a picture that ties or is behind has none.
func TestThePictureAheadNamesTheCriterionThatPutsItThere(t *testing.T) {
	for _, c := range []struct {
		name        string
		left, right delivered
		want        string
	}{
		{"a re-encode at 4x pixel area beats the film's own picture", delivered{pixels: 400}, delivered{kept: true, pixels: 100}, "higher-fidelity-reencode"},
		{"the film's own picture beats a marginally larger re-encode", delivered{kept: true, pixels: 100}, delivered{pixels: 225}, "marginal-fidelity"},
		{"the film's own picture beats a same-size re-encode", delivered{kept: true, pixels: 100}, delivered{pixels: 100}, "kept-picture"},
		{"a starved re-encode defers to the film's own picture", delivered{kept: true, pixels: 100, sourceBitRate: 15_000_000}, delivered{pixels: 400, sourceBitRate: 5_000_000}, "uncertain-fidelity"},
		{"HDR, though the other is larger", delivered{hdr: true, pixels: 100}, delivered{pixels: 400}, "hdr-before-sdr"},
		{"the larger picture", delivered{pixels: 400}, delivered{pixels: 100}, "larger-picture"},
		{"the file as it is", delivered{kept: true, pixels: 100, asStored: true}, delivered{kept: true, pixels: 100}, "file-as-it-is"},
		{"a tie", delivered{pixels: 100}, delivered{pixels: 100}, ""},
		{"behind", delivered{pixels: 100}, delivered{pixels: 400}, ""},
	} {
		if got := c.left.decidedBy(c.right); got != c.want {
			t.Errorf("%s: ranked by %q; want %q", c.name, got, c.want)
		}
		if ahead := c.left.compare(c.right) < 0; ahead != (c.want != "") {
			t.Errorf("%s: compare puts it ahead: %v; the criterion is %q", c.name, ahead, c.want)
		}
	}
}
