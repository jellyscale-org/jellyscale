package transcode

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// copyOf is a checked copy of a version whose picture is the one given, with one stereo AAC track.
func copyOf(picture media.Picture) collection.Copy {
	picture.Index, picture.FrameRate = 0, 24
	return collection.Copy{ID: "0b7a1c2d-0000-4000-8000-000000000001", VersionID: "0b7a1c2d-0000-4000-8000-000000000002",
		Token: "etag-1", Size: 4 << 30, Container: "matroska",
		Reading: media.Reading{Picture: &picture, Tracks: []media.Track{{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, Default: true}}}}
}

var (
	uhdHDR  = media.Picture{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, Transfer: "smpte2084"}
	uhdSDR  = media.Picture{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10}
	hdHDR   = media.Picture{Codec: "hevc", Width: 1920, Height: 1080, BitDepth: 10, Transfer: "smpte2084"}
	hdSDR   = media.Picture{Codec: "h264", Width: 1920, Height: 1080, BitDepth: 8}
	dvAlone = media.Picture{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, Transfer: "smpte2084",
		DolbyVision: &media.DolbyVision{Profile: 5, Compatibility: 0}}
	dvFiveCompat = media.Picture{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, Transfer: "smpte2084",
		DolbyVision: &media.DolbyVision{Profile: 5, Compatibility: 1}}
)

const tenMinutes = 10 * 60 * 1000 * 10_000

// Only a 4K or HDR version is prepared, as a 1080p SDR H.264 rendition; a version already at 1080p in standard
// range, a Dolby Vision picture with no base layer of its own and a length the reading did not measure are not.
func TestOnly4KAndHDRVersionsArePrepared(t *testing.T) {
	for name, c := range map[string]struct {
		picture  media.Picture
		measured bool
		want     bool
	}{
		"4K HDR":                         {uhdHDR, true, true},
		"4K SDR":                         {uhdSDR, true, true},
		"1080p HDR":                      {hdHDR, true, true},
		"1080p SDR":                      {hdSDR, true, false},
		"Dolby Vision only":              {dvAlone, true, false},
		"Dolby Vision profile 5 compat1": {dvFiveCompat, true, false},
		"length estimated":               {uhdHDR, false, false},
	} {
		made, ok := PreparedSpec("0b7a1c2d-0000-4000-8000-000000000002", copyOf(c.picture), tenMinutes, c.measured)
		if ok != c.want {
			t.Errorf("%s: prepared %v, want %v (%+v)", name, ok, c.want, made)
			continue
		}
		if !ok {
			continue
		}
		if !made.Prepared || made.Copy || made.Width > 1920 || made.Height > 1080 || made.Level <= 0 || made.LengthMs != 10*60*1000 {
			t.Errorf("%s: the rendition is not a 1080p re-encode of the film's length: %+v", name, made)
		}
		if (c.picture.Transfer != "") != (made.ToneMap != "") {
			t.Errorf("%s: tone map %q for a picture of transfer %q", name, made.ToneMap, c.picture.Transfer)
		}
	}
}

// The rendition's hash names the file's version, so a changed file's rendition is another one, and it is never the
// hash of a live re-encode of the same picture, whose bytes differ. Its length is no part of it.
func TestAPreparedRenditionsHashNamesTheFileAndIsItsOwn(t *testing.T) {
	made, _ := PreparedSpec("v", copyOf(uhdHDR), tenMinutes, true)
	longer, _ := PreparedSpec("v", copyOf(uhdHDR), 2*tenMinutes, true)
	changed := copyOf(uhdHDR)
	changed.Token = "etag-2"
	other, _ := PreparedSpec("v", changed, tenMinutes, true)
	live := made
	live.Prepared = false
	if made.Hash() != longer.Hash() {
		t.Errorf("the length changed the hash")
	}
	if made.Hash() == other.Hash() {
		t.Errorf("a changed file has the same rendition")
	}
	if made.Hash() == live.Hash() {
		t.Errorf("the rendition shares a live re-encode's hash")
	}
}

