package playback

import (
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// preparedCopy is an opted-in 4K HDR copy with one stereo AAC default track, at a length the reading measured.
func preparedCopy(height int, transfer string) (collection.Version, collection.Copy, int64, spec.Spec) {
	version := collection.Version{ID: "11111111-2222-3333-4444-555555555555", State: "read", LengthMs: ptrMs(9000)}
	picture := &media.Picture{Index: 0, Codec: "hevc", Width: height * 16 / 9, Height: height, FrameRate: 24,
		Transfer: transfer, BitRate: 20_000_000}
	found := collection.Copy{ID: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee", VersionID: version.ID, Location: "films",
		Container: "mp4", Token: "etag", Size: 1000,
		Reading: media.Reading{Picture: picture, Tracks: []media.Track{
			{Index: 1, Kind: "audio", Codec: "aac", Channels: 2, Default: true},
		}}}
	lengthTicks := int64(9000) * ticksPerMs
	rendition, _ := transcode.PreparedSpec(version.ID, found, lengthTicks, true)
	return version, found, lengthTicks, rendition
}

func ptrMs(ms int64) *int64 { return &ms }

func aacDevice() Device {
	return Device{Delivery: []string{"file", "hls"},
		HLS: &HLSCapability{Audio: []AudioCapability{{Codec: "aac", MaxChannels: 2}}}}
}

// A version Play must not prepare stays on the live conversion: a cap the rendition's rate is over, a picture the
// engine never prepares, an explicit pick of another track, a device that cannot play stereo AAC, and a live spec that
// does not hash to the rendition.
func TestOnDemandPreparedIsOfferedOnlyForEligibleVersions(t *testing.T) {
	version, found, lengthTicks, rendition := preparedCopy(2160, "smpte2084")
	if rendition.Hash() == "" {
		t.Fatal("fixture has no prepared spec")
	}
	live := rendition
	live.Prepared = false
	service := &Service{Prepare: []string{"films"}}

	renditionHDR, ok := transcode.PreparedHDRSpec(version.ID, found, lengthTicks, true, "av1")
	if !ok || renditionHDR.Hash() == "" {
		t.Fatal("fixture has no prepared HDR spec")
	}
	liveHDR := renditionHDR
	liveHDR.Prepared = false
	serviceHDR := &Service{PrepareHDR: []string{"films"}}

	for _, each := range []struct {
		name string
		run  func() (preparedOption, error)
	}{
		// The 1080p SDR rendition is 12.44 Mbit/s + 192 kbit/s: 15.8 Mbit/s with a quarter's headroom.
		{"data cap under the rendition's rate", func() (preparedOption, error) {
			return service.prepared(nil, aacDevice(), version, found, trackPicks{}, &live, lengthTicks, true, 15_791_999)
		}},
		{"not a 4K or HDR picture", func() (preparedOption, error) {
			small, copy, ticks, _ := preparedCopy(1080, "")
			return service.prepared(nil, aacDevice(), small, copy, trackPicks{}, &live, ticks, true, 0)
		}},
		// Only the combined rendition has a sound in it to be the wrong one; separate streams share its picture.
		{"pick with no matching in-file track", func() (preparedOption, error) {
			picks := trackPicks{audio: collection.Track{ID: "other", Kind: "audio"}, audioIndex: 2}
			combined := aacDevice()
			combined.combinedOnly = true
			return service.prepared(nil, combined, version, found, picks, &live, lengthTicks, true, 0)
		}},
		{"device without stereo AAC", func() (preparedOption, error) {
			return service.prepared(nil, Device{Delivery: []string{"hls"}}, version, found, trackPicks{}, &live, lengthTicks, true, 0)
		}},
		{"live spec does not hash to the rendition", func() (preparedOption, error) {
			wrong := live
			wrong.Width++
			return service.prepared(nil, aacDevice(), version, found, trackPicks{}, &wrong, lengthTicks, true, 0)
		}},
		// The 4K HDR rendition is 33.1776 Mbit/s + 192 kbit/s = 33.3696 Mbit/s: 41.712 Mbit/s with 25% headroom.
		{"HDR data cap under 4K HDR rendition's rate", func() (preparedOption, error) {
			return serviceHDR.prepared(nil, aacDevice(), version, found, trackPicks{}, &liveHDR, lengthTicks, true, 41_711_999)
		}},
		{"HDR 4K SDR film is never prepared as HDR", func() (preparedOption, error) {
			sdr4K, sdrCopy, ticks, _ := preparedCopy(2160, "")
			return serviceHDR.prepared(nil, aacDevice(), sdr4K, sdrCopy, trackPicks{}, &liveHDR, ticks, true, 0)
		}},
		{"HDR step-down 1080p live spec does not hash to 4K HDR rendition", func() (preparedOption, error) {
			down := liveHDR
			down = down.FramedHDR(1920, 1080, 8, "hevc", "av1", spec.PQ)
			return serviceHDR.prepared(nil, aacDevice(), version, found, trackPicks{}, &down, lengthTicks, true, 0)
		}},
		{"HDR device without stereo AAC", func() (preparedOption, error) {
			return serviceHDR.prepared(nil, Device{Delivery: []string{"hls"}}, version, found, trackPicks{}, &liveHDR, lengthTicks, true, 0)
		}},
		{"HDR pick with no matching in-file track", func() (preparedOption, error) {
			picks := trackPicks{audio: collection.Track{ID: "other", Kind: "audio"}, audioIndex: 2}
			return serviceHDR.prepared(nil, aacDevice(), version, found, picks, &liveHDR, lengthTicks, true, 0)
		}},
	} {
		t.Run(each.name, func(t *testing.T) {
			// Each gate returns before touching Postgres, so a nil pool would panic if a gate were missed.
			option, err := each.run()
			if err != nil || option.whole || option.offered {
				t.Fatalf("option = %+v, %v; want neither whole nor on demand", option, err)
			}
		})
	}
}

// Only a final non-waitable slow-worker refusal downgrades to the ordinary conversion. Busy, joining and successful
// admissions never do, and no new refusal wording is introduced.
func TestPreparedFallbackOnlyOnFinalSlowWorkerRefusal(t *testing.T) {
	for _, c := range []struct {
		name     string
		reason   string
		joining  bool
		onDemand bool
		want     bool
	}{
		{"slow worker", spec.NoWorkerHoldsIt, false, true, true},
		{"joining capacity", spec.NoWorkerHoldsIt, true, true, false},
		{"no worker running", spec.NoWorkerRunning, false, true, false},
		{"busy workers", spec.NoWorkerWithFreeCores, false, true, false},
		{"remembered failure", spec.RememberedFailure, false, true, false},
		{"admitted", "", false, true, false},
		{"no on-demand candidate", spec.NoWorkerHoldsIt, false, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			admission := transcode.Admission{Reason: c.reason, Joining: c.joining}
			if got := fallsBackToLive(admission, c.onDemand); got != c.want {
				t.Errorf("fallsBackToLive(%q, joining=%v, onDemand=%v) = %v, want %v", c.reason, c.joining, c.onDemand, got, c.want)
			}
		})
	}
}

