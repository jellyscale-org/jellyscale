package library

import (
	"encoding/binary"
	"errors"
	"math"
	"slices"
	"testing"
)

func samples(pairs ...int64) []peakSample {
	var out []peakSample
	for i := 0; i < len(pairs); i += 2 {
		out = append(out, peakSample{at: pairs[i], size: pairs[i+1]})
	}
	return out
}

// The window is [t, t+4s): a packet exactly four seconds after another is in
// the next window, one tick short of that is in this one.
func TestPeakWindowIsHalfOpen(t *testing.T) {
	for _, each := range []struct {
		name    string
		samples []peakSample
		want    int64 // Bytes of the heaviest window.
	}{
		{"four seconds apart are two windows", samples(0, 100, 4000, 70), 100},
		{"a tick short of four seconds is one", samples(0, 100, 3999, 70), 170},
		{"the window may start at a later packet", samples(0, 10, 3999, 100, 4000, 100, 7998, 5), 205},
		{"equal times are in every window they are in", samples(0, 10, 0, 20, 0, 30, 3999, 40, 4000, 50), 100},
		{"a film under four seconds is all of one window", samples(0, 5, 500, 6, 1000, 7), 18},
		{"one packet", samples(7, 9), 9},
		{"a packet of no bytes", samples(0, 0, 10, 4), 4},
	} {
		t.Run(each.name, func(t *testing.T) {
			got, err := peakBitrate(each.samples, 1000)
			if err != nil || got != each.want*2 {
				t.Errorf("heaviest window is %d bits per second (%v); want %d bytes in four seconds, %d bits per second", got, err, each.want, each.want*2)
			}
		})
	}
}

func TestPeakOfNothingIsNothing(t *testing.T) {
	if got, err := peakBitrate(nil, 1000); got != 0 || err != nil {
		t.Errorf("no packets give %d (%v); want 0, which is not a measure", got, err)
	}
}

func TestPeakFailsClosedOnNumbersItCannotCount(t *testing.T) {
	for _, each := range []struct {
		name      string
		samples   []peakSample
		perSecond int64
	}{
		{"a clock of no ticks", samples(0, 1), 0},
		{"a clock finer than the bound", samples(0, 1), maxPeakScale + 1},
		{"a time past the bound", samples(maxPeakTicks+1, 1), 1000},
		{"a time before it", samples(-maxPeakTicks-1, 1), 1000},
		{"a negative size", samples(0, -1), 1000},
		{"sizes that overflow together", samples(0, math.MaxInt64, 1, 1), 1000},
		{"bytes that overflow as bits", samples(0, math.MaxInt64/2+1), 1000},
	} {
		t.Run(each.name, func(t *testing.T) {
			got, err := peakBitrate(each.samples, each.perSecond)
			if !errors.Is(err, ErrNoPeak) || got != 0 {
				t.Errorf("%d and %v; want no peak", got, err)
			}
		})
	}
}

func TestPeakOfPicturesAndTheRest(t *testing.T) {
	picture := samples(2000, 300, 0, 100) // Out of order, as scanned.
	others := samples(1000, 50, 5000, 7)
	got, err := peakOf(picture, others, 1000)
	if err != nil {
		t.Fatal(err)
	}
	// All of it but the last packet, 5000, fall in [0, 4000); the picture's two
	// are 400 bytes.
	if got.Bps != 450*2 || got.VideoBps != 400*2 || !got.Exact {
		t.Errorf("peak %+v; want 900 bits per second of everything, 800 of the picture, exact", got)
	}
	if _, err := peakOf(nil, others, 1000); !errors.Is(err, ErrNoPeak) {
		t.Errorf("no picture packets: %v; want no peak", err)
	}
}

func peakWords(values ...uint32) []byte {
	var out []byte
	for _, value := range values {
		out = binary.BigEndian.AppendUint32(out, value)
	}
	return out
}

// peakTrack is a trak of a moov a test makes: sizes and decode deltas per
// sample, at a timescale, with an edit list if edits is not nil.
func peakTrack(scale uint32, sizes []uint32, delta uint32, edits ...[2]int32) []byte {
	return peakTrackWith(nil, nil, scale, sizes, delta, edits...)
}

// peakTrackWith is peakTrack with more boxes, in the sample table and in the trak.
func peakTrackWith(table, trak [][]byte, scale uint32, sizes []uint32, delta uint32, edits ...[2]int32) []byte {
	header := make([]byte, 24)
	binary.BigEndian.PutUint32(header[12:], scale)
	stsz := peakWords(0, 0, uint32(len(sizes)))
	for _, size := range sizes {
		stsz = binary.BigEndian.AppendUint32(stsz, size)
	}
	stbl := testMP4Box("stbl", slices.Concat([][]byte{testMP4Box("stsz", stsz), testMP4Box("stts", peakWords(0, 1, uint32(len(sizes)), delta))}, table)...)
	parts := [][]byte{testMP4Box("mdia", testMP4Box("mdhd", header), testMP4Box("minf", stbl))}
	if len(edits) > 0 {
		elst := peakWords(0, uint32(len(edits)))
		for _, edit := range edits {
			elst = append(elst, peakWords(uint32(edit[0]), uint32(edit[1]), 1<<16)...)
		}
		parts = append(parts, testMP4Box("edts", testMP4Box("elst", elst)))
	}
	return testMP4Box("trak", slices.Concat(parts, trak)...)
}