// A prepared rendition is encoded with the slower preset and lower CRF its picture was measured at; a live re-encode
// of the same picture keeps veryfast at CRF 23.
func TestAPreparedRenditionTakesItsPresetAndCRF(t *testing.T) {
	atZero.shim(t)
	made, _ := PreparedSpec("v", copyOf(uhdHDR), tenMinutes, true)
	live := made
	live.Prepared = false
	for _, c := range []struct {
		spec        playback.Spec
		preset, crf string
	}{{made, playback.PreparedPreset, playback.PreparedCRF}, {live, "veryfast", "23"}} {
		cmd, err := callCommand(context.Background(), "/media/film.mkv", c.spec, 0, t.TempDir(), "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := option(cmd.Args, "-preset"); got != c.preset {
			t.Errorf("prepared %v: preset %q, want %q", c.spec.Prepared, got, c.preset)
		}
		if got := option(cmd.Args, "-crf"); got != c.crf {
			t.Errorf("prepared %v: crf %q, want %q", c.spec.Prepared, got, c.crf)
		}
	}
	if made.Cost() <= live.Cost() {
		t.Errorf("the slower preset costs %v, no more than veryfast's %v", made.Cost(), live.Cost())
	}
}

// A prepare job never needs more than a whole worker, so a worker that is free makes it, however small; it never
// fits beside a job the worker runs, and a viewer's job needs what it costs.
func TestAPrepareJobNeedsAtMostAWholeWorker(t *testing.T) {
	made, _ := PreparedSpec("v", copyOf(uhdHDR), tenMinutes, true)
	prepare := capJob{Cost: made.Cost(), Helper: true, Prepare: true}
	viewer := capJob{Cost: made.Cost()}
	if made.Cost() <= 2 {
		t.Fatalf("the rendition costs %v: the test needs one that costs more than the worker has", made.Cost())
	}
	l := newLedger([]capNode{{ID: "w", Cores: 2, Start: 2}}, nil, func(capJob) bool { return true })
	if l.fits("w", viewer) {
		t.Errorf("a viewer's job of %v cores fits on 2", viewer.Cost)
	}
	if !l.fits("w", prepare) {
		t.Errorf("a prepare job does not fit on a free worker")
	}
	busy := newLedger([]capNode{{ID: "w", Cores: 2, Start: 2}}, []capJob{{Worker: "w", Cost: 0.5}}, func(capJob) bool { return true })
	if busy.fits("w", prepare) {
		t.Errorf("a prepare job fits beside a running job")
	}
	// Even on a large worker with plenty of free cores beside a cheap viewer job, a prepare job requires an idle worker.
	largeNodes := []capNode{{ID: "big", Cores: 8, Start: 8}}
	largeBusy := newLedger(largeNodes, []capJob{{Worker: "big", Cost: playback.CopyCost, Copy: true}}, func(capJob) bool { return true })
	if largeBusy.fits("big", prepare) {
		t.Errorf("a prepare job fits on an 8-core worker running a copy")
	}
	w := &Worker{ID: "big"}
	// A queued viewer job on a lone idle worker also bars mayClaim from taking a prepare job.
	queuedJobs := []capJob{{ID: 1, Cost: 0.8}, {ID: 2, Cost: made.Cost(), Helper: true, Prepare: true}}
	idleMine := newLedger(largeNodes, queuedJobs, func(j capJob) bool { return j.Worker == w.ID })
	if w.mayClaim(idleMine, largeNodes, queuedJobs, queuedJobs[1]) {
		t.Errorf("mayClaim took a prepare job on a lone worker while a viewer job was queued")
	}
	// With a second idle worker, one holds the queued viewer job and the other may claim the prepare job.
	twoNodes := []capNode{{ID: "a", Cores: 8, Start: 8}, {ID: "b", Cores: 8, Start: 8}}
	wb := &Worker{ID: "b"}
	bMine := newLedger(twoNodes, queuedJobs, func(j capJob) bool { return j.Worker == wb.ID })
	if !wb.mayClaim(bMine, twoNodes, queuedJobs, queuedJobs[1]) {
		t.Errorf("mayClaim refused a prepare job on a second idle worker")
	}
}

