package library

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"

	"jellyscale/internal/media"
)

// ErrNoPeak means a film's peak bitrate cannot be measured, so it is stored
// without one and a Play that needs it is not given a copy. Never a finding
// that the file is damaged.
var ErrNoPeak = errors.New("the film's peak bitrate cannot be measured")

func noPeak(why string) error { return fmt.Errorf("%w: %s", ErrNoPeak, why) }

const (
	// peakWindow is the seconds a peak is the heaviest of.
	peakWindow = 4
	// peakBitsPerByte turns the bytes of one window into bits per second.
	peakBitsPerByte = 8 / peakWindow

	// maxPeakSamples bounds the packets a peak is counted over, at the 16 bytes
	// each takes: no more memory than an index may be read into.
	//
	// shortcut: a TrueHD sound track alone is 1,200 packets a second, so a film with
	// one passes this after about an hour and keeps its bound; count over a window
	// of the film, not all of it, when such films must have their peak.
	maxPeakSamples = maxIndexBytes / 16
	// maxPeakScale bounds the common clock of a file's tracks; a file whose
	// timescales need a finer one is not measured.
	maxPeakScale = 1 << 32
	// maxPeakTicks is the latest a packet may be on that clock, so that no time
	// computed from two of them overflows.
	maxPeakTicks = math.MaxInt64 / 2
)

// A peakSample is one packet: when it is decoded, in ticks of the clock its
// samples share, and how many bytes it holds.
type peakSample struct{ at, size int64 }

// peakBitrate is the heaviest rolling window of peakWindow seconds, in bits per
// second, over samples sorted by time, on a clock of perSecond ticks. The window
// is half-open, [t, t+4s): a packet 4s after another is outside its window. The
// heaviest window starts at a packet, so each is tried as the first. No samples
// give 0: nothing was measured.
func peakBitrate(samples []peakSample, perSecond int64) (int64, error) {
	if perSecond <= 0 || perSecond > maxPeakScale {
		return 0, noPeak("the clock of the tracks is out of range")
	}
	width := peakWindow * perSecond
	var heaviest, held int64
	end := 0
	for start := range samples {
		first := samples[start]
		if first.at < -maxPeakTicks || first.at > maxPeakTicks || first.size < 0 {
			return 0, noPeak("a packet has a time or size out of range")
		}
		for end < len(samples) && samples[end].at-first.at < width {
			if samples[end].size < 0 || held > math.MaxInt64-samples[end].size {
				return 0, noPeak("a packet has a time or size out of range")
			}
			held += samples[end].size
			end++
		}
		heaviest = max(heaviest, held)
		held -= first.size
	}
	if heaviest > math.MaxInt64/peakBitsPerByte {
		return 0, noPeak("the bytes of a window do not fit in bits")
	}
	return heaviest * peakBitsPerByte, nil
}

// peakOf is the exact peak of a film from its packets, those of its picture and
// the rest, in any order.
func peakOf(picture, others []peakSample, perSecond int64) (media.Peak, error) {
	byTime := func(a, b peakSample) int { return cmp.Compare(a.at, b.at) }
	slices.SortFunc(picture, byTime)
	video, err := peakBitrate(picture, perSecond)
	if err != nil {
		return media.Peak{}, err
	}
	if video == 0 {
		return media.Peak{}, noPeak("the picture has no packets")
	}
	all := slices.Concat(picture, others)
	slices.SortFunc(all, byTime)
	whole, err := peakBitrate(all, perSecond)
	if err != nil {
		return media.Peak{}, err
	}
	return media.Peak{Bps: whole, VideoBps: video, Exact: true}, nil
}

// MP4.

// mp4Peak measures a film's peak from the sample tables of its moov, which the
// keyframe index has read already: the sizes (stsz) and decode times (stts) of
// every track are the packets ffprobe prints. The picture is the number-th track.
// A fragmented film keeps its samples outside the moov, so it has no peak here.
func mp4Peak(moov []byte, picture int, movieScale, fileSize int64) (media.Peak, error) {
	if inside(moov, "mvex") != nil {
		return media.Peak{}, noPeak("the film is fragmented")
	}
	var tracks [][]byte
	boxes(moov, func(kind uint32, trak []byte) {
		if kind == fourcc("trak") {
			tracks = append(tracks, trak)
		}
	})
	chapters := mp4ChapterTracks(tracks)
	// Every track is put on one clock that every timescale divides, so that a
	// packet 4s after another is told from one a tick short of it.
	clock := movieScale
	for number, trak := range tracks {
		if chapters[number] {
			continue
		}
		scale := timescale(inside(inside(trak, "mdia"), "mdhd"))
		if scale <= 0 || scale > maxPeakScale {
			return media.Peak{}, noPeak("a track has no usable timescale")
		}
		step := clock / gcd(clock, scale)
		if step > maxPeakScale/scale {
			return media.Peak{}, noPeak("the timescales of the tracks have no common clock to count on")
		}
		clock = step * scale
	}
	var video, others []peakSample
	var held int64
	for number, trak := range tracks {
		if chapters[number] {
			continue
		}
		samples, bytes, err := mp4PeakSamples(trak, movieScale, clock, maxPeakSamples-len(video)-len(others))
		if err != nil {
			return media.Peak{}, err
		}
		if held += bytes; held > fileSize {
			return media.Peak{}, noPeak("the tracks hold more than the file does")
		}
		if number == picture {
			video = samples
		} else {
			others = append(others, samples...)
		}
	}
	return peakOf(video, others, clock)
}

