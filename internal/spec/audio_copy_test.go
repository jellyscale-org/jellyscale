package spec

import (
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// audioSource is an interlaced film with one audio track.
func audioSource(codec, profile string, channels int, bitrate int64) Source {
	source := film("mkv", "h264", "x")
	source.Streams[0].IsInterlaced = true
	source.Streams[1] = Stream{Index: 1, Type: "Audio", Codec: codec, Profile: profile, Channels: channels, BitRate: bitrate, IsDefault: true}
	return source
}

// A track is copied when the URL lists its codec, it has no more channels than the URL's limit, the master playlist
// can name it, and it takes no more than a quarter of the cap, which is the sum of the URL's video and audio
// bitrates. A spec made from the URL alone decides the same.
func TestAudioIsCopiedWhenTheURLListsItAndTheCapHoldsIt(t *testing.T) {
	type client struct {
		codecs   []string
		channels int
	}
	chrome := client{[]string{"aac", "opus", "flac"}, 2}
	surround := client{[]string{"aac", "mp3", "ac3", "eac3", "flac", "opus"}, 6}
	tests := []struct {
		name   string
		client client
		source Source
		cap    int64 // The URL's video and audio bitrates, summed.
		audio  int64 // The URL's audio bitrate: the track's own when it is copied.
		copies bool
	}{
		{"aac stereo", chrome, audioSource("aac", "LC", 2, 128_000), Unlimited, 128_000, true},
		{"aac 5.1, the client takes two channels", chrome, audioSource("aac", "LC", 6, 384_000), Unlimited, 192_000, false},
		{"aac 5.1, the client takes six", surround, audioSource("aac", "LC", 6, 384_000), Unlimited, 384_000, true},
		{"he-aac", chrome, audioSource("aac", "HE-AAC", 2, 64_000), Unlimited, 64_000, true},
		{"aac main, which has no codec string", chrome, audioSource("aac", "Main", 2, 128_000), Unlimited, 192_000, false},
		{"opus", chrome, audioSource("opus", "", 2, 128_000), Unlimited, 128_000, true},
		{"flac", chrome, audioSource("flac", "", 2, 960_000), Unlimited, 960_000, true},
		{"ac3, which chrome does not list", chrome, audioSource("ac3", "", 2, 192_000), Unlimited, 192_000, false},
		{"ac3 in a list that has it", surround, audioSource("ac3", "", 6, 448_000), Unlimited, 448_000, true},
		{"eac3", surround, audioSource("eac3", "", 6, 448_000), Unlimited, 448_000, true},
		{"mp3, which only the ts profile of chrome lists", chrome, audioSource("mp3", "", 2, 192_000), Unlimited, 192_000, false},
		{"mp3 in a list that has it", surround, audioSource("mp3", "", 2, 192_000), Unlimited, 192_000, true},
		{"truehd, which no list can name", surround, audioSource("truehd", "", 6, 4_000_000), Unlimited, 192_000, false},
		{"a track that fits a quarter of the cap", chrome, audioSource("aac", "LC", 2, 128_000), 2_000_000, 128_000, true},
		{"a track over a quarter of the cap", chrome, audioSource("aac", "LC", 2, 128_000), 400_000, 80_000, false},
		{"flac under an 8 Mbps cap", chrome, audioSource("flac", "", 2, 960_000), 8_000_000, 960_000, true},
		{"flac under a 3 Mbps cap", chrome, audioSource("flac", "", 2, 960_000), 3_000_000, 192_000, false},
		{"track below the URL's floor", chrome, audioSource("aac", "LC", 1, 24_000), 8_000_000, 32_000, true},
		{"track above what the URL can say", chrome, audioSource("flac", "", 2, 20_000_000), 100_000_000, 192_000, false},
		{"unknown bitrate at Auto", chrome, audioSource("aac", "LC", 2, 0), Unlimited, 6_000_000, true},
		{"unknown bitrate under a 8 Mbps cap", chrome, audioSource("aac", "LC", 2, 0), 8_000_000, 192_000, false},
		{"unknown bitrate under a 24 Mbps cap", chrome, audioSource("aac", "LC", 2, 0), 24_000_000, 6_000_000, true},
		{"unknown bitrate under a measured Auto of 1.4 Gbps", chrome, audioSource("aac", "LC", 2, 0), 1_440_987_881, 6_000_000, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			source := test.source
			params := Params{SourceID: sourceID, PlaySessionID: "abc", AudioIndex: 1, AudioCodecs: test.client.codecs, MaxAudioChannels: test.client.channels,
				VideoBitrate: test.cap - test.audio, AudioBitrate: test.audio}
			stream, copied := source.copyAudio(params)
			if copied != test.copies {
				t.Fatalf("copy %v, want %v", copied, test.copies)
			}
			query, err := parseQuery(Query(params, "tok", "etag"), source)
			if err != nil {
				t.Fatal(err)
			}
			spec, err := NewSpec("11111111-2222-3333-4444-555555555555", query, source)
			if err != nil {
				t.Fatal(err)
			}
			if (spec.AudioCopy != "") != test.copies {
				t.Fatalf("spec copies %q, want a copy %v", spec.AudioCopy, test.copies)
			}
			if test.copies && (spec.AudioBitrate != stream.BitRate || spec.AudioCopy != stream.Codec) {
				t.Errorf("spec %+v", spec)
			}
		})
	}
}