// The rendition's sound is the one Play sends a phone or a browser: a stereo AAC default track as it is, any other
// converted to stereo AAC.
func TestARenditionsSoundIsWhatAPhoneIsSent(t *testing.T) {
	aac := copyOf(uhdHDR)
	surround := copyOf(uhdHDR)
	surround.Reading.Tracks = []media.Track{{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, Default: true}}
	for name, c := range map[string]struct {
		found collection.Copy
		copy  string
	}{"stereo AAC": {aac, "aac"}, "5.1 AC-3": {surround, ""}} {
		made, ok := PreparedSpec("v", c.found, tenMinutes, true)
		if !ok {
			t.Fatalf("%s: not prepared", name)
		}
		if made.AudioCopy != c.copy || c.copy == "" && made.AudioBitrate != preparedAudioBitrate {
			t.Errorf("%s: sound copied %q at %d, want copied %q", name, made.AudioCopy, made.AudioBitrate, c.copy)
		}
	}
}

// A prepared rendition is made for every in-file audio track, with that track's sound as stereo AAC: copied when it
// is already stereo AAC and converted otherwise. Each track has its own spec hash, and a track the file does not
// hold has no rendition.
func TestAPreparedRenditionSoundsLikeEachInFileAudioTrack(t *testing.T) {
	found := copyOf(uhdHDR)
	found.Reading.Tracks = []media.Track{
		{Index: 1, Kind: "audio", Codec: "ac3", Channels: 6, Default: true},
		{Index: 2, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, BitRate: 128_000, Language: "fra"},
		{Index: 3, Kind: "audio", Codec: "flac", Channels: 6, Language: "deu"},
		{Index: 4, Kind: "subtitle", Codec: "subrip", Text: true},
	}
	if got := preparedAudioIndexes(found); !slices.Equal(got, []int{1, 2, 3}) {
		t.Errorf("prepared audio indexes = %v, want default then every audio track [1 2 3]", got)
	}
	defaultRendition, ok := PreparedSpec("v", found, tenMinutes, true)
	if !ok {
		t.Fatal("the default track has no rendition")
	}
	hashes := map[string]string{}
	for _, c := range []struct {
		name      string
		index     int
		copyCodec string
		bitrate   int64
		want      bool
	}{
		{"default 5.1 AC-3", 1, "", preparedAudioBitrate, true},
		{"stereo AAC French", 2, "aac", 128_000, true},
		{"5.1 FLAC", 3, "", preparedAudioBitrate, true},
		{"not an audio track", 4, "", 0, false},
		{"missing track", 9, "", 0, false},
	} {
		made, ok := PreparedSpecForAudio("v", found, tenMinutes, true, c.index)
		if ok != c.want {
			t.Errorf("%s: prepared %v, want %v", c.name, ok, c.want)
			continue
		}
		if !ok {
			continue
		}
		if made.AudioIndex != c.index || made.AudioCopy != c.copyCodec || made.AudioBitrate != c.bitrate || !made.Prepared {
			t.Errorf("%s: audio index %d copied %q at %d (prepared %v), want index %d copied %q at %d",
				c.name, made.AudioIndex, made.AudioCopy, made.AudioBitrate, made.Prepared, c.index, c.copyCodec, c.bitrate)
		}
		if other, seen := hashes[made.Hash()]; seen {
			t.Errorf("%s shares its hash with %s", c.name, other)
		}
		hashes[made.Hash()] = c.name
	}
	explicitDefault, _ := PreparedSpecForAudio("v", found, tenMinutes, true, 1)
	if explicitDefault.Hash() != defaultRendition.Hash() {
		t.Error("the default track's explicit rendition differs from PreparedSpec's default")
	}
}