// mp4PeakSamples lists a track's packets on the common clock, and their bytes.
// room is how many more packets may be listed.
func mp4PeakSamples(trak []byte, movieScale, clock int64, room int) ([]peakSample, int64, error) {
	table := mp4SampleTable(trak)
	sizes, err := parseMP4SampleSizes(table, room, noPeak("the tracks hold more packets than a peak is counted over"))
	if err != nil {
		return nil, 0, mp4NoPeak(err)
	}
	times, err := mp4DecodeTimes(table, sizes.count)
	if err != nil {
		return nil, 0, mp4NoPeak(err)
	}
	if len(times) == 0 {
		return nil, 0, nil
	}
	shift, delay, understood, err := trackEdits(trak)
	if err != nil || !understood {
		return nil, 0, noPeak("a track's edit list is not one the reader understands")
	}
	// A packet's time on the movie's clock is its decode time less where the
	// edit starts in the media, plus the empty edit before it.
	//
	// shortcut: an edit that starts a keyframe (picture) or a second (sound) or
	// more into the media makes ffmpeg drop the packets before it, and put the
	// first picture it shows at the start. They are all counted here, where they
	// fall, so a copy cut that way is counted a fraction of a percent off in the
	// ones tried. Port the index rebuild of ffmpeg's mov demuxer if that is not
	// close enough.
	scale := timescale(inside(inside(trak, "mdia"), "mdhd"))
	factor, movieFactor := clock/scale, clock/movieScale
	// ffmpeg decodes a track whose composition offsets dip below zero that much
	// earlier, so that its decode times lead its presentation times.
	dip := compositionDip(table)
	if delay < 0 || delay > maxPeakTicks/movieFactor || shift > maxPeakTicks/factor || dip > maxPeakTicks/factor-shift {
		return nil, 0, noPeak("a track's edit list is too large to count in ticks")
	}
	offset := delay*movieFactor - (shift+dip)*factor
	// Decode times only climb, so the last is the one that could overflow.
	if times[len(times)-1] > (maxPeakTicks-max(offset, -offset))/factor {
		return nil, 0, noPeak("a track's times are too large to count in ticks")
	}
	samples := make([]peakSample, len(times))
	var bytes int64
	for index, dts := range times {
		size, err := sizes.at(index)
		if err != nil {
			return nil, 0, mp4NoPeak(err)
		}
		samples[index] = peakSample{at: dts*factor + offset, size: size}
		bytes += size
	}
	return samples, bytes, nil
}

// compositionDip is how far below zero the composition offsets (ctts) of a track
// go, in its ticks, as ffmpeg finds it: every offset is signed, whatever the
// version of the box; a run of no samples is no offset; and the last two runs
// the box says it holds are left out.
func compositionDip(table []byte) int64 {
	ctts := inside(table, "ctts")
	if len(ctts) < 8 {
		return 0
	}
	runs, declared := ctts[8:], int64(binary.BigEndian.Uint32(ctts[4:]))
	var lowest int64
	for index := int64(0); index+2 < declared && len(runs) >= 8; index++ {
		if int32(binary.BigEndian.Uint32(runs)) > 0 {
			lowest = min(lowest, int64(int32(binary.BigEndian.Uint32(runs[4:]))))
		}
		runs = runs[8:]
	}
	return -lowest
}

// mp4ChapterTracks says which of the tracks another names, in a tref/chap box,
// as the text of the film's chapters. ffmpeg reads its samples as the chapters
// and lists no packet of it.
func mp4ChapterTracks(tracks [][]byte) []bool {
	ids := map[uint32]bool{}
	for _, trak := range tracks {
		ids[mp4TrackID(trak)] = true
	}
	named := map[uint32]bool{}
	for _, trak := range tracks {
		boxes(inside(trak, "tref"), func(kind uint32, references []byte) {
			if kind != fourcc("chap") {
				return
			}
			for ; len(references) >= 4; references = references[4:] {
				if id := binary.BigEndian.Uint32(references); id != 0 && ids[id] {
					named[id] = true
				}
			}
		})
	}
	chapters := make([]bool, len(tracks))
	for number, trak := range tracks {
		chapters[number] = named[mp4TrackID(trak)]
	}
	return chapters
}

// mp4NoPeak is a sample table that does not read, or holds more than a peak
// counts, as the reason a film has no peak.
func mp4NoPeak(err error) error {
	if errors.Is(err, ErrNoPeak) {
		return err
	}
	return noPeak("a sample table is not valid")
}

func gcd(a, b int64) int64 {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}