// parseQuery reads a URL as a stream request does, with the keys lower case.
func parseQuery(raw string, source Source) (Params, error) {
	values, err := url.ParseQuery(raw)
	if err != nil {
		return Params{}, err
	}
	lower := url.Values{}
	for key, v := range values {
		lower[strings.ToLower(key)] = v
	}
	return ParseParams(lower, source)
}

func TestAudioCopyIsInTheHashAndOnlyThere(t *testing.T) {
	source := audioSource("aac", "LC", 2, 128_000)
	spec := func(query string) Spec {
		p, err := params(t, "mediasourceid="+sourceID+"&playsessionid=abc&"+query, source)
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewSpec("11111111-2222-3333-4444-555555555555", p, source)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	encoded, copied := spec(""), spec("audiocodec=aac,flac")
	if encoded.AudioCopy != "" || copied.AudioCopy != "aac" {
		t.Fatalf("specs %+v %+v", encoded, copied)
	}
	if encoded.Hash() == copied.Hash() {
		t.Error("a copied track and an encoded one must not share segments")
	}
	// A cap that changes nothing about the track doesn't make new segments.
	if copied.Hash() != spec("audiocodec=aac&audiobitrate=999999&videobitrate=2147291647").Hash() {
		t.Error("the URL's audio bitrate must not key a copy")
	}
	// Codecs of the same name family don't collide.
	ac3, eac3 := Spec{AudioCopy: "ac3"}, Spec{AudioCopy: "eac3"}
	if ac3.Hash() == eac3.Hash() {
		t.Error("ac3 and eac3 share a hash")
	}
	// A spec with no copied audio hashes only its own fields and OutputVersion,
	// pinned so that a change to the hash is never an accident. OutputVersion 9
	// (a restart of a TS, or of a film whose picture starts late, cut where a run from the start cuts) changed it
	// again, 8 (a restart's later segments cut where a run from the start cuts them) before it, 7
	// (the 10-bit fallback of an HDR copy) before it, 5
	// changed it for copy fallback re-encodes (DOMAINS 45), 4 for one encoder
	// thread and chunks (DOMAINS 58), and 3 for the restart cut (DOMAINS 24).
	// 17 (a copy that keeps its Dolby Vision carries its configuration box) before it,
	// 18 (prepared 10-bit HDR re-encodes with per-encoder prepared preset/CRF) changed it last.
	if got, want := (Spec{Item: "i", Source: "s", ETag: "e", AudioIndex: 1, VideoBitrate: 1, AudioBitrate: 2, Width: 3, Height: 4}).Hash(), "4b32c3eaf82a01892e79c12b5793c8c2"; got != want {
		t.Errorf("hash %s, want %s", got, want)
	}
}

// A copied video copies its audio too when the URL lists the track's codec
// and re-encodes it when the URL lists none; that video copy keeps
// the hash it had before audio could be copied.
func TestVideoCopyCopiesTheAudioTheURLLists(t *testing.T) {
	source := copyable("mkv", "aac")
	source.Streams[1].Profile, source.Streams[1].BitRate = "LC", 128_000
	p, err := params(t, "mediasourceid="+sourceID+"&playsessionid=abc&videocodec=copy&audiocodec=aac,flac", source)
	if err != nil {
		t.Fatal(err)
	}
	spec, err := NewSpec("11111111-2222-3333-4444-555555555555", p, source)
	if err != nil {
		t.Fatal(err)
	}
	if !spec.Copy || spec.AudioCopy != "aac" {
		t.Fatalf("spec %+v", spec)
	}
	without, _ := params(t, "mediasourceid="+sourceID+"&playsessionid=abc&videocodec=copy", source)
	plain, _ := NewSpec("11111111-2222-3333-4444-555555555555", without, source)
	if !plain.Copy || plain.AudioCopy != "" {
		t.Fatalf("with no audio list the audio is re-encoded: %+v", plain)
	}
	if spec.Hash() == plain.Hash() {
		t.Error("copying both streams must be its own output, apart from a video copy")
	}
	if !strings.Contains(Master(spec, source, "q"), `,mp4a.40.2"`) {
		t.Error("the copied audio is AAC LC")
	}
}

func TestMasterNamesTheCopiedAudio(t *testing.T) {
	for _, c := range []struct {
		codec, profile, want string
	}{
		{"aac", "LC", "mp4a.40.2"}, {"aac", "HE-AAC", "mp4a.40.5"}, {"aac", "HE-AACv2", "mp4a.40.29"}, {"mp3", "", "mp4a.6B"},
		{"ac3", "", "ac-3"}, {"eac3", "", "ec-3"}, {"opus", "", "Opus"}, {"flac", "", "fLaC"},
	} {
		source := audioSource(c.codec, c.profile, 2, 128_000)
		p := Params{SourceID: sourceID, AudioIndex: 1, AudioCodecs: []string{c.codec}, MaxAudioChannels: 2, VideoBitrate: Unlimited - 192_000, AudioBitrate: 192_000}
		spec, err := NewSpec("11111111-2222-3333-4444-555555555555", p, source)
		if err != nil {
			t.Fatal(err)
		}
		if master := Master(spec, source, "q"); !strings.Contains(master, `,`+c.want+`"`) {
			t.Errorf("%s: %s", c.codec, master)
		}
	}
	// An encoded track is AAC LC whatever the source was.
	source := audioSource("ac3", "", 2, 192_000)
	spec, _ := NewSpec("11111111-2222-3333-4444-555555555555", Params{SourceID: sourceID, AudioIndex: 1, AudioCodecs: []string{"aac"}, MaxAudioChannels: 2, VideoBitrate: 1_000_000, AudioBitrate: 192_000}, source)
	if !strings.Contains(Master(spec, source, "q"), `,mp4a.40.2"`) {
		t.Error("an encoded track is AAC")
	}
}

// Only codecs that can be copied get through from the URL, and the channel
// limit is a small integer.
func TestAudioCodecListIsWhitelisted(t *testing.T) {
	if got := AudioCodecList("AAC, flac,aac,truehd;-i x,opus,,mp2"); !reflect.DeepEqual(got, []string{"aac", "flac", "opus"}) {
		t.Errorf("got %v", got)
	}
	source := audioSource("aac", "LC", 2, 128_000)
	if p, err := params(t, "mediasourceid="+sourceID+"&playsessionid=abc&audiobitrate=13000000", source); err == nil {
		t.Errorf("accepted %+v", p)
	}
	// A channel limit that is out of range or not a number is the default.
	for _, q := range []string{"", "transcodingmaxaudiochannels=0", "transcodingmaxaudiochannels=9", "transcodingmaxaudiochannels=-1", "transcodingmaxaudiochannels=2%3B-i", "transcodingmaxaudiochannels=x"} {
		p, err := params(t, "mediasourceid="+sourceID+"&playsessionid=abc&"+q, source)
		if err != nil || p.MaxAudioChannels != 2 {
			t.Errorf("%q: %+v %v", q, p, err)
		}
	}
	if p, _ := params(t, "mediasourceid="+sourceID+"&playsessionid=abc&transcodingmaxaudiochannels=6", source); p.MaxAudioChannels != 6 {
		t.Errorf("six channels read as %d", p.MaxAudioChannels)
	}
	// A URL that edits the list can only ask for what the source is and the limits allow.
	p, _ := params(t, "mediasourceid="+sourceID+"&playsessionid=abc&audiocodec=flac,aac&transcodingmaxaudiochannels=1", audioSource("aac", "LC", 2, 128_000))
	if spec, _ := NewSpec("11111111-2222-3333-4444-555555555555", p, audioSource("aac", "LC", 2, 128_000)); spec.AudioCopy != "" {
		t.Error("two channels over a limit of one were copied")
	}
	// A copied bitrate above the encoder's ceiling is no reason to ask the encoder for it.
	big := audioSource("ac3", "", 2, 192_000)
	p, _ = params(t, "mediasourceid="+sourceID+"&playsessionid=abc&audiobitrate=900000", big)
	if spec, _ := NewSpec("11111111-2222-3333-4444-555555555555", p, big); spec.AudioBitrate != MaxAudioBitrate {
		t.Errorf("encoded audio bitrate %d", spec.AudioBitrate)
	}
}

// The URL carries the client's audio list with plain commas and the channel
// limit, as Jellyfin's does, and the list round trips.
func TestQueryCarriesTheAudioList(t *testing.T) {
	source := audioSource("aac", "LC", 2, 128_000)
	p := Params{SourceID: sourceID, PlaySessionID: "abc", AudioIndex: 1, AudioCodecs: []string{"aac", "opus", "flac"}, MaxAudioChannels: 6, VideoBitrate: 1_000_000, AudioBitrate: 128_000}
	query := Query(p, "tok", "etag")
	if !strings.Contains(query, "&AudioCodec=aac,opus,flac&") || !strings.Contains(query, "&TranscodingMaxAudioChannels=6&") {
		t.Fatalf("query: %s", query)
	}
	back, err := parseQuery(query, source)
	if err != nil || !reflect.DeepEqual(back.AudioCodecs, p.AudioCodecs) || back.MaxAudioChannels != 6 {
		t.Errorf("round trip: %+v %v", back, err)
	}
}

// A copied track whose file doesn't say its bitrate counts as 6 Mbps in the
// master's BANDWIDTH, as it did for the cap.
func TestMasterBandwidthCountsAnUnknownCopiedTrack(t *testing.T) {
	for bitrate, want := range map[int64]int64{0: unknownAudioBitrate, 128_000: 128_000} {
		source := audioSource("aac", "LC", 2, bitrate)
		spec, err := NewSpec("11111111-2222-3333-4444-555555555555", Params{SourceID: sourceID, AudioIndex: 1, AudioCodecs: []string{"aac"}, MaxAudioChannels: 2, VideoBitrate: 100_000_000, AudioBitrate: 192_000}, source)
		if err != nil || spec.AudioCopy == "" {
			t.Fatalf("%+v %v", spec, err)
		}
		want += spec.VideoBitrate
		if master := Master(spec, source, "q"); !strings.Contains(master, "BANDWIDTH="+strconv.FormatInt(want, 10)+",") {
			t.Errorf("bitrate %d: want BANDWIDTH %d: %s", bitrate, want, master)
		}
	}
}

// The quarter-of-the-cap rule is deliberate (DOMAINS 52): a track of exactly a
// quarter copies, one bit more is encoded.
func TestAudioCopyQuarterOfTheCapBoundary(t *testing.T) {
	for _, c := range []struct {
		bitrate int64
		copies  bool
	}{{500_000, true}, {500_001, false}} {
		source := audioSource("flac", "", 2, c.bitrate)
		p := Params{AudioIndex: 1, AudioCodecs: []string{"flac"}, MaxAudioChannels: 2, VideoBitrate: 1_500_000, AudioBitrate: 500_000}
		if _, ok := source.copyAudio(p); ok != c.copies {
			t.Errorf("%d bits in a cap of 2 Mbps: copy %v, want %v", c.bitrate, ok, c.copies)
		}
	}
}