// A prepare job's ffmpeg runs under nice at the lowest priority, with its own arguments unchanged.
func TestAPrepareJobsFFmpegRunsAtTheLowestPriority(t *testing.T) {
	cmd := exec.Command("ffmpeg", "-i", "film.mkv", "out.mp4")
	path := cmd.Path
	if !lowest(cmd) {
		t.Fatal("nice was not found")
	}
	if want := []string{"nice", "-n", "19", path, "-i", "film.mkv", "out.mp4"}; !slices.Equal(cmd.Args, want) {
		t.Errorf("arguments %q, want %q", cmd.Args, want)
	}
	if filepath.Base(cmd.Path) != "nice" {
		t.Errorf("runs %s, want nice", cmd.Path)
	}
}

func TestMissingPreparedKey(t *testing.T) {
	hash := "0123456789abcdef0123456789abcdef"
	full := func(gen, segments int) *specUse {
		u := &specUse{hash: hash, generation: gen}
		u.objects = append(u.objects, storedPiece{Object: store.Object{Key: pieceKey(hash, gen, -1), Size: 100}, generation: gen})
		for i := range segments {
			u.objects = append(u.objects, storedPiece{Object: store.Object{Key: pieceKey(hash, gen, i), Size: 200}, generation: gen})
		}
		return u
	}

	if got := missingPreparedKey(full(0, 3), hash, 0, 3); got != "" {
		t.Errorf("complete gen 0: missing %q, want empty", got)
	}
	if got := missingPreparedKey(full(2, 3), hash, 2, 3); got != "" {
		t.Errorf("complete gen 2: missing %q, want empty", got)
	}
	if got := missingPreparedKey(nil, hash, 0, 3); got != pieceKey(hash, 0, -1) {
		t.Errorf("nil specUse: missing %q, want init key", got)
	}
	noInit := full(0, 3)
	noInit.objects = noInit.objects[1:]
	if got := missingPreparedKey(noInit, hash, 0, 3); got != pieceKey(hash, 0, -1) {
		t.Errorf("missing init: got %q, want %q", got, pieceKey(hash, 0, -1))
	}
	noMid := full(1, 3)
	noMid.objects = append(noMid.objects[:2], noMid.objects[3:]...)
	if got := missingPreparedKey(noMid, hash, 1, 3); got != pieceKey(hash, 1, 1) {
		t.Errorf("missing segment 1: got %q, want %q", got, pieceKey(hash, 1, 1))
	}
	zeroByte := full(0, 3)
	zeroByte.objects[3].Size = 0
	if got := missingPreparedKey(zeroByte, hash, 0, 3); got != pieceKey(hash, 0, 2) {
		t.Errorf("zero-byte segment 2: got %q, want %q", got, pieceKey(hash, 0, 2))
	}
	wrongGen := full(0, 3)
	if got := missingPreparedKey(wrongGen, hash, 1, 3); got != pieceKey(hash, 1, -1) {
		t.Errorf("wrong generation: got %q, want %q", got, pieceKey(hash, 1, -1))
	}
}

