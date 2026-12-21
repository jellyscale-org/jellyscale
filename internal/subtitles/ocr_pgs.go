package subtitles

import (
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
)

// The text read from a picture subtitle is stored once and served for as long
// as the film is, so unlike pgsDecoder, which shows a viewer the window they
// asked for and skips what it cannot read, strictPGS has to tell a damaged
// track from a clean one. It reads every display set of the track in order.
// A break in the structure of the track (a segment running past its block, an
// object that was never defined, a gap in the numbering, time that turns back)
// refuses the track; a picture that cannot be read costs its cue, which is
// counted, and a track that loses more than one cue in a hundred is refused too.

const (
	maxEpochPalettes = 8 // what a PGS decoder holds at once
	maxPGSRefs       = 2 // objects one composition can show

	// maxLostPercent is the share of a track's cues that may be lost, to
	// pictures that cannot be read or that were on screen for no time, before
	// the track is refused.
	maxLostPercent = 1

	// A track with more cues than this is not a film's subtitles. Each cue that
	// begins counts, whatever becomes of it: all of them cost work.
	maxDerivedCues = 100_000
)

// pgsStats is what one decode of a track saw, for the log.
type pgsStats struct {
	displaySets int
	cues        int // handed on
	unreadable  int // dropped because a picture could not be read
	noTime      int // dropped because no time was left to show them in
	blank       int // dropped because nothing was visible
}

// begun is every cue the track started, whatever became of it.
func (s pgsStats) begun() int { return s.cues + s.unreadable + s.noTime + s.blank }

// refuseLoss refuses a track that lost more than one cue in a hundred of total.
func refuseLoss(lost, total int) error {
	if lost*100 > total*maxLostPercent {
		return damaged("%d of %d cues are lost, to pictures that cannot be read or that were on screen for no time", lost, total)
	}
	return nil
}

// strictPGS decodes the display sets of one track, in order. Times are on
// whatever clock the caller feeds; they are not interpreted.
type strictPGS struct {
	emit func(DecodedCue) error

	canvas    BitmapCanvas
	palettes  map[uint8]color.Palette
	objects   map[uint16]*strictObject
	liveBytes int
	open      *strictCue
	stats     pgsStats

	// Display sets come in the order of time: one that does not would pass over
	// the cues between without a trace.
	lastPTS int64

	// Composition numbers count the display sets of a track. A gap means sets
	// are missing, which only a track holding nothing but forced cues may have,
	// as it is cut out of a longer one.
	lastNumber  uint16
	haveNumber  bool
	numberBreak string
	sawUnforced bool
}

func newStrictPGS(emit func(DecodedCue) error) *strictPGS {
	return &strictPGS{
		emit:     emit,
		palettes: make(map[uint8]color.Palette),
		objects:  make(map[uint16]*strictObject),
	}
}

type strictObject struct {
	w, h       int
	declared   int    // bytes of run-length data the first segment promised
	received   int    // bytes of it that have come
	rle        []byte // kept while the picture is being assembled
	pix        []byte // palette indices, once assembled and readable
	assembling bool
	// bad marks a picture that cannot be read. It stays in the epoch, so a
	// later composition that shows it loses its cue instead of failing the
	// track as an undefined object.
	bad bool
}

type pgsRef struct {
	id     uint16
	x, y   int
	forced bool
}

// pgsSet is what the composition segment of the display set being read says.
type pgsSet struct {
	number        uint16
	paletteUpdate bool
	paletteID     uint8
	refs          []pgsRef
}

type strictCue struct {
	start   int64
	forced  bool
	palette uint8
	refs    []strictShown
	objects []DecodedObject // what is visible; empty while the palette hides it
}

// strictShown keeps the object itself, as it was when the cue began: a later
// object segment with the same id replaces the epoch's entry, not this one.
type strictShown struct {
	object *strictObject
	x, y   int
}

func damaged(format string, args ...any) error {
	return fmt.Errorf("%w: pgs: "+format, append([]any{ErrBadFile}, args...)...)
}

