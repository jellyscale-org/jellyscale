package library

import (
	"cmp"
	"math/rand/v2"
	"slices"
	"testing"
)

const second = ticksPerSecond

func TestCueBoundOfAFilmUnderFourSecondsIsAllOfIt(t *testing.T) {
	points := []cuePoint{{0, 0}, {1 * second, 400}}
	if got := cueBound(points, 0, 1000, 1200); got.Bps != 1000*2 || got.Exact {
		t.Errorf("bound %+v; want the 1000 bytes between the first cue and the end, as bits in four seconds, not exact", got)
	}
}

// The heaviest of the stretches a window that starts in one can reach, and the
// one on each side of them. Worked by hand for cues 3 s apart, whose stretches
// are 100, 200, 300, 400 and 500 bytes: a window that starts in the second
// stretch ends before 13 s, in the fifth, and the stretches from the first to the
// fifth are 1500 bytes, which is the bound.
func TestCueBoundSumsTheStretchesAWindowCanReach(t *testing.T) {
	points := []cuePoint{{0, 0}, {3 * second, 100}, {6 * second, 300}, {9 * second, 600}, {12 * second, 1000}}
	if got := cueBound(points, 0, 1500, 2000); got.Bps != 1500*2 || got.VideoBps != 1500*2 || got.Exact {
		t.Errorf("bound %+v; want 1500 bytes in four seconds as bits, not exact", got)
	}
	// Stretches of 100, 100 and 800 bytes, 10 s apart: the second's window ends
	// before 24 s, in the third, and its neighbours add the first and the end.
	if got := cueBound([]cuePoint{{0, 0}, {10 * second, 100}, {20 * second, 200}}, 0, 1000, 1000); got.Bps != 1000*2 {
		t.Errorf("bound %+v; want the whole 1000 bytes: the last stretch is 800 and the margin reaches it", got)
	}
	// A film of one stretch is bounded by it, whatever the file holds past it.
	if got := cueBound([]cuePoint{{0, 40}}, 40, 240, 1000); got.Bps != 200*2 {
		t.Errorf("bound %+v; want the 200 bytes from the cue to the end", got)
	}
}

// The bytes before the first cue point are the first stretch's, which is what a
// film whose sound starts before its picture has there: 5,000 bytes of sound
// ahead of a first keyframe at 6 s, the heaviest of the film. A window that
// starts in the first stretch reaches the two after it, and the bound is the
// stretches from the Segment's start to the fourth, as the window of the second
// is: 5,400 bytes, where the picture's own stretches hold 400.
func TestCueBoundCountsTheBytesAheadOfTheFirstCue(t *testing.T) {
	points := []cuePoint{{6 * second, 5100}, {11 * second, 5200}, {16 * second, 5300}, {21 * second, 5400}}
	if got := cueBound(points, 100, 5500, 6000); got.Bps != 5400*2 {
		t.Errorf("bound %+v; want the 5,400 bytes from the start of the Segment to the end of the film, as bits in four seconds", got)
	}
	// The same film with the Segment starting where the first cue is has no sound
	// ahead of it.
	if got := cueBound(points, 5100, 5500, 6000); got.Bps != 400*2 {
		t.Errorf("bound %+v; want the 400 bytes of the picture's stretches", got)
	}
}

// Stretches a quarter of a second apart, of 100 bytes but for one of 10,100: a
// window that starts in a stretch reaches the 20 that begin within five seconds
// of the next, and the margin is one past them and not one before it only: the 4
// before that begin within a second of it, which a muxer may have written ahead
// of them, 26 stretches in all, 12,600 bytes of them with the heavy one.
func TestCueBoundReachesAsFarAsTheSkewWhenStretchesAreCloser(t *testing.T) {
	var points []cuePoint
	position := int64(1000)
	for index := range int64(40) {
		points = append(points, cuePoint{at: index * second / 4, position: position})
		position += 100
		if index == 16 {
			position += 10_000
		}
	}
	if got := cueBound(points, 1000, position, position+1000); got.Bps != 12_600*2 {
		t.Errorf("bound %+v; want 12,600 bytes in four seconds as bits", got)
	}
}

// Stretches of the picture are told by where they lie, so keyframes that share a
// position are one stretch and not a stretch of no bytes between two others.
func TestCueBoundKeyframesAtOnePositionAreOneStretch(t *testing.T) {
	apart := cueBound([]cuePoint{{0, 0}, {6 * second, 500}, {12 * second, 1000}, {18 * second, 1500}}, 0, 2000, 2100)
	// The same film with two more keyframes in the first and last stretches.
	shared := cueBound([]cuePoint{{0, 0}, {1 * second, 0}, {6 * second, 500}, {12 * second, 1000}, {18 * second, 1500}, {19 * second, 1500}}, 0, 2000, 2100)
	if apart != shared {
		t.Errorf("bound %+v with keyframes sharing a position; %+v without", shared, apart)
	}
}

func TestCueBoundDoesNotDependOnTheOrderOfTheCues(t *testing.T) {
	points := []cuePoint{{0, 0}, {5 * second, 300}, {10 * second, 700}, {15 * second, 800}, {20 * second, 1500}}
	want := cueBound(slices.Clone(points), 0, 2000, 2100)
	slices.Reverse(points)
	if got := cueBound(points, 0, 2000, 2100); got != want {
		t.Errorf("bound %+v from reversed cues; %+v in order", got, want)
	}
}