// PreparedHDRSpecForAudio yields a 10-bit HDR prepared spec (capped at source
// resolution and at most 3840x2160) only for PQ/HLG HDR sources (including
// HDR10+ and compatible Dolby Vision), never for SDR (including 4K SDR or
// 10-bit BT.709 SDR), DV profile 5, or unmeasured lengths.
func TestPreparedHDRSpecCoversOnlyPQAndHLGSources(t *testing.T) {
	uhdHLG := media.Picture{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, Transfer: "arib-std-b67"}
	uhdScopePQ := media.Picture{Codec: "hevc", Width: 3840, Height: 1606, BitDepth: 10, Transfer: "smpte2084"}
	sdr10 := media.Picture{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, Transfer: "bt709"}
	dv81 := media.Picture{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10, Transfer: "smpte2084",
		DolbyVision: &media.DolbyVision{Profile: 8, Compatibility: 1}}

	for name, tc := range map[string]struct {
		picture  media.Picture
		measured bool
		want     bool
		wantW    int
		wantH    int
		wantHDR  string
	}{
		"4K PQ":             {uhdHDR, true, true, 3840, 2160, playback.PQ},
		"4K HLG":            {uhdHLG, true, true, 3840, 2160, playback.HLG},
		"4K scope PQ":       {uhdScopePQ, true, true, 3840, 1606, playback.PQ},
		"1080p PQ":          {hdHDR, true, true, 1920, 1080, playback.PQ},
		"DV 8.1 PQ":         {dv81, true, true, 3840, 2160, playback.PQ},
		"4K SDR excluded":   {uhdSDR, true, false, 0, 0, ""},
		"10-bit SDR":        {sdr10, true, false, 0, 0, ""},
		"1080p SDR":         {hdSDR, true, false, 0, 0, ""},
		"Dolby Vision only": {dvAlone, true, false, 0, 0, ""},
		"length estimated":  {uhdHDR, false, false, 0, 0, ""},
	} {
		for _, codec := range []string{"av1", "hevc"} {
			t.Run(name+"/"+codec, func(t *testing.T) {
				made, ok := PreparedHDRSpec("0b7a1c2d-0000-4000-8000-000000000002", copyOf(tc.picture), tenMinutes, tc.measured, codec)
				if ok != tc.want {
					t.Fatalf("PreparedHDRSpec = %v, want %v (%+v)", ok, tc.want, made)
				}
				if !ok {
					return
				}
				if !made.Prepared || !made.HDRReencode() || made.ToneMap != "" || made.Copy ||
					made.VideoCodec != codec || made.HDR != tc.wantHDR ||
					made.Width != tc.wantW || made.Height != tc.wantH ||
					made.VideoBitrate != int64(tc.wantW)*int64(tc.wantH)*playback.HDRBitsPerPixel ||
					made.LengthMs != 10*60*1000 {
					t.Errorf("unexpected prepared HDR spec: %+v", made)
				}
				live := made
				live.Prepared = false
				if made.Hash() == live.Hash() {
					t.Error("prepared HDR shares hash with live HDR")
				}
				if sdr, ok := PreparedSpec("0b7a1c2d-0000-4000-8000-000000000002", copyOf(tc.picture), tenMinutes, tc.measured); ok && sdr.Hash() == made.Hash() {
					t.Error("prepared HDR shares hash with prepared SDR")
				}
				if made.Cost() <= live.Cost() {
					t.Errorf("prepared HDR cost %v <= live %v", made.Cost(), live.Cost())
				}
			})
		}
	}
	if _, ok := PreparedHDRSpec("v", copyOf(uhdHDR), tenMinutes, true, "h264"); ok {
		t.Error("PreparedHDRSpec accepted h264 codec")
	}
}