// Feed reads one display set: the segments of one block, back to back, which
// begin with a composition segment and end with an end segment. ptsMs is when
// it takes effect.
func (s *strictPGS) Feed(ptsMs int64, block []byte) error {
	if s.stats.displaySets > 0 && ptsMs < s.lastPTS {
		return damaged("a display set at %d ms follows one at %d ms", ptsMs, s.lastPTS)
	}
	s.lastPTS = ptsMs
	s.stats.displaySets++
	var set pgsSet
	for first, rest := true, block; ; first = false {
		if len(rest) == 0 && !first {
			// Files that play everywhere leave the end segment out of a block.
			return s.commit(ptsMs, set)
		}
		if len(rest) < 3 {
			return damaged("a segment header is cut short at %d bytes", len(rest))
		}
		kind, size := rest[0], int(binary.BigEndian.Uint16(rest[1:3]))
		if 3+size > len(rest) {
			return damaged("a segment of %d bytes runs %d bytes past its block", size, 3+size-len(rest))
		}
		payload := rest[3 : 3+size]
		rest = rest[3+size:]
		if first && kind != pgsSegPCS {
			return damaged("a display set begins with segment %#x, not a composition", kind)
		}
		if !first && kind == pgsSegPCS {
			return damaged("two compositions in one display set")
		}
		var err error
		switch kind {
		case pgsSegPCS:
			err = s.parseComposition(payload, &set)
		case pgsSegPDS:
			err = s.parsePalette(payload)
		case pgsSegODS:
			err = s.parseObject(payload)
		case pgsSegWDS:
			// The windows only bound where objects may be drawn; objects carry their own place.
		case pgsSegEND:
			// One or two bytes after it cannot be a segment, and nothing is lost by them.
			if len(rest) >= 3 {
				return damaged("segments follow the end of a display set")
			}
			return s.commit(ptsMs, set)
		default:
			return damaged("unknown segment type %#x", kind)
		}
		if err != nil {
			return err
		}
	}
}

// Finish ends the track: the cue still on screen lasts as long as a cue does
// when nothing ends it, and the track is refused if too many cues were lost.
func (s *strictPGS) Finish() (pgsStats, error) {
	if s.open != nil {
		if err := s.closeCue(s.open.start + defaultMaxCueDurationMs); err != nil {
			return s.stats, err
		}
	}
	lost := s.stats.unreadable + s.stats.noTime
	return s.stats, refuseLoss(lost, s.stats.cues+lost)
}

func (s *strictPGS) parseComposition(p []byte, set *pgsSet) error {
	if len(p) < 11 {
		return damaged("a composition segment of %d bytes", len(p))
	}
	w, h := int(binary.BigEndian.Uint16(p[0:2])), int(binary.BigEndian.Uint16(p[2:4]))
	if w == 0 || h == 0 || w > MaxBitmapSide || h > MaxBitmapSide {
		return damaged("a canvas of %dx%d", w, h)
	}
	s.canvas = BitmapCanvas{Width: w, Height: h}
	set.number = binary.BigEndian.Uint16(p[5:7])
	if p[7]&0xC0 != 0 { // an epoch start or an acquisition point carries all it needs
		clear(s.objects)
		clear(s.palettes)
		s.liveBytes = 0
	}
	set.paletteUpdate = p[8]&0x80 != 0
	set.paletteID = p[9]

	count := int(p[10])
	if count > maxPGSRefs {
		return damaged("a composition shows %d objects, at most %d can be", count, maxPGSRefs)
	}
	rest := p[11:]
	for range count {
		if len(rest) < 8 {
			return damaged("a composition object is cut short")
		}
		flags := rest[3]
		set.refs = append(set.refs, pgsRef{
			id:     binary.BigEndian.Uint16(rest[0:2]),
			forced: flags&0x40 != 0,
			x:      int(binary.BigEndian.Uint16(rest[4:6])),
			y:      int(binary.BigEndian.Uint16(rest[6:8])),
		})
		rest = rest[8:]
		if flags&0x80 != 0 { // A crop rectangle follows. Text that is revealed bit by bit is read whole.
			if len(rest) < 8 {
				return damaged("a composition object's crop is cut short")
			}
			rest = rest[8:]
		}
	}
	return s.checkNumber(set)
}

// checkNumber refuses a track whose composition numbers skip or turn back,
// unless every object it shows is forced. Numbering that starts over at zero is
// how a track joined from parts looks, so it passes.
func (s *strictPGS) checkNumber(set *pgsSet) error {
	if !set.paletteUpdate {
		for _, ref := range set.refs {
			s.sawUnforced = s.sawUnforced || !ref.forced
		}
	}
	n, last := int(set.number), int(s.lastNumber)
	if s.haveNumber && s.numberBreak == "" && n != 0 && (n < last || n > last+1) {
		s.numberBreak = fmt.Sprintf("composition number %d follows %d", n, last)
	}
	s.lastNumber, s.haveNumber = set.number, true
	if s.numberBreak != "" && s.sawUnforced {
		return damaged("%s", s.numberBreak)
	}
	return nil
}

