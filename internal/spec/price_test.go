package spec

import (
	"encoding/json"
	"testing"
)

// A job holds memory by what it does to which source: a re-encode by its source's height, at the measured peaks
// with a margin (160 MiB SD, 850 MiB 1080p, 1.9 GiB 4K), and a copy 100 MiB whatever its size or sound.
func TestAJobsMemoryFollowsItsTypeAndSource(t *testing.T) {
	for _, c := range []struct {
		name   string
		height int
		hdr    bool
		copied bool
		audio  []string
		want   int64
	}{
		{"SD re-encode", 480, false, false, nil, 160 * MiB},
		{"PAL SD re-encode", 576, false, false, nil, 160 * MiB},
		{"720p re-encode is priced as 1080p", 720, false, false, nil, 850 * MiB},
		{"1080p re-encode", 1080, false, false, nil, 850 * MiB},
		{"1080p tone mapped", 1080, true, false, nil, 850 * MiB},
		{"4K re-encode", 2160, false, false, nil, 19 * GiB / 10},
		{"4K tone mapped", 2160, true, false, nil, 19 * GiB / 10},
		{"copy, audio converted", 2160, true, true, []string{"aac"}, 100 * MiB},
		{"copy, audio copied", 1080, false, true, []string{"ac3", "aac"}, 100 * MiB},
	} {
		t.Run(c.name, func(t *testing.T) {
			spec, _ := costOf(t, costSource(c.height, c.hdr), c.copied, c.audio...)
			memory, _, err := spec.Price()
			if err != nil {
				t.Fatal(err)
			}
			if memory != c.want {
				t.Errorf("holds %d MiB, want %d MiB", memory/MiB, c.want/MiB)
			}
		})
	}
}

// A fallback re-encode of a copy is priced as a re-encode of the copy's own picture.
func TestAFallbackHoldsTheMemoryOfItsSource(t *testing.T) {
	copied, _ := costOf(t, costSource(2160, true), true, "aac")
	for _, codec := range []string{"h264", "hevc", "av1"} {
		memory, _, err := copied.Recoded(codec, PQ).Price()
		if err != nil || memory != 19*GiB/10 {
			t.Errorf("%s fallback of a 4K copy holds %d MiB (%v), want 1.9 GiB", codec, memory/MiB, err)
		}
	}
}

// Scratch is what a job holds on disk before it stores a segment: its stream's bitrate over the 60 s lead and a
// 30 s margin, a copy's from the whole file's bitrate.
func TestAJobsScratchIsItsStreamOverTheLeadAndAMargin(t *testing.T) {
	copied, _ := costOf(t, costSource(2160, false), true, "aac")
	if _, scratch, _ := copied.Price(); scratch != copied.VideoBitrate/8*90 {
		t.Errorf("a copy holds %d bytes of scratch, want %d", scratch, copied.VideoBitrate/8*90)
	}
	made, _ := costOf(t, costSource(1080, false), false)
	if _, scratch, _ := made.Price(); scratch != (made.VideoBitrate+made.AudioBitrate)/8*90 {
		t.Errorf("a re-encode holds %d bytes of scratch, want %d", scratch, (made.VideoBitrate+made.AudioBitrate)/8*90)
	}
}

// A spec whose price cannot be known is not priced at all, so admission refuses it.
func TestASpecThatCannotBePricedSaysSo(t *testing.T) {
	made, _ := costOf(t, costSource(1080, false), false)
	made.Height, made.SourceHeight = 0, 0
	if _, _, err := made.Price(); err == nil {
		t.Error("a re-encode of unknown height was priced")
	}
	made, _ = costOf(t, costSource(1080, false), false)
	made.VideoBitrate = 0
	if _, _, err := made.Price(); err == nil {
		t.Error("a re-encode of unknown bitrate was priced")
	}
}

// A copy of a file that does not say its bitrate is copied today, so it is priced at the most a disc carries rather
// than refused.
func TestACopyOfUnknownBitrateIsPricedAtTheCeiling(t *testing.T) {
	copied, _ := costOf(t, costSource(1080, false), true, "aac")
	copied.VideoBitrate = 0
	memory, scratch, err := copied.Price()
	if err != nil || memory != 100*MiB || scratch != 128_000_000/8*90 {
		t.Errorf("priced %d MiB and %d bytes (%v), want 100 MiB and 90 s at 128 Mbit/s", memory/MiB, scratch, err)
	}
}

// The price is the same on every replica and worker: it is read from the spec as stored.
func TestAPriceSurvivesTheSpecBeingStored(t *testing.T) {
	spec, _ := costOf(t, costSource(2160, true), false)
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	var stored Spec
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	m1, s1, _ := spec.Price()
	m2, s2, _ := stored.Price()
	if m1 != m2 || s1 != s2 {
		t.Errorf("priced %d/%d before storing and %d/%d after", m1, s1, m2, s2)
	}
}