func TestPreparedVideoAndAudioSpecs(t *testing.T) {
	atZero.shim(t)
	zero := int64(0)
	priming := int64(-213_330) // -21.333 ms AAC priming frame produced by ffmpeg
	late := int64(500_000)     // 50 ms, beyond one AAC frame at 48 kHz
	orig := true
	found := copyOf(uhdHDR)
	found.Reading.Tracks = []media.Track{
		{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, BitRate: 128_000, Default: true, StartTicks: &zero},
		{Index: 2, Kind: "audio", Codec: "ac3", Channels: 6, SampleRate: 48000, BitRate: 448_000, Original: &orig, StartTicks: &zero},
		{Index: 3, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, BitRate: 128_000, StartTicks: &late},
		{Index: 4, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, BitRate: 128_000},
		{Index: 5, Kind: "audio", Codec: "ac3", Channels: 6, Commentary: true, Original: &orig, StartTicks: &zero},
		{Index: 6, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, BitRate: 128_000, StartTicks: &priming},
	}

	video, ok := PreparedVideoSpec("0b7a1c2d-0000-4000-8000-000000000002", found, tenMinutes, true)
	if !ok {
		t.Fatal("PreparedVideoSpec returned false for 4K HDR copy")
	}
	if !video.Prepared || video.AudioOnly || video.AudioIndex != -1 || video.AudioBitrate != 0 || video.AudioCopy != "" || video.AudioEncode != "" {
		t.Fatalf("unexpected prepared video spec: %+v", video)
	}
	combined, _ := PreparedSpec("0b7a1c2d-0000-4000-8000-000000000002", found, tenMinutes, true)
	if video.Hash() == combined.Hash() {
		t.Error("prepared video-only spec must not collide with combined prepared spec")
	}
	liveVideo := video
	liveVideo.Prepared = false
	if video.Hash() == liveVideo.Hash() {
		t.Error("prepared video-only spec must not collide with live video-only spec")
	}
	cmd, err := callCommand(context.Background(), "/media/film.mkv", video, 0, t.TempDir(), "", nil)
	if err != nil {
		t.Fatalf("callCommand(prepared video): %v", err)
	}
	args := cmd.Args
	if i := slices.Index(args, "-preset"); i < 0 || args[i+1] != playback.PreparedPreset {
		t.Errorf("prepared video preset missing or wrong in %v", args)
	}
	if i := slices.Index(args, "-crf"); i < 0 || args[i+1] != playback.PreparedCRF {
		t.Errorf("prepared video crf missing or wrong in %v", args)
	}
	if slices.Contains(args, "-c:a") {
		t.Errorf("prepared video command should have no audio flags: %v", args)
	}

	// Only default (1) and non-special marked original (2) are proactively selected.
	if got := preparedDefaultAudioIndexes(found); !slices.Equal(got, []int{1, 2}) {
		t.Errorf("preparedDefaultAudioIndexes = %v, want [1 2]", got)
	}

	for _, tc := range []struct {
		name      string
		index     int
		wantCopy  string
		wantEnc   string
		wantRate  int64
		wantExist bool
	}{
		{"aligned stereo AAC copies", 1, "aac", "", 128_000, true},
		{"AAC priming frame copies", 6, "aac", "", 128_000, true},
		{"AC-3 encodes stereo AAC", 2, "", "aac", preparedAudioBitrate, true},
		{"misaligned stereo AAC encodes", 3, "", "aac", preparedAudioBitrate, true},
		{"unknown startTicks stereo AAC encodes", 4, "", "aac", preparedAudioBitrate, true},
		{"missing track rejected", 99, "", "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, ok := PreparedAudioSpecForTrack("0b7a1c2d-0000-4000-8000-000000000002", found, tenMinutes, true, tc.index)
			if ok != tc.wantExist {
				t.Fatalf("ok = %v, want %v", ok, tc.wantExist)
			}
			if !ok {
				return
			}
			if !a.AudioOnly || a.AudioCopy != tc.wantCopy || a.AudioEncode != tc.wantEnc || a.AudioBitrate != tc.wantRate {
				t.Errorf("got audio spec %+v, want copy=%q enc=%q rate=%d", a, tc.wantCopy, tc.wantEnc, tc.wantRate)
			}
		})
	}

	// Storage ceilings: video-only omits audio; audio-only uses SoundBitrate (even for unknown-rate copy).
	if got := preparedCeiling(video); got != video.VideoBitrate/8*video.LengthMs/1000 {
		t.Errorf("video ceiling = %d, want %d", got, video.VideoBitrate/8*video.LengthMs/1000)
	}
	unknownCopy := playback.Spec{AudioOnly: true, AudioCopy: "aac", AudioBitrate: 0, AudioIndex: 1, LengthMs: 600_000}
	if got := preparedCeiling(unknownCopy); got <= 0 {
		t.Errorf("unknown-rate audio copy ceiling = %d, want > 0", got)
	}
}