func (s *strictPGS) parsePalette(p []byte) error {
	if len(p) < 2 || (len(p)-2)%5 != 0 {
		return damaged("a palette segment of %d bytes holds no whole entries", len(p))
	}
	palette := s.palettes[p[0]]
	if palette == nil {
		if len(s.palettes) == maxEpochPalettes {
			return damaged("an epoch defines more than %d palettes", maxEpochPalettes)
		}
		// Entries that are never sent stay invisible.
		palette = make(color.Palette, 256)
		for i := range palette {
			palette[i] = color.NRGBA{}
		}
		s.palettes[p[0]] = palette
	}
	hd := s.canvas.Width >= 1280 || s.canvas.Height > 576
	for entry := p[2:]; len(entry) > 0; entry = entry[5:] {
		palette[entry[0]] = ycbcrToNRGBA(entry[1], entry[2], entry[3], entry[4], hd)
	}
	return nil
}

func (s *strictPGS) parseObject(p []byte) error {
	if len(p) < 4 {
		return damaged("an object segment of %d bytes", len(p))
	}
	id, flags, data := binary.BigEndian.Uint16(p[0:2]), p[3], p[4:]
	last := flags&0x40 != 0
	if flags&0x80 == 0 {
		o := s.objects[id]
		if o == nil || !o.assembling {
			return damaged("object %d continues a picture that was never begun", id)
		}
		return s.addData(id, o, data, last)
	}

	if len(data) < 7 {
		return damaged("an object header of %d bytes", len(data))
	}
	declared := int(data[0])<<16 | int(data[1])<<8 | int(data[2]) // counts the four bytes of size that follow
	w, h := int(binary.BigEndian.Uint16(data[3:5])), int(binary.BigEndian.Uint16(data[5:7]))
	if declared < 4 || declared-4 > maxPGSObjectBytes {
		return damaged("object %d declares %d bytes of data", id, declared)
	}
	s.dropObject(id)
	if len(s.objects) == maxPGSLiveObjects {
		return damaged("an epoch defines more than %d objects", maxPGSLiveObjects)
	}
	o := &strictObject{w: w, h: h, declared: declared - 4, assembling: true}
	o.bad = !validBitmapDims(w, h) || w > s.canvas.Width || h > s.canvas.Height
	s.objects[id] = o
	return s.addData(id, o, data[7:], last)
}

func (s *strictPGS) dropObject(id uint16) {
	if old, ok := s.objects[id]; ok {
		s.liveBytes -= len(old.rle) + len(old.pix)
		delete(s.objects, id)
	}
}

func (s *strictPGS) addData(id uint16, o *strictObject, chunk []byte, last bool) error {
	if o.received+len(chunk) > o.declared {
		return damaged("object %d carries more than the %d bytes it declared", id, o.declared)
	}
	o.received += len(chunk)
	if !o.bad {
		if s.liveBytes+len(chunk) > maxPGSDecoderBytes {
			return damaged("an epoch holds more than %d bytes of pictures", maxPGSDecoderBytes)
		}
		o.rle = append(o.rle, chunk...)
		s.liveBytes += len(chunk)
	}
	if !last {
		return nil
	}
	o.assembling = false
	return s.assemble(id, o)
}

// assemble turns the data of a finished object into its picture, or marks it
// unreadable. The data is dropped either way, so only pictures stay in memory.
func (s *strictPGS) assemble(id uint16, o *strictObject) error {
	s.liveBytes -= len(o.rle)
	rle := o.rle
	o.rle = nil
	if o.bad {
		return nil
	}
	if o.received < o.declared {
		o.bad = true
		return nil
	}
	pix, ok := expandObject(rle, o.w, o.h)
	if !ok {
		o.bad = true
		return nil
	}
	if s.liveBytes+len(pix) > maxPGSDecoderBytes {
		return damaged("an epoch holds more than %d bytes of pictures", maxPGSDecoderBytes)
	}
	o.pix = pix
	s.liveBytes += len(pix)
	return nil
}