// compositionOffsets is a ctts box of the given version, of runs of samples
// that share an offset, as [count, offset] pairs.
func compositionOffsets(version byte, runs ...[2]int32) []byte {
	body := peakWords(uint32(version)<<24, uint32(len(runs)))
	for _, run := range runs {
		body = append(body, peakWords(uint32(run[0]), uint32(run[1]))...)
	}
	return testMP4Box("ctts", body)
}

func peakMoov(scale uint32, tracks ...[]byte) []byte {
	header := make([]byte, 24)
	binary.BigEndian.PutUint32(header[12:], scale)
	moov := testMP4Box("moov", append([][]byte{testMP4Box("mvhd", header)}, tracks...)...)
	return moov[8:]
}

func TestMP4PeakCountsEveryTrackOnTheMoviesClock(t *testing.T) {
	// The picture: a packet a second at a timescale of 10, 100 bytes each, over
	// five seconds. The sound: 40 bytes every second and a half, at 1000.
	picture := peakTrack(10, []uint32{100, 100, 100, 100, 100}, 10)
	sound := peakTrack(1000, []uint32{40, 40, 40, 40}, 1500)
	// [0, 4s) holds the picture's first four and the sound's at 0, 1.5 and 3, and
	// no other window holds more.
	got, err := mp4Peak(peakMoov(600, picture, sound), 0, 600, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if got.Bps != (400+3*40)*2 || got.VideoBps != 400*2 || !got.Exact {
		t.Errorf("peak %+v; want %d bits per second of everything, %d of the picture, exact", got, (400+3*40)*2, 400*2)
	}
}

// Where an edit list puts a track decides which packets share a window. The
// picture's last packet is the heavy one, so that each place the sound can be
// gives a different heaviest window.
func TestMP4PeakPutsATrackWhereItsEditListStartsIt(t *testing.T) {
	picture := peakTrack(10, []uint32{100, 100, 100, 100, 100, 1000}, 10) // At 0 to 5 s.
	sound := func(edits ...[2]int32) []byte { return peakTrack(1000, []uint32{500, 500}, 2000, edits...) }
	for _, each := range []struct {
		name  string
		sound []byte
		want  int64 // Bytes of the heaviest window.
	}{
		// Sound at 0 and 2 s: [2, 6) holds 1300 of the picture and the sound's second.
		{"no edit list", sound(), 1800},
		// An empty edit of 3 s, 1800 ticks of the movie's 600 a second, then the
		// whole media: sound at 3 and 5 s, both in [2, 6).
		{"after an empty edit", sound([2]int32{1800, -1}, [2]int32{4000, 0}), 2300},
		// The edit starts 1 s into the media: sound at -1 and 1 s, which no window
		// that holds the picture's last packet reaches.
		{"from a start in the media", sound([2]int32{4000, 1000}), 1300},
	} {
		t.Run(each.name, func(t *testing.T) {
			got, err := mp4Peak(peakMoov(600, picture, each.sound), 0, 600, 1<<20)
			if err != nil || got.Bps != each.want*2 {
				t.Errorf("peak %d bits per second (%v); want %d bytes in four seconds", got.Bps, err, each.want)
			}
		})
	}
}

// A track whose composition offsets dip below zero is decoded as much earlier,
// which moves it against the other tracks. The picture's last packet is the
// heavy one, as above, and the dip is two of its seconds.
func TestMP4PeakMovesATrackBackByTheDipOfItsCompositionOffsets(t *testing.T) {
	sizes := []uint32{100, 100, 100, 100, 100, 1000}
	sound := peakTrack(1000, []uint32{500, 500}, 2000)
	for _, each := range []struct {
		name    string
		offsets []byte
		want    int64 // Bytes of the heaviest window.
	}{
		{"no offsets", nil, 1800},
		// The picture at -2 to 3 s and the sound at 0 and 2 s: [0, 4) holds all but the first.
		{"a dip of two seconds", compositionOffsets(1, [2]int32{3, 0}, [2]int32{1, -20}, [2]int32{1, 0}, [2]int32{1, 0}), 2300},
		// ffmpeg takes the dip from the first runs, and not from the last two.
		{"a dip in the last two runs", compositionOffsets(1, [2]int32{4, 0}, [2]int32{1, -20}, [2]int32{1, -20}), 1800},
	} {
		t.Run(each.name, func(t *testing.T) {
			var table [][]byte
			if each.offsets != nil {
				table = [][]byte{each.offsets}
			}
			picture := peakTrackWith(table, nil, 10, sizes, 10)
			got, err := mp4Peak(peakMoov(600, picture, sound), 0, 600, 1<<20)
			if err != nil || got.Bps != each.want*2 {
				t.Errorf("peak %d bits per second (%v); want %d bytes in four seconds", got.Bps, err, each.want)
			}
		})
	}
}

// The runs of composition offsets ffmpeg takes the dip from.
func TestCompositionDipIsWhatFFmpegFinds(t *testing.T) {
	for _, each := range []struct {
		name  string
		table []byte
		want  int64
	}{
		{"no offsets", nil, 0},
		{"none below zero", compositionOffsets(1, [2]int32{2, 0}, [2]int32{1, 512}, [2]int32{1, 0}), 0},
		{"the lowest of several", compositionOffsets(1, [2]int32{1, -30}, [2]int32{1, -50}, [2]int32{1, -10}, [2]int32{1, 0}), 50},
		{"signed in a version 0 box", compositionOffsets(0, [2]int32{1, -30}, [2]int32{1, 0}, [2]int32{1, 0}), 30},
		{"a run of no samples", compositionOffsets(1, [2]int32{0, -90}, [2]int32{1, -10}, [2]int32{1, 0}, [2]int32{1, 0}), 10},
		{"not the last two runs", compositionOffsets(1, [2]int32{1, -10}, [2]int32{1, -20}, [2]int32{1, -30}, [2]int32{1, -40}), 20},
		{"one or two runs", compositionOffsets(1, [2]int32{1, -10}, [2]int32{1, -20}), 0},
	} {
		t.Run(each.name, func(t *testing.T) {
			if got := compositionDip(each.table); got != each.want {
				t.Errorf("dip %d; want %d", got, each.want)
			}
		})
	}
}

// A track another names as the text of the chapters is no packet of the film,
// whatever its size and timescale.
func TestMP4PeakLeavesOutTheChapterTrack(t *testing.T) {
	header := func(id uint32) []byte {
		body := make([]byte, 24)
		binary.BigEndian.PutUint32(body[12:], id)
		return testMP4Box("tkhd", body)
	}
	picture := peakTrackWith(nil, [][]byte{header(1), testMP4Box("tref", testMP4Box("chap", peakWords(3)))}, 1000, []uint32{100, 100}, 1000)
	sound := peakTrackWith(nil, [][]byte{header(2)}, 1000, []uint32{50, 50}, 2000)
	// Heavy, and at a timescale that has no common clock with the others.
	text := peakTrackWith(nil, [][]byte{header(3)}, 4_294_967_291, []uint32{5000}, 1)

	got, err := mp4Peak(peakMoov(1000, picture, sound, text), 0, 1000, 1<<20)
	// The picture's packets are at 0 and 1 s, the sound's at 0 and 2 s: [0, 4) holds all four.
	if err != nil || got.Bps != 300*2 || got.VideoBps != 200*2 {
		t.Errorf("peak %+v (%v); want 300 bytes of everything in four seconds, 200 of the picture", got, err)
	}
}

func TestMP4PeakFailsClosed(t *testing.T) {
	picture := peakTrack(1000, []uint32{100, 100}, 1000)
	for _, each := range []struct {
		name string
		moov []byte
		size int64
	}{
		{"fragmented", peakMoov(1000, picture, testMP4Box("mvex")), 1 << 20},
		{"more bytes than the file", peakMoov(1000, picture), 150},
		{"an edit list of two edits", peakMoov(1000, peakTrack(1000, []uint32{1, 1}, 1000, [2]int32{500, 0}, [2]int32{500, 0})), 1 << 20},
		{"no timescale", peakMoov(1000, peakTrack(0, []uint32{1}, 1000)), 1 << 20},
		{"a track with no sample table", peakMoov(1000, picture, testMP4Box("trak", testMP4Box("mdia"))), 1 << 20},
		{"timescales with no common clock below the bound", peakMoov(1000, peakTrack(4_294_967_291, []uint32{1}, 1)), 1 << 20},
	} {
		t.Run(each.name, func(t *testing.T) {
			if got, err := mp4Peak(each.moov, 0, 1000, each.size); !errors.Is(err, ErrNoPeak) || got.Measured() {
				t.Errorf("%+v and %v; want no peak", got, err)
			}
		})
	}
}

// A track that claims more packets than a peak counts is refused before its
// table is walked or anything is allocated for it.
func TestMP4PeakRefusesMorePacketsThanItCounts(t *testing.T) {
	words := func(values ...uint32) []byte {
		var out []byte
		for _, value := range values {
			out = binary.BigEndian.AppendUint32(out, value)
		}
		return out
	}
	header := make([]byte, 24)
	binary.BigEndian.PutUint32(header[12:], 1000)
	// Every sample the same size, so that the table holds none: nothing in the
	// file's bytes bounds the count but our limit.
	table := testMP4Box("stbl", testMP4Box("stsz", words(0, 1, maxPeakSamples+1)), testMP4Box("stts", words(0, 1, maxPeakSamples+1, 1)))
	trak := testMP4Box("trak", testMP4Box("mdia", testMP4Box("mdhd", header), testMP4Box("minf", table)))
	if got, err := mp4Peak(peakMoov(1000, trak), 0, 1000, math.MaxInt64); !errors.Is(err, ErrNoPeak) || got.Measured() {
		t.Errorf("%+v and %v; want no peak for %d samples", got, err, maxPeakSamples+1)
	}
}
