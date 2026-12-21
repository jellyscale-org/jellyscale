package subtitles

import (
	"bytes"
	"errors"
	"image/color"
	"slices"
	"strings"
	"testing"
)

// The builders below write display sets the way a muxer does: a composition,
// the windows, palettes and objects it needs, and an end.

type timedSet struct {
	pts  int64
	data []byte
}

var endSegment = pgsSeg(pgsSegEND, nil)

func set(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

func pcsSized(w, h int, number uint16, state, update, palette byte, refs ...[]byte) []byte {
	body := beBytes(uint16(w), uint16(h), byte(0x10), number, state, update, palette, byte(len(refs)))
	return pgsSeg(pgsSegPCS, append(body, bytes.Join(refs, nil)...))
}

func pcsOf(number uint16, state, update, palette byte, refs ...[]byte) []byte {
	return pcsSized(1920, 1080, number, state, update, palette, refs...)
}

func refOf(id uint16, flags byte, x, y int) []byte {
	return beBytes(id, byte(0), flags, uint16(x), uint16(y))
}

func paletteOf(id byte, entries ...[5]byte) []byte {
	body := []byte{id, 0}
	for _, entry := range entries {
		body = append(body, entry[:]...)
	}
	return pgsSeg(pgsSegPDS, body)
}

var (
	inkWhite = [5]byte{1, 235, 128, 128, 255}
	inkFaint = [5]byte{1, 235, 128, 128, 0}
)

func objectOf(id uint16, w, h int, rle []byte) []byte {
	return pgsSeg(pgsSegODS, pgsFirst(id, 0xC0, len(rle)+4, w, h, rle))
}

// runLengths encodes rows of '.' (transparent) and digits (palette indices),
// using each form of run the format has.
func runLengths(rows ...string) []byte {
	var rle []byte
	for _, row := range rows {
		for len(row) > 0 {
			run := len(row) - len(strings.TrimLeft(row, row[:1]))
			index := row[0] - '0'
			if row[0] == '.' {
				index = 0
			}
			switch {
			case index != 0 && run == 1:
				rle = append(rle, index)
			case index == 0 && run < 64:
				rle = append(rle, 0, byte(run))
			case index == 0:
				rle = append(rle, 0, 0x40|byte(run>>8), byte(run))
			case run < 64:
				rle = append(rle, 0, 0x80|byte(run), index)
			default:
				rle = append(rle, 0, 0xC0|byte(run>>8), byte(run), index)
			}
			row = row[run:]
		}
		rle = append(rle, 0, 0)
	}
	return rle
}

// bar is a picture whose ink touches all four sides, so cropping leaves it be,
// and which is wide enough for runs in the long form.
func bar(w int) []string {
	edge := strings.Repeat("1", w)
	return []string{edge, "1" + strings.Repeat(".", w-2) + "1", edge}
}

// shows is a display set that puts object 0, defined in it, at (100, 900).
func shows(number uint16, state byte, forced bool, rows []string) []byte {
	var flags byte
	if forced {
		flags = 0x40
	}
	return set(pcsOf(number, state, 0, 0, refOf(0, flags, 100, 900)), paletteOf(0, inkWhite),
		objectOf(0, len(rows[0]), len(rows), runLengths(rows...)), endSegment)
}

func clears(number uint16) []byte { return set(pcsOf(number, 0, 0, 0), endSegment) }

func decodeStrict(sets ...timedSet) ([]DecodedCue, pgsStats, error) {
	var cues []DecodedCue
	dec := newStrictPGS(func(c DecodedCue) error {
		cues = append(cues, c)
		return nil
	})
	for _, s := range sets {
		if err := dec.Feed(s.pts, s.data); err != nil {
			return cues, dec.stats, err
		}
	}
	stats, err := dec.Finish()
	return cues, stats, err
}

// seen draws what a cue object shows, '#' where a pixel is visible.
func seen(o DecodedObject) []string {
	b := o.Image.Bounds()
	var rows []string
	for y := b.Min.Y; y < b.Max.Y; y++ {
		var row strings.Builder
		for x := b.Min.X; x < b.Max.X; x++ {
			if _, _, _, a := o.Image.At(x, y).RGBA(); a != 0 {
				row.WriteByte('#')
			} else {
				row.WriteByte('.')
			}
		}
		rows = append(rows, row.String())
	}
	return rows
}

func inked(rows []string) []string {
	out := make([]string, len(rows))
	for i, row := range rows {
		out[i] = strings.Map(func(r rune) rune {
			if r == '.' {
				return '.'
			}
			return '#'
		}, row)
	}
	return out
}

func TestStrictPGSReadsATrack(t *testing.T) {
	for _, width := range []int{12, 70, 300} { // runs in the short and in the long form
		rows := bar(width)
		cues, stats, err := decodeStrict(
			timedSet{1000, shows(0, 0x80, false, rows)},
			timedSet{3000, clears(1)},
		)
		if err != nil {
			t.Fatalf("width %d: %v", width, err)
		}
		if len(cues) != 1 || cues[0].StartMs != 1000 || cues[0].EndMs != 3000 || cues[0].Forced {
			t.Fatalf("width %d: cues = %+v", width, cues)
		}
		object := cues[0].Objects[0]
		if object.X != 100 || object.Y != 900 || !slices.Equal(seen(object), inked(rows)) {
			t.Fatalf("width %d: object at (%d,%d) shows %q, want %q", width, object.X, object.Y, seen(object), inked(rows))
		}
		if stats != (pgsStats{displaySets: 2, cues: 1}) {
			t.Fatalf("width %d: stats = %+v", width, stats)
		}
	}
	// The palette is read as video colours: Y 235 is white.
	cues, _, _ := decodeStrict(timedSet{0, shows(0, 0x80, false, bar(12))}, timedSet{10, clears(1)})
	if got := color.NRGBAModel.Convert(cues[0].Objects[0].Image.At(0, 0)); got != (color.NRGBA{R: 255, G: 255, B: 255, A: 255}) {
		t.Fatalf("ink = %v, want opaque white", got)
	}
}

func TestStrictPGSObjectsOfTwoAndInPieces(t *testing.T) {
	top, bottom := bar(30), bar(40)
	whole := runLengths(bottom...)
	first, rest := whole[:len(whole)/3], whole[len(whole)/3:]
	middle, last := rest[:len(rest)/2], rest[len(rest)/2:]
	declared := len(whole) + 4
	pieces := set(
		pgsSeg(pgsSegODS, pgsFirst(1, 0x80, declared, len(bottom[0]), len(bottom), first)),
		pgsSeg(pgsSegODS, append(beBytes(uint16(1), byte(0), byte(0x00)), middle...)),
		pgsSeg(pgsSegODS, append(beBytes(uint16(1), byte(0), byte(0x40)), last...)),
	)
	block := set(
		pcsOf(0, 0x80, 0, 0, refOf(0, 0, 100, 60), refOf(1, 0x40, 800, 900)),
		paletteOf(0, inkWhite), objectOf(0, len(top[0]), len(top), runLengths(top...)), pieces, endSegment)

	cues, _, err := decodeStrict(timedSet{500, block}, timedSet{900, clears(1)})
	if err != nil {
		t.Fatal(err)
	}
	if len(cues) != 1 || !cues[0].Forced || len(cues[0].Objects) != 2 {
		t.Fatalf("cues = %+v, want one forced cue of two objects", cues)
	}
	if o := cues[0].Objects[0]; o.X != 100 || o.Y != 60 || !slices.Equal(seen(o), inked(top)) {
		t.Fatalf("first object at (%d,%d) shows %q", o.X, o.Y, seen(o))
	}
	if o := cues[0].Objects[1]; o.X != 800 || o.Y != 900 || !slices.Equal(seen(o), inked(bottom)) {
		t.Fatalf("object sent in pieces at (%d,%d) shows %q", o.X, o.Y, seen(o))
	}
}

func TestStrictPGSKeepsAnEpochsObjects(t *testing.T) {
	again := set(pcsOf(2, 0, 0, 0, refOf(0, 0, 100, 900)), endSegment)
	cues, _, err := decodeStrict(
		timedSet{1000, shows(0, 0x80, false, bar(12))},
		timedSet{2000, clears(1)},
		timedSet{3000, again}, // names object 0 and palette 0 without sending them
		timedSet{4000, clears(3)},
	)
	if err != nil || len(cues) != 2 || !slices.Equal(seen(cues[1].Objects[0]), seen(cues[0].Objects[0])) {
		t.Fatalf("cues = %+v, err = %v, want the same picture shown twice", cues, err)
	}

	// An acquisition point starts a new epoch, so what it does not resend is gone.
	_, _, err = decodeStrict(
		timedSet{1000, shows(0, 0x80, false, bar(12))},
		timedSet{2000, set(pcsOf(1, 0x40, 0, 0, refOf(0, 0, 100, 900)), paletteOf(0, inkWhite), endSegment)},
	)
	if !errors.Is(err, ErrBadFile) || !strings.Contains(err.Error(), "object 0") {
		t.Fatalf("an object from before an acquisition point: err = %v", err)
	}
}

func TestStrictPGSEndsCues(t *testing.T) {
	rows := bar(12)
	t.Run("the next picture ends the one before it", func(t *testing.T) {
		cues, _, err := decodeStrict(timedSet{1000, shows(0, 0x80, false, rows)}, timedSet{2500, shows(1, 0, false, rows)}, timedSet{4000, clears(2)})
		if err != nil || len(cues) != 2 || cues[0].EndMs != 2500 || cues[1].StartMs != 2500 || cues[1].EndMs != 4000 {
			t.Fatalf("cues = %+v, err = %v", cues, err)
		}
	})
	t.Run("a cue nothing ends lasts the usual time", func(t *testing.T) {
		cues, _, err := decodeStrict(timedSet{1000, shows(0, 0x80, false, rows)})
		if err != nil || len(cues) != 1 || cues[0].EndMs != 1000+defaultMaxCueDurationMs {
			t.Fatalf("cues = %+v, err = %v", cues, err)
		}
	})
	t.Run("a cue before the start of the film begins at it", func(t *testing.T) {
		cues, _, err := decodeStrict(timedSet{-400, shows(0, 0x80, false, rows)}, timedSet{900, clears(1)})
		if err != nil || len(cues) != 1 || cues[0].StartMs != 0 || cues[0].EndMs != 900 {
			t.Fatalf("cues = %+v, err = %v", cues, err)
		}
	})
	t.Run("a picture off the canvas shows nothing and costs nothing", func(t *testing.T) {
		offscreen := set(pcsOf(0, 0x80, 0, 0, refOf(0, 0, 1919+100, 2000)), paletteOf(0, inkWhite),
			objectOf(0, len(rows[0]), len(rows), runLengths(rows...)), endSegment)
		cues, stats, err := decodeStrict(timedSet{1000, offscreen}, timedSet{2000, clears(1)})
		if err != nil || len(cues) != 0 || stats.blank != 1 || stats.unreadable != 0 {
			t.Fatalf("cues = %+v, stats = %+v, err = %v", cues, stats, err)
		}
	})
}

// A display set that comes before the one ahead of it puts the clock of the track back, and the cues it
// passes over would vanish without a count: the track is refused, not read.
func TestStrictPGSRefusesATrackWhoseTimeTurnsBack(t *testing.T) {
	rows := bar(12)
	for _, tc := range []struct {
		name string
		sets []timedSet
	}{
		{"each picture before the one it follows", []timedSet{
			{5000, shows(0, 0x80, false, rows)}, {4000, shows(1, 0, false, rows)}, {3000, shows(2, 0, false, rows)},
			{2000, shows(3, 0, false, rows)}, {2500, clears(4)}}},
		{"a clear before its picture", []timedSet{{5000, shows(0, 0x80, false, rows)}, {4000, clears(1)}}},
		{"a palette update before its picture", []timedSet{{5000, shows(0, 0x80, false, rows)}, {4999, set(pcsOf(1, 0, 0x80, 0), endSegment)}}},
		{"before the start of the film", []timedSet{{-100, shows(0, 0x80, false, rows)}, {-200, clears(1)}}},
	} {
		_, _, err := decodeStrict(tc.sets...)
		if !errors.Is(err, ErrBadFile) || !strings.Contains(err.Error(), "follows") {
			t.Errorf("%s: err = %v, want a refusal of the display set that turns back", tc.name, err)
		}
	}
	t.Run("the same time is not turning back", func(t *testing.T) {
		cues, _, err := decodeStrict(timedSet{1000, shows(0, 0x80, false, rows)}, timedSet{2000, clears(1)},
			timedSet{2000, shows(0, 0x80, false, rows)}, timedSet{3000, clears(1)})
		if err != nil || len(cues) != 2 {
			t.Fatalf("cues = %+v, err = %v", cues, err)
		}
	})
}

// A cue that no time was left for shows nothing and is counted as lost, like a picture that cannot be read: a
// track that does it often has not the timing its text needs, and must not pass for a clean one by losing the
// cues without a count.
func TestStrictPGSCountsACueThatHadNoTimeOnScreen(t *testing.T) {
	rows := bar(12)
	track := func(replaced int) []timedSet {
		var sets []timedSet
		for i := range 100 {
			at := int64(i) * 2000
			if i < replaced { // The next picture comes at the moment this one does.
				sets = append(sets, timedSet{at, shows(0, 0x80, false, rows)})
			}
			sets = append(sets, timedSet{at, shows(0, 0x80, false, rows)}, timedSet{at + 1000, clears(1)})
		}
		return sets
	}
	if cues, stats, err := decodeStrict(track(1)...); err != nil || len(cues) != 100 || stats.noTime != 1 {
		t.Fatalf("one cue of a hundred replaced as it appeared: %d cues, %+v, err = %v", len(cues), stats, err)
	}
	if _, stats, err := decodeStrict(track(2)...); !errors.Is(err, ErrBadFile) || stats.noTime != 2 {
		t.Fatalf("two cues of a hundred replaced as they appeared: %+v, err = %v", stats, err)
	}

	t.Run("a cue over before the film began", func(t *testing.T) {
		sets := append([]timedSet{{-900, shows(0, 0x80, false, rows)}, {-400, clears(1)}}, track(0)...)
		cues, stats, err := decodeStrict(sets...)
		if len(cues) != 100 || stats.noTime != 1 || err != nil {
			t.Fatalf("%d cues, %+v, err = %v", len(cues), stats, err)
		}
	})
}

func TestStrictPGSPaletteUpdates(t *testing.T) {
	update := func(number uint16, entry [5]byte) []byte {
		return set(pcsOf(number, 0, 0x80, 0), paletteOf(0, entry), endSegment)
	}
	rows := bar(12)
	t.Run("a fade out is one cue", func(t *testing.T) {
		faded := [5]byte{1, 235, 128, 128, 90}
		cues, stats, err := decodeStrict(
			timedSet{1000, shows(0, 0x80, false, rows)},
			timedSet{2000, update(1, faded)},
			timedSet{2200, update(2, inkFaint)},
			timedSet{2400, clears(3)},
		)
		if err != nil || len(cues) != 1 || cues[0].StartMs != 1000 || cues[0].EndMs != 2400 || stats.displaySets != 4 {
			t.Fatalf("cues = %+v, stats = %+v, err = %v", cues, stats, err)
		}
		// It is read as it was when it began, not as the fade left it.
		if _, _, _, a := cues[0].Objects[0].Image.At(0, 0).RGBA(); a != 0xffff {
			t.Fatalf("the text is read at alpha %#x, want it opaque", a)
		}
	})
	t.Run("a fade in is read as it comes in", func(t *testing.T) {
		hidden := set(pcsOf(0, 0x80, 0, 0, refOf(0, 0, 100, 900)), paletteOf(0, inkFaint),
			objectOf(0, len(rows[0]), len(rows), runLengths(rows...)), endSegment)
		cues, stats, err := decodeStrict(
			timedSet{1000, hidden},
			timedSet{1200, update(1, inkWhite)},
			timedSet{3000, clears(2)},
		)
		if err != nil || len(cues) != 1 || cues[0].StartMs != 1000 || cues[0].EndMs != 3000 || stats.blank != 0 {
			t.Fatalf("cues = %+v, stats = %+v, err = %v", cues, stats, err)
		}
		if !slices.Equal(seen(cues[0].Objects[0]), inked(rows)) {
			t.Fatalf("the text shows %q", seen(cues[0].Objects[0]))
		}
	})
	t.Run("a cue that never becomes visible is not a cue", func(t *testing.T) {
		hidden := set(pcsOf(0, 0x80, 0, 0, refOf(0, 0, 100, 900)), paletteOf(0, inkFaint),
			objectOf(0, len(rows[0]), len(rows), runLengths(rows...)), endSegment)
		cues, stats, err := decodeStrict(timedSet{1000, hidden}, timedSet{2000, clears(1)})
		if err != nil || len(cues) != 0 || stats.blank != 1 {
			t.Fatalf("cues = %+v, stats = %+v, err = %v", cues, stats, err)
		}
	})
}

func TestStrictPGSToleratesWhatPlayersDo(t *testing.T) {
	rows := bar(12)
	withoutEnd := set(pcsOf(0, 0x80, 0, 0, refOf(0, 0, 100, 900)), paletteOf(0, inkWhite),
		objectOf(0, len(rows[0]), len(rows), runLengths(rows...)))
	withStray := append(slices.Clone(shows(0, 0x80, false, rows)), 0, 0)
	withWindow := set(pcsOf(0, 0x80, 0, 0, refOf(0, 0, 100, 900)), pgsSeg(pgsSegWDS, make([]byte, 10)), paletteOf(0, inkWhite),
		objectOf(0, len(rows[0]), len(rows), runLengths(rows...)), endSegment)
	// The crop rectangle is read past and ignored.
	withCrop := set(pcsOf(0, 0x80, 0, 0, append(refOf(0, 0x80, 100, 900), make([]byte, 8)...)), paletteOf(0, inkWhite),
		objectOf(0, len(rows[0]), len(rows), runLengths(rows...)), endSegment)
	// The last row of a picture may leave out its end of line.
	rle := runLengths(rows...)
	withoutLastEOL := set(pcsOf(0, 0x80, 0, 0, refOf(0, 0, 100, 900)), paletteOf(0, inkWhite),
		objectOf(0, len(rows[0]), len(rows), rle[:len(rle)-2]), endSegment)

	for name, block := range map[string][]byte{"no end segment": withoutEnd, "stray bytes after the end": withStray,
		"a window segment": withWindow, "a crop": withCrop, "no last end of line": withoutLastEOL} {
		cues, _, err := decodeStrict(timedSet{1000, block}, timedSet{2000, clears(1)})
		if err != nil || len(cues) != 1 || !slices.Equal(seen(cues[0].Objects[0]), inked(rows)) {
			t.Errorf("%s: cues = %+v, err = %v", name, cues, err)
		}
	}
}

func TestStrictPGSRefusesAStructureThatIsBroken(t *testing.T) {
	rows := bar(12)
	ink := objectOf(0, len(rows[0]), len(rows), runLengths(rows...))
	show := pcsOf(0, 0x80, 0, 0, refOf(0, 0, 100, 900))
	manyObjects := func(n int) []byte {
		var objects [][]byte
		for id := range n {
			objects = append(objects, objectOf(uint16(id), 1, 1, []byte{1, 0, 0}))
		}
		return set(append([][]byte{show, paletteOf(0, inkWhite)}, append(objects, endSegment)...)...)
	}
	bigPictures := func(n int) []byte { // 1920x1080 apiece, about 2 MB each once expanded
		solid := bytes.Repeat([]byte{0, 0xC0 | 7, 0x80, 1, 0, 0}, 1080)
		var objects [][]byte
		for id := range n {
			objects = append(objects, objectOf(uint16(id), 1920, 1080, solid))
		}
		return set(append([][]byte{show, paletteOf(0, inkWhite)}, append(objects, endSegment)...)...)
	}
	palettes := func(n int) []byte {
		var all [][]byte
		for id := range n {
			all = append(all, paletteOf(byte(id), inkWhite))
		}
		return set(append(append([][]byte{show}, all...), ink, endSegment)...)
	}
	otherObject := func(flags byte, body []byte) []byte {
		return set(show, paletteOf(0, inkWhite), pgsSeg(pgsSegODS, append(beBytes(uint16(0), byte(0), flags), body...)), endSegment)
	}

	for _, tc := range []struct {
		name  string
		block []byte
		want  string
	}{
		{"a segment longer than its block", set(show, []byte{pgsSegPDS, 0, 32, 0, 1}), "past its block"},
		{"a cut-short segment header", set(show, []byte{pgsSegPDS, 0}), "cut short"},
		{"an unknown segment", set(show, pgsSeg(0x99, nil), endSegment), "unknown segment"},
		{"a block without a composition", set(paletteOf(0, inkWhite), endSegment), "not a composition"},
		{"an empty block", nil, "cut short"},
		{"two compositions", set(show, show, endSegment), "two compositions"},
		{"segments after the end", set(show, endSegment, paletteOf(0, inkWhite)), "follow the end"},
		{"a short composition", pgsSeg(pgsSegPCS, make([]byte, 10)), "composition segment"},
		{"a canvas with no width", set(pcsSized(0, 1080, 0, 0x80, 0, 0), endSegment), "canvas"},
		{"a canvas too wide", set(pcsSized(4097, 1080, 0, 0x80, 0, 0), endSegment), "canvas"},
		{"three objects shown at once", set(pcsOf(0, 0x80, 0, 0, refOf(0, 0, 0, 0), refOf(1, 0, 0, 0), refOf(2, 0, 0, 0)), endSegment), "at most 2"},
		{"a cut-short composition object", set(pgsSeg(pgsSegPCS, beBytes(uint16(1920), uint16(1080), byte(0x10), uint16(0), byte(0x80), byte(0), byte(0), byte(1))), endSegment), "cut short"},
		{"a cut-short crop", set(pcsOf(0, 0x80, 0, 0, refOf(0, 0x80, 0, 0)), endSegment), "crop"},
		{"a palette with half an entry", set(show, pgsSeg(pgsSegPDS, []byte{0, 0, 1, 2, 3}), endSegment), "whole entries"},
		{"a palette with no header", set(show, pgsSeg(pgsSegPDS, []byte{0}), endSegment), "whole entries"},
		{"nine palettes in an epoch", palettes(9), "more than 8 palettes"},
		{"a palette that is not defined", set(pcsOf(0, 0x80, 0, 5, refOf(0, 0, 0, 0)), paletteOf(0, inkWhite), ink, endSegment), "palette 5"},
		{"an object that is not defined", set(pcsOf(0, 0x80, 0, 0, refOf(7, 0, 0, 0)), paletteOf(0, inkWhite), ink, endSegment), "object 7"},
		{"a palette update that is not defined", set(pcsOf(0, 0x80, 0x80, 3), endSegment), "palette 3"},
		{"a continuation of a picture never begun", otherObject(0x40, []byte{1, 2, 3}), "never begun"},
		{"a continuation of a finished picture", set(show, paletteOf(0, inkWhite), ink, pgsSeg(pgsSegODS, beBytes(uint16(0), byte(0), byte(0x40), byte(1))), endSegment), "never begun"},
		{"an object header cut short", otherObject(0xC0, []byte{0, 0, 9, 0, 5}), "object header"},
		{"an object with no room for its size", otherObject(0xC0, []byte{0, 0, 3, 0, 5, 0, 5}), "declares 3"},
		{"an object of more data than any picture", otherObject(0xC0, []byte{0x50, 0, 0, 0, 5, 0, 5}), "declares 5242880"},
		{"more data than an object declared", otherObject(0xC0, []byte{0, 0, 6, 0, 1, 0, 1, 1, 0, 0}), "more than the 2 bytes"},
		{"sixty-five objects in an epoch", manyObjects(65), "more than 64 objects"},
		{"more picture than an epoch can hold", bigPictures(9), "bytes of pictures"},
	} {
		_, _, err := decodeStrict(timedSet{1000, tc.block})
		if !errors.Is(err, ErrBadFile) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want a refusal mentioning %q", tc.name, err, tc.want)
		}
	}

	// What stays under each limit is read.
	for name, block := range map[string][]byte{"sixty-four objects": manyObjects(64), "eight palettes": palettes(8), "eight big pictures": bigPictures(8)} {
		if _, _, err := decodeStrict(timedSet{1000, block}, timedSet{2000, clears(1)}); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	t.Run("an object continued past what it declared", func(t *testing.T) {
		// The first segment sends part of the data, the next more than is left.
		first := pgsSeg(pgsSegODS, pgsFirst(0, 0x80, 4+4, 2, 2, []byte{1, 1}))
		next := pgsSeg(pgsSegODS, append(beBytes(uint16(0), byte(0), byte(0x40)), 0, 0, 1, 1, 0, 0))
		_, _, err := decodeStrict(timedSet{1000, set(show, paletteOf(0, inkWhite), first, next, endSegment)})
		if !errors.Is(err, ErrBadFile) || !strings.Contains(err.Error(), "more than the 4 bytes") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestStrictPGSCompositionNumbers(t *testing.T) {
	rows := bar(12)
	type step struct {
		number uint16
		forced bool
	}
	for _, tc := range []struct {
		name  string
		steps []step
		// refused is the index of the display set whose reading refuses the track, or -1.
		refused int
	}{
		{"counting up", []step{{0, false}, {1, false}, {2, false}, {3, false}}, -1},
		{"a track that starts anywhere", []step{{7, false}, {8, false}, {9, false}}, -1},
		{"a number repeated", []step{{0, false}, {1, false}, {1, false}}, -1},
		{"starting over at zero", []step{{4, false}, {5, false}, {0, false}, {1, false}}, -1},
		{"the numbers wrapping round", []step{{65534, false}, {65535, false}, {0, false}, {1, false}}, -1},
		{"a gap", []step{{0, false}, {1, false}, {3, false}}, 2},
		{"a number turning back", []step{{0, false}, {1, false}, {2, false}, {1, false}}, 3},
		{"a forced track with gaps and turns", []step{{3, true}, {9, true}, {4, true}, {20, true}}, -1},
		{"an unforced object after a gap", []step{{3, true}, {9, true}, {10, false}}, 2},
		{"a gap after an unforced object", []step{{3, false}, {9, true}}, 1},
	} {
		dec := newStrictPGS(func(DecodedCue) error { return nil })
		refused := -1
		for i, s := range tc.steps {
			if err := dec.Feed(int64(i)*1000, shows(s.number, 0x80, s.forced, rows)); err != nil {
				if !errors.Is(err, ErrBadFile) || !strings.Contains(err.Error(), "composition number") {
					t.Errorf("%s: err = %v", tc.name, err)
				}
				refused = i
				break
			}
		}
		if refused != tc.refused {
			t.Errorf("%s: refused at display set %d, want %d", tc.name, refused, tc.refused)
		}
	}
}

func TestStrictPGSCountsPicturesItCannotRead(t *testing.T) {
	ink := func(w, h int, rle []byte) []byte { return objectOf(0, w, h, rle) }
	show := func(object []byte) []byte {
		return set(pcsOf(0, 0x80, 0, 0, refOf(0, 0, 100, 900)), paletteOf(0, inkWhite), object, endSegment)
	}
	unfinished := pgsSeg(pgsSegODS, pgsFirst(0, 0x80, 4+7, 4, 1, []byte{1, 1, 1, 1, 0, 0, 0})) // no last segment
	short := pgsSeg(pgsSegODS, pgsFirst(0, 0xC0, 4+30, 4, 1, []byte{1, 1, 1, 1, 0, 0}))        // declared 30, sent 6
	tall := slices.Repeat([]string{strings.Repeat("1", 2000)}, 2000)                           // 4 million pixels, a whole picture of them
	bigCanvas := set(pcsSized(4096, 4096, 0, 0x80, 0, 0, refOf(0, 0, 0, 0)), paletteOf(0, inkWhite), ink(2000, 2000, runLengths(tall...)), endSegment)

	for _, tc := range []struct {
		name  string
		block []byte
	}{
		{"a row that ends early", show(ink(4, 1, []byte{1, 1, 1, 0, 0}))},
		{"a row that runs past its end", show(ink(4, 1, []byte{0, 0x85, 1, 0, 0}))},
		{"a pixel after a full row", show(ink(4, 1, []byte{1, 1, 1, 1, 1, 0, 0}))},
		{"a row too few", show(ink(4, 2, runLengths("1111")))},
		{"a row too many", show(ink(4, 1, runLengths("1111", "1111")))},
		{"a run of no length", show(ink(4, 1, []byte{1, 1, 1, 0, 0x80, 1, 1, 0, 0}))},
		{"a long run of no length", show(ink(4, 1, []byte{1, 1, 1, 1, 0, 0x40, 0, 0, 0}))},
		{"data cut off after a marker", show(ink(4, 1, []byte{1, 1, 1, 1, 0}))},
		{"data cut off in a run", show(ink(4, 1, []byte{1, 1, 1, 0, 0xC0, 0}))},
		{"no data at all", show(ink(4, 1, nil))},
		{"a picture of no width", show(ink(0, 2, []byte{0, 0, 0, 0}))},
		{"a picture wider than the canvas", show(ink(1921, 1, runLengths(strings.Repeat("1", 1921))))},
		{"a picture past the pixel limit", bigCanvas},
		{"less data than declared", show(short)},
		{"an object never finished", show(unfinished)},
	} {
		cues, stats, err := decodeStrict(timedSet{1000, tc.block}, timedSet{2000, clears(1)})
		if len(cues) != 0 || stats.unreadable != 1 {
			t.Errorf("%s: cues = %+v, stats = %+v", tc.name, cues, stats)
		}
		// One cue lost of one is far past the share a track may lose.
		if !errors.Is(err, ErrBadFile) {
			t.Errorf("%s: err = %v", tc.name, err)
		}
	}

	t.Run("an unreadable picture stays in the epoch", func(t *testing.T) {
		again := set(pcsOf(2, 0, 0, 0, refOf(0, 0, 100, 900)), endSegment)
		_, stats, _ := decodeStrict(timedSet{1000, show(ink(4, 1, []byte{1, 0, 0}))}, timedSet{2000, clears(1)}, timedSet{3000, again})
		if stats.unreadable != 2 {
			t.Fatalf("stats = %+v, want both cues lost and no refusal for an undefined object", stats)
		}
	})
}

// unfinishedObject begins object id with the most data a picture may declare
// and sends n bytes of it, without ever sending the end of it.
func unfinishedObject(id uint16, n int) []byte {
	const room = 65_000 // a segment holds at most 65535 bytes
	chunk := bytes.Repeat([]byte{0}, min(n, room))
	segments := [][]byte{pgsSeg(pgsSegODS, pgsFirst(id, 0x80, maxPGSObjectBytes+4, 8, 8, chunk))}
	for sent := len(chunk); sent < n; sent += room {
		segments = append(segments, pgsSeg(pgsSegODS, append(beBytes(id, byte(0), byte(0x00)), bytes.Repeat([]byte{0}, min(room, n-sent))...)))
	}
	return set(segments...)
}

func TestStrictPGSBoundsTheDataOfPicturesStillArriving(t *testing.T) {
	arriving := func(objects int) []byte {
		parts := [][]byte{pcsOf(0, 0x80, 0, 0)}
		for id := range objects {
			parts = append(parts, unfinishedObject(uint16(id), 3_900_000))
		}
		return set(append(parts, endSegment)...)
	}
	if err := newStrictPGS(nil).Feed(0, arriving(4)); err != nil { // 15.6 MB, under the 16 MiB
		t.Fatalf("four pictures arriving: %v", err)
	}
	if err := newStrictPGS(nil).Feed(0, arriving(5)); !errors.Is(err, ErrBadFile) || !strings.Contains(err.Error(), "bytes of pictures") {
		t.Fatalf("five pictures arriving: err = %v", err)
	}
}

func TestStrictPGSReadsColoursForTheSizeOfTheCanvas(t *testing.T) {
	red := [5]byte{1, 81, 240, 90, 255} // saturated, where the two matrices part
	if ycbcrToNRGBA(81, 240, 90, 255, true) == ycbcrToNRGBA(81, 240, 90, 255, false) {
		t.Fatal("the colour does not tell the matrices apart")
	}
	for _, tc := range []struct {
		w, h int
		hd   bool
	}{{1920, 1080, true}, {720, 480, false}} {
		block := set(pcsSized(tc.w, tc.h, 0, 0x80, 0, 0, refOf(0, 0, 0, 0)), paletteOf(0, red),
			objectOf(0, 2, 1, runLengths("11")), endSegment)
		cues, _, err := decodeStrict(timedSet{0, block}, timedSet{100, set(pcsSized(tc.w, tc.h, 1, 0, 0, 0), endSegment)})
		if err != nil || len(cues) != 1 {
			t.Fatalf("%dx%d: cues = %+v, err = %v", tc.w, tc.h, cues, err)
		}
		if got, want := color.NRGBAModel.Convert(cues[0].Objects[0].Image.At(0, 0)), ycbcrToNRGBA(81, 240, 90, 255, tc.hd); got != want {
			t.Errorf("%dx%d: colour %v, want %v", tc.w, tc.h, got, want)
		}
	}
}

func TestStrictPGSRefusesATrackThatLosesMoreThanOneCueInAHundred(t *testing.T) {
	unreadable := set(pcsOf(0, 0x80, 0, 0, refOf(0, 0, 0, 0)), paletteOf(0, inkWhite), objectOf(0, 4, 1, []byte{1, 0, 0}), endSegment)
	track := func(lost int) []timedSet {
		var sets []timedSet
		for i := range 100 {
			picture := shows(0, 0x80, false, bar(12))
			if i < lost {
				picture = unreadable
			}
			sets = append(sets, timedSet{int64(i) * 2000, picture}, timedSet{int64(i)*2000 + 1000, clears(1)})
		}
		return sets
	}
	if cues, stats, err := decodeStrict(track(1)...); err != nil || len(cues) != 99 || stats.unreadable != 1 {
		t.Fatalf("one cue of a hundred lost: %d cues, %+v, err = %v", len(cues), stats, err)
	}
	if _, _, err := decodeStrict(track(2)...); !errors.Is(err, ErrBadFile) {
		t.Fatalf("two cues of a hundred lost: err = %v", err)
	}
}

// A track that shows more cues than a film's subtitles do is refused as the cue past the limit begins, whatever
// becomes of the cues before it: each costs work, and those that are lost or show nothing are not in the text.
func TestStrictPGSRefusesATrackOfMoreCuesThanAFilmHas(t *testing.T) {
	rows := bar(12)
	unreadable := set(pcsOf(0, 0x80, 0, 0, refOf(0, 0, 0, 0)), paletteOf(0, inkWhite), objectOf(0, 4, 1, []byte{1, 0, 0}), endSegment)
	offscreen := set(pcsOf(0, 0x80, 0, 0, refOf(0, 0, 1919+100, 2000)), paletteOf(0, inkWhite),
		objectOf(0, len(rows[0]), len(rows), runLengths(rows...)), endSegment)
	for _, tc := range []struct {
		name  string
		block []byte
	}{
		{"pictures that are read", shows(0, 0x80, false, rows)},
		{"pictures that cannot be read", unreadable},
		{"pictures that show nothing", offscreen},
	} {
		dec := newStrictPGS(func(DecodedCue) error { return nil })
		var err error
		fed := 0
		for err == nil && fed < maxDerivedCues+2 {
			err = dec.Feed(int64(fed), tc.block)
			fed++
		}
		if !errors.Is(err, ErrBadFile) || !strings.Contains(err.Error(), "more than 100000 cues") || fed != maxDerivedCues+1 {
			t.Errorf("%s: refused at display set %d with %v, want the cue after %d refused", tc.name, fed, err, maxDerivedCues)
		}
	}
}

func TestExpandObjectRuns(t *testing.T) {
	wide := strings.Repeat(".", 90) + strings.Repeat("2", 70) + "1" + strings.Repeat(".", 3) + "33"
	rows := []string{wide, strings.Repeat("1", len(wide)), strings.Repeat(".", len(wide))}
	pix, ok := expandObject(runLengths(rows...), len(wide), len(rows))
	if !ok {
		t.Fatal("a picture in all four forms of run was refused")
	}
	for y, row := range rows {
		for x, c := range []byte(row) {
			want := c - '0'
			if c == '.' {
				want = 0
			}
			if got := pix[y*len(wide)+x]; got != want {
				t.Fatalf("pixel (%d,%d) = %d, want %d", x, y, got, want)
			}
		}
	}
}