// expandObject unpacks a run-length picture into palette indices. Every row has
// to end exactly at the declared width and there have to be exactly as many rows
// as the height says: a picture that does not is damaged, and reading it
// anyway would read letters off the wrong rows. The last row may leave out its
// end of line, since its width and the height already say where it ends.
func expandObject(rle []byte, w, h int) ([]byte, bool) {
	pix := make([]byte, w*h)
	x, y := 0, 0
	for i := 0; i < len(rle); {
		if y == h {
			return nil, false
		}
		b := rle[i]
		i++
		if b != 0 {
			if x == w {
				return nil, false
			}
			pix[y*w+x] = b
			x++
			continue
		}
		if i == len(rle) {
			return nil, false
		}
		c := rle[i]
		i++
		if c == 0 {
			if x != w {
				return nil, false
			}
			x, y = 0, y+1
			continue
		}
		count := int(c & 0x3F)
		if c&0x40 != 0 {
			if i == len(rle) {
				return nil, false
			}
			count = count<<8 | int(rle[i])
			i++
		}
		var index byte
		if c&0x80 != 0 {
			if i == len(rle) {
				return nil, false
			}
			index = rle[i]
			i++
		}
		if count == 0 || x+count > w {
			return nil, false
		}
		if index != 0 { // index 0 is what the picture started as
			row := pix[y*w+x : y*w+x+count]
			for j := range row {
				row[j] = index
			}
		}
		x += count
	}
	if y == h-1 && x == w {
		y++
	}
	return pix, y == h
}

// endSet marks every object still being assembled as unreadable, as the display
// set that carried it has ended.
func (s *strictPGS) endSet() {
	for _, o := range s.objects {
		if o.assembling {
			o.assembling, o.bad = false, true
			s.liveBytes -= len(o.rle)
			o.rle = nil
		}
	}
}

func (s *strictPGS) commit(ptsMs int64, set pgsSet) error {
	s.endSet()
	if set.paletteUpdate {
		return s.recolour(set.paletteID)
	}
	if err := s.closeCue(ptsMs); err != nil {
		return err
	}
	if len(set.refs) == 0 { // nothing is shown
		return nil
	}
	return s.openCue(ptsMs, set)
}

// recolour is a palette update: the picture on screen stays, so no cue starts or
// ends. A cue that began fully transparent is a fade in, and shows what it fades
// in to; a fade out or a recolouring leaves the text as it began.
func (s *strictPGS) recolour(id uint8) error {
	if _, ok := s.palettes[id]; !ok {
		return damaged("a palette update names palette %d, which is not defined", id)
	}
	if s.open == nil || len(s.open.objects) > 0 {
		return nil
	}
	s.open.palette = id
	return s.show(s.open)
}

func (s *strictPGS) openCue(ptsMs int64, set pgsSet) error {
	if s.stats.begun() >= maxDerivedCues {
		return damaged("more than %d cues", maxDerivedCues)
	}
	if _, ok := s.palettes[set.paletteID]; !ok {
		return damaged("a composition names palette %d, which is not defined", set.paletteID)
	}
	cue := &strictCue{start: ptsMs, palette: set.paletteID}
	readable := true
	for _, ref := range set.refs {
		o, ok := s.objects[ref.id]
		if !ok {
			return damaged("a composition shows object %d, which is not defined", ref.id)
		}
		readable = readable && !o.bad
		cue.forced = cue.forced || ref.forced
		cue.refs = append(cue.refs, strictShown{object: o, x: ref.x, y: ref.y})
	}
	if !readable {
		s.stats.unreadable++
		return nil
	}
	if err := s.show(cue); err != nil {
		return err
	}
	s.open = cue
	return nil
}

// show draws the cue's objects with its palette. The objects a cue is made of
// are copies, so the epoch can move on.
func (s *strictPGS) show(cue *strictCue) error {
	budget := decodeBudget{remaining: MaxWindowDecodedBytes}
	cue.objects = nil
	for _, shown := range cue.refs {
		o := shown.object
		picture := &image.Paletted{Pix: o.pix, Stride: o.w, Rect: image.Rect(0, 0, o.w, o.h), Palette: s.palettes[cue.palette]}
		object, err := budget.cropTransparent(shown.x, shown.y, picture, s.canvas)
		if err != nil {
			return err
		}
		if object.Image != nil {
			cue.objects = append(cue.objects, object)
		}
	}
	return nil
}

// closeCue ends the cue on screen at endMs. A cue that was never visible is not
// a lost cue. One that no time was left for is: a following display set came at
// the moment it appeared, or it was over before the film began, and a track that
// does that often has not the timing its text needs.
func (s *strictPGS) closeCue(endMs int64) error {
	cue := s.open
	s.open = nil
	if cue == nil {
		return nil
	}
	if len(cue.objects) == 0 {
		s.stats.blank++
		return nil
	}
	start := max(cue.start, 0)
	if endMs <= start {
		s.stats.noTime++
		return nil
	}
	s.stats.cues++
	return s.emit(DecodedCue{StartMs: start, EndMs: endMs, Forced: cue.forced, Objects: cue.objects})
}