// When a qualified GPU worker can encode the live H.264 stream, Play must not
// offer an unready CPU prepared rendition on demand ahead of it. CPU-only
// clusters keep offering on-demand prepared renditions.
func TestOnDemandPreparedDeferredToLiveGPUEncode(t *testing.T) {
	for _, c := range []struct {
		name       string
		offered    bool
		gpuEncoder string
		want       bool
	}{
		{"qualified GPU skips on-demand CPU prepared", true, spec.EncoderH264VAAPI, false},
		{"CPU-only keeps on-demand CPU prepared", true, "", true},
		{"not opted in with CPU", false, "", false},
		{"not opted in with GPU", false, spec.EncoderH264VAAPI, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := offerOnDemandPrepared(c.offered, c.gpuEncoder); got != c.want {
				t.Errorf("offerOnDemandPrepared(%v, %q) = %v, want %v", c.offered, c.gpuEncoder, got, c.want)
			}
		})
	}
}

// Sound facts describe the sound actually sent: a converted default the player
// cannot carry in HLS despite declaring it, and fewer channels than the film
// carried. A prepared rendition is not said to have unplayed or stream-blocked
// sound merely for being converted.
func TestPreparedSoundFacts(t *testing.T) {
	device := Device{Delivery: []string{"hls"},
		HLS: &HLSCapability{Audio: []AudioCapability{{Codec: "flac", MaxChannels: 6}, {Codec: "aac", MaxChannels: 2}}}}
	version := collection.Version{ID: "11111111-2222-3333-4444-555555555555"}
	film := collection.Track{ID: "default", Codec: "flac", Channels: 6}
	converted := SoundSent{Sent: "converted", Codec: "aac", Channels: 2}

	live := soundWhy(nil, false, film, "", converted, 0, false, device, version)
	if !contains(live, "stream-cannot-carry-sound") || !contains(live, "fewer-channels") || contains(live, "sound-not-played") {
		t.Errorf("live sound facts = %v, want stream-cannot-carry-sound and fewer-channels without sound-not-played", live)
	}
	prepared := soundWhy(nil, false, film, "", converted, 0, true, device, version)
	if !contains(prepared, "fewer-channels") || contains(prepared, "sound-not-played") || contains(prepared, "stream-cannot-carry-sound") {
		t.Errorf("prepared sound facts = %v, want only fewer-channels", prepared)
	}
}

func contains(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