// Cues that say the file is laid out in a way no file is leave nothing to bound
// by but the file itself.
func TestCueBoundOfCuesThatContradictThemselvesIsTheWholeFile(t *testing.T) {
	for _, each := range []struct {
		name   string
		points []cuePoint
		end    int64
	}{
		{"positions that go back as time goes on", []cuePoint{{0, 500}, {5 * second, 100}}, 1000},
		{"a position after the end", []cuePoint{{0, 0}, {5 * second, 1001}}, 1000},
		{"an end past the file", []cuePoint{{0, 0}}, 5000},
		{"a time before the start", []cuePoint{{-1, 0}}, 1000},
		{"a time past what ticks count", []cuePoint{{maxPeakTicks + 1, 0}}, 1000},
	} {
		t.Run(each.name, func(t *testing.T) {
			if got := cueBound(each.points, 0, each.end, 2000); got.Bps != 2000*2 || got.VideoBps != 2000*2 || got.Exact {
				t.Errorf("bound %+v; want the whole file, 2000 bytes, as the bound", got)
			}
		})
	}
	if got := cueBound([]cuePoint{{0, 50}}, 100, 1000, 2000); got.Bps != 2000*2 {
		t.Errorf("a first cue before where the Segment starts gave bound %+v; want the whole file", got)
	}
	if got := cueBound(nil, 0, 1000, 2000); got.Measured() {
		t.Errorf("no cues gave bound %+v; want none", got)
	}
}

// Packets as a muxer might write them. A film is laid out here the way the
// bound is told to expect: in decode order, with a packet written a little
// before or after its turn, never by a whole stretch of the picture.
type muxedFilm struct {
	video, sound []peakSample // On a clock of 24 * 48000 ticks a second.
	cues         []cuePoint
	end, size    int64
}

const muxClock = 24 * 48_000

func muxFilm(seed uint64) muxedFilm {
	random := rand.New(rand.NewPCG(seed, 1))
	// Pictures arrive in decode order, two frames before they are shown.
	const reorder = 2
	type packet struct {
		decoded, written, size int64
		video, key             bool
	}
	var packets []packet
	frames, shortest := 0, 1<<30
	for frames < 24*(30+random.IntN(120)) {
		length := 12 + random.IntN(100)
		shortest = min(shortest, length)
		heavy := random.IntN(5) == 0
		for within := range length {
			size := int64(1_000 + random.IntN(7_000))
			if within == 0 {
				size = int64(20_000 + random.IntN(40_000))
			}
			if heavy {
				size *= 5
			}
			packets = append(packets, packet{decoded: int64(frames+within) * 48_000, size: size, video: true, key: within == 0})
		}
		frames += length
	}
	for at := int64(0); at < int64(frames)*48_000; at += 1024 * 24 {
		packets = append(packets, packet{decoded: at, size: int64(400 + random.IntN(500))})
	}
	// A few packets are heavy and far apart, as a bitmap subtitle's are.
	for range 4 {
		packets = append(packets, packet{decoded: random.Int64N(int64(frames) * 48_000), size: int64(100_000 + random.IntN(100_000))})
	}
	// A packet may be written early or late by nearly a stretch less the frames
	// the pictures are reordered by.
	jitter := int64(shortest-reorder) * 48_000 * 9 / 10
	for index := range packets {
		packets[index].written = packets[index].decoded + random.Int64N(2*jitter+1) - jitter
	}
	slices.SortStableFunc(packets, func(a, b packet) int { return cmp.Compare(a.written, b.written) })

	// A cue names the block, or only the cluster that holds it, which a muxer
	// starts at a keyframe once the last has run five seconds.
	named := random.IntN(2) == 0
	var film muxedFilm
	var position, cluster, clusterAt int64
	for _, one := range packets {
		if one.key && (position == 0 || one.decoded-clusterAt >= 5*muxClock) {
			cluster, clusterAt = position, one.decoded
		}
		if !one.video {
			film.sound = append(film.sound, peakSample{at: one.decoded, size: one.size})
		} else {
			film.video = append(film.video, peakSample{at: one.decoded, size: one.size})
		}
		if one.key {
			// Shown after it is decoded, and to the millisecond.
			millis := ((one.decoded+reorder*48_000)*1000 + muxClock/2) / muxClock
			at := cluster
			if named {
				at = position
			}
			film.cues = append(film.cues, cuePoint{at: millis * 10_000, position: at})
		}
		position += one.size
	}
	film.end, film.size = position, position+1_000
	return film
}

// However a film is laid out within what the bound expects, the bound is not
// under what its packets hold. The films are made from a seed, so that a
// failure names the one that did it.
func TestCueBoundIsNeverUnderThePacketsPeak(t *testing.T) {
	var over, total float64
	for seed := range uint64(300) {
		film := muxFilm(seed)
		exact, err := peakOf(slices.Clone(film.video), slices.Clone(film.sound), muxClock)
		if err != nil {
			t.Fatal(err)
		}
		bound := cueBound(slices.Clone(film.cues), 0, film.end, film.size)
		if bound.Bps < exact.Bps {
			t.Errorf("film %d: the Cues bound the peak at %d bits per second; its packets hold %d", seed, bound.Bps, exact.Bps)
		}
		if bound.Bps > film.size*2 {
			t.Errorf("film %d: the bound %d is past the whole file, %d", seed, bound.Bps, film.size*2)
		}
		over += float64(bound.Bps)
		total += float64(exact.Bps)
	}
	// Not a check; what a reader of a failing run wants to know: how far over.
	t.Logf("the bound is %.1f times the peak on average", over/total)
}
