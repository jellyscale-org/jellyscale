package subtitles

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"
)

// supOf writes display sets as a .sup file does: every segment behind "PG" and
// the time of its display set, in ticks of 90 kHz.
func supOf(sets ...timedSet) []byte {
	var file bytes.Buffer
	for _, s := range sets {
		for rest := s.data; len(rest) > 0; {
			size := int(binary.BigEndian.Uint16(rest[1:3]))
			file.Write(beBytes([]byte("PG"), uint32(s.pts), uint32(0)))
			file.Write(rest[:3+size])
			rest = rest[3+size:]
		}
	}
	return file.Bytes()
}

type handed struct {
	ptsMs int64
	set   []byte
}

func readSupSets(file []byte) ([]handed, error) {
	var got []handed
	err := readSup(bytes.NewReader(file), func(ptsMs int64, set []byte) error {
		got = append(got, handed{ptsMs, bytes.Clone(set)})
		return nil
	})
	return got, err
}

func TestReadSupHandsOnEachDisplaySetAsABlockHoldsIt(t *testing.T) {
	show, next, clear := shows(0, 0x80, false, bar(12)), shows(1, 0, false, bar(30)), clears(2)
	got, err := readSupSets(supOf(timedSet{90_000, show}, timedSet{180_000, next}, timedSet{270_000, clear}))
	want := []handed{{1000, show}, {2000, next}, {3000, clear}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("display sets = %+v, err = %v, want %+v", got, err, want)
	}
}

func TestReadSupRoundsATimeToTheNearestMillisecond(t *testing.T) {
	for ticks, want := range map[int64]int64{0: 0, 44: 0, 45: 1, 89: 1, 134: 1, 135: 2, 90_000: 1000, 1<<32 - 1: 47_721_859} {
		got, err := readSupSets(supOf(timedSet{ticks, clears(0)}))
		if err != nil || len(got) != 1 || got[0].ptsMs != want {
			t.Fatalf("%d ticks: display sets = %+v, err = %v, want %d ms", ticks, got, err, want)
		}
	}
}

// The decoder is handed one buffer for every display set, so a picture it kept
// a view of instead of a copy would change under it; the sets differ in size to
// show it.
func TestReadSupFeedsTheDecoderWhatAMatroskaBlockWould(t *testing.T) {
	sets := []timedSet{
		{1000, shows(0, 0x80, false, bar(12))},
		{3000, shows(1, 0, false, bar(30))},
		{5000, shows(2, 0, true, bar(70))},
		{6000, clears(3)},
	}
	want, _, err := decodeStrict(sets...)
	if err != nil || len(want) != 3 {
		t.Fatalf("decoding the blocks: %d cues, err = %v", len(want), err)
	}

	var got []DecodedCue
	dec := newStrictPGS(func(c DecodedCue) error { got = append(got, c); return nil })
	ticked := make([]timedSet, len(sets))
	for i, s := range sets {
		ticked[i] = timedSet{s.pts * 90, s.data}
	}
	if err := readSup(bytes.NewReader(supOf(ticked...)), dec.Feed); err != nil {
		t.Fatal(err)
	}
	if _, err := dec.Finish(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("cues from the .sup file differ from those of the blocks:\n got %+v\nwant %+v", got, want)
	}
}

func TestReadSupEndsASetWithoutAnEndSegmentAtTheNextComposition(t *testing.T) {
	open := func(number uint16) []byte { // a composition and its picture, no end segment
		return set(pcsOf(number, 0x80, 0, 0, refOf(0, 0, 100, 900)), paletteOf(0, inkWhite),
			objectOf(0, 12, 3, runLengths(bar(12)...)))
	}
	got, err := readSupSets(supOf(timedSet{90, open(0)}, timedSet{180, open(1)}, timedSet{270, open(2)}))
	want := []handed{{1, open(0)}, {2, open(1)}, {3, open(2)}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("display sets = %+v, err = %v, want %+v", got, err, want)
	}
}

func TestReadSupAcceptsAnEmptyFile(t *testing.T) {
	got, err := readSupSets(nil)
	if err != nil || len(got) != 0 {
		t.Fatalf("display sets = %+v, err = %v, want none", got, err)
	}
}

func TestReadSupRefusesAFileThatIsNotDisplaySets(t *testing.T) {
	good := supOf(timedSet{90, shows(0, 0x80, false, bar(12))}, timedSet{180, clears(1)})
	const pcsPayload = 11 // the composition of clears(1), which shows nothing
	cases := []struct {
		name   string
		file   []byte
		reason string
	}{
		{"cut inside a segment header", good[:len(good)-5], "inside a segment header"},
		{"cut inside a segment", good[:len(good)-supHeaderLen-3], "inside a segment of 11 bytes"},
		{"cut after a header, before its segment", good[:len(good)-supHeaderLen-pcsPayload], "inside a segment of 11 bytes"},
		{"stray bytes after the last display set", append(bytes.Clone(good), 'P', 'G', 0), "inside a segment header"},
		{"a header whose magic is wrong", append(bytes.Clone(good), make([]byte, supHeaderLen)...), "does not begin with PG"},
		{"a file that is not a .sup", []byte(strings.Repeat("WEBVTT\n\n", 3)), "does not begin with PG"},
		{"a display set that begins with its end", supOf(timedSet{90, endSegment}), "not a composition"},
		{"a display set that begins with a palette", supOf(timedSet{90, paletteOf(0, inkWhite)}), "not a composition"},
		{"a segment after the end of its display set", supOf(timedSet{90, set(clears(0), paletteOf(0, inkWhite))}), "not a composition"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := readSupSets(c.file)
			if !errors.Is(err, ErrBadFile) || !strings.Contains(err.Error(), c.reason) {
				t.Fatalf("err = %v, want a damaged file that says %q", err, c.reason)
			}
		})
	}
}

func TestReadSupRefusesADisplaySetOfMoreThanTheDecoderHolds(t *testing.T) {
	big := pcsOf(0, 0x80, 0, 0)
	for range maxPGSDecoderBytes/65535 + 1 {
		big = append(big, pgsSeg(pgsSegODS, make([]byte, 65535))...)
	}
	_, err := readSupSets(supOf(timedSet{90, big}))
	if !errors.Is(err, ErrBadFile) || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("err = %v, want a damaged file whose display set is too big", err)
	}
}

// What the reader and the decoder fail with is not a verdict on the file, so
// it must not be taken for one.
func TestReadSupLeavesTheFailuresOfTheReaderAndOfFeedAlone(t *testing.T) {
	file := supOf(timedSet{90, shows(0, 0x80, false, bar(12))}, timedSet{180, clears(1)})
	boom := errors.New("the store went away")
	for _, cut := range []int{0, 4, supHeaderLen + 1, len(file) - 2} {
		err := readSup(io.MultiReader(bytes.NewReader(file[:cut]), iotest.ErrReader(boom)), func(int64, []byte) error { return nil })
		if !errors.Is(err, boom) || errors.Is(err, ErrBadFile) {
			t.Fatalf("a reader failing after %d bytes: err = %v, want it unchanged", cut, err)
		}
	}

	stop, calls := errors.New("the decoder gave up"), 0
	err := readSup(bytes.NewReader(file), func(int64, []byte) error { calls++; return stop })
	if !errors.Is(err, stop) || errors.Is(err, ErrBadFile) || calls != 1 {
		t.Fatalf("err = %v after %d display sets, want the decoder's error after the first", err, calls)
	}
}
