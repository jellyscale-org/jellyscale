//go:build integration

package collection_test

// Synthetic films patched byte by byte, for what ffmpeg can't be asked to write.

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strings"
	"testing"
)

// sampledBlock is the size of each of the five blocks a content identity samples.
const sampledBlock = 32 << 10

func replacedOnce(t *testing.T, body []byte, from int, old, new string) []byte {
	t.Helper()
	at := bytes.Index(body[from:], []byte(old))
	if at < 0 || len(old) != len(new) {
		t.Fatalf("the fixture has no %q to make %q of", old, new)
	}
	patched := bytes.Clone(body)
	copy(patched[from+at:], new)
	return patched
}

// withoutBoxes renames every MP4 box of a kind to free space, which hides it.
func withoutBoxes(t *testing.T, body []byte, kind string) []byte {
	t.Helper()
	if !bytes.Contains(body, []byte(kind)) {
		t.Fatalf("the fixture has no %s box", kind)
	}
	return bytes.ReplaceAll(body, []byte(kind), []byte("free"))
}

// lastBox is where the type of the last box of a kind begins. ffmpeg writes the
// chapter text track last.
func lastBox(t *testing.T, body []byte, kind string) int {
	t.Helper()
	at := bytes.LastIndex(body, []byte(kind))
	if at < 0 {
		t.Fatalf("the fixture has no %s box", kind)
	}
	return at
}

func word(body []byte, at int) int { return int(binary.BigEndian.Uint32(body[at:])) }

// mp4LanguageAtEnd is a film whose index is at the end, and the same film with
// its second sound track's language changed where no sampled block reaches.
func mp4LanguageAtEnd(t *testing.T) (original, edited []byte) {
	t.Helper()
	original = madeFilm(t, ".mp4", slices.Concat(picture("320x180", "240"), tone("240"), tone("240"), []string{
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-r", "4", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=fre"})...)
	// The third media header is the second sound track's. Its packed language
	// follows the version, two times, the time scale and the duration.
	at := 0
	for range 3 {
		at += 4 + bytes.Index(original[at+4:], []byte("mdhd"))
	}
	at += 4 + 20
	packed := func(language string) uint16 {
		return uint16(language[0]-0x60)<<10 | uint16(language[1]-0x60)<<5 | uint16(language[2]-0x60)
	}
	if binary.BigEndian.Uint16(original[at:]) != packed("fre") || at >= len(original)-sampledBlock {
		t.Fatalf("the fixture has no French media header before the last sampled block: at %d of %d bytes", at, len(original))
	}
	edited = bytes.Clone(original)
	binary.BigEndian.PutUint16(edited[at:], packed("ger"))
	return original, edited
}

// mp4ChapterTextRenamed is a film whose chapter text entries lie where no sampled
// block reaches, and the same film with one name changed in its entry only. The
// index, its Nero chapters included, is the same in both.
func mp4ChapterTextRenamed(t *testing.T) (original, edited []byte) {
	t.Helper()
	original = madeFilm(t, ".mp4", slices.Concat(picture("640x360", "4"),
		[]string{"-f", "ffmetadata", "-i", madeText(t, "chapters.txt", chapterMetadata), "-map_chapters", "1",
			"-c:v", "libx264", "-preset", "ultrafast", "-qp", "0"})...)
	sizes, offsets := lastBox(t, original, "stsz"), lastBox(t, original, "stco")
	if word(original, offsets+8) != 1 || word(original, sizes+8) != 0 {
		t.Fatal("the fixture's chapter entries are not one run of listed sizes")
	}
	length := 0
	for entry := range word(original, sizes+12) {
		length += word(original, sizes+16+4*entry)
	}
	from, to := word(original, offsets+12), len(original)/2-2*length
	if to < len(original)/4+sampledBlock {
		t.Fatalf("the fixture is too small to hold the entries between sampled blocks: %d bytes", len(original))
	}
	copy(original[to:to+length], original[from:from+length])
	binary.BigEndian.PutUint32(original[offsets+12:], uint32(to))
	return original, replacedOnce(t, original, to, "Opening", "Closing")
}

// longHeadedMKV is a film whose first sound track has a long title, so that the
// track entries after it lie past the first sampled block.
func longHeadedMKV(t *testing.T, more ...string) []byte {
	t.Helper()
	args := slices.Concat(picture("640x360", "4"), tone("4"), tone("4"))
	args = append(args, more...)
	return madeFilm(t, ".mkv", args...)
}

// subtitleNumbersSwapped is a film with two subtitle tracks described alike, and
// the same film with their track numbers swapped: everything it reports stays,
// and the two positions exchange what they hold.
func subtitleNumbersSwapped(t *testing.T) (original, edited []byte) {
	t.Helper()
	first := madeText(t, "first.srt", "1\n00:00:00,100 --> 00:00:01,000\nfirst\n")
	second := madeText(t, "second.srt", "1\n00:00:02,000 --> 00:00:03,000\nsecond\n")
	original = longHeadedMKV(t, "-i", first, "-i", second,
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:s", "-map", "4:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-qp", "0", "-c:a", "aac", "-c:s", "srt",
		"-metadata:s:a:0", "title="+strings.Repeat("t", 90_000),
		"-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=eng")
	edited = bytes.Clone(original)
	// A track number element (D7, one byte long) of the fourth and fifth tracks.
	var places []int
	for _, number := range []byte{4, 5} {
		at := sampledBlock + bytes.Index(original[sampledBlock:], []byte{0xD7, 0x81, number})
		if at < sampledBlock || at+3 >= len(original)/4 {
			t.Fatalf("the fixture has no number %d between the sampled blocks: at %d of %d bytes", number, at, len(original))
		}
		places = append(places, at+2)
	}
	edited[places[0]], edited[places[1]] = 5, 4
	return original, edited
}

const (
	segmentID  = 0x18538067
	seekHeadID = 0x114D9B74
	chaptersID = 0x1043A770
	tagsID     = 0x1254C367
	voidID     = 0xEC
)

// element is an EBML element, with its size in eight bytes.
func element(id uint32, body ...[]byte) []byte {
	joined := bytes.Join(body, nil)
	head := bytes.TrimLeft(binary.BigEndian.AppendUint32(nil, id), "\x00")
	return slices.Concat(head, binary.BigEndian.AppendUint64(nil, 1<<56|uint64(len(joined))), joined)
}

// elementAt reads the element that begins at at.
func elementAt(body []byte, at int) (id uint32, headerLength, bodyLength int) {
	idLength := 1
	for mask := byte(0x80); body[at]&mask == 0; mask >>= 1 {
		idLength++
	}
	for _, each := range body[at : at+idLength] {
		id = id<<8 | uint32(each)
	}
	sizeLength := 1
	mask := byte(0x80)
	for ; body[at+idLength]&mask == 0; mask >>= 1 {
		sizeLength++
	}
	size := uint64(body[at+idLength] &^ mask)
	for _, each := range body[at+idLength+1 : at+idLength+sizeLength] {
		size = size<<8 | uint64(each)
	}
	return id, idLength + sizeLength, int(size)
}

// void is a Void element of length bytes in all. Its filling is not blank.
func void(length int, seed string) []byte {
	head := binary.BigEndian.AppendUint64([]byte{voidID}, 1<<56|uint64(length-9))
	return append(head, content(seed, length-9)...)
}

func seekEntry(id uint32, position int) []byte {
	return element(0x4DBB, element(0x53AB, binary.BigEndian.AppendUint32(nil, id)),
		element(0x53AC, binary.BigEndian.AppendUint64(nil, uint64(position))))
}

// segmentLayout is where an MKV's segment data, first SeekHead and the padding
// that ffmpeg leaves after it lie.
type segmentLayout struct{ start, seekHead, paddingAt, paddingEnd int }

func layoutOf(t *testing.T, body []byte) segmentLayout {
	t.Helper()
	_, header, size := elementAt(body, 0)
	at := header + size
	id, header, _ := elementAt(body, at)
	if id != segmentID {
		t.Fatalf("the fixture's second element is %x, not its segment", id)
	}
	layout := segmentLayout{start: at + header, seekHead: at + header}
	id, header, size = elementAt(body, layout.seekHead)
	layout.paddingAt = layout.seekHead + header + size
	paddingID, paddingHeader, paddingSize := elementAt(body, layout.paddingAt)
	if id != seekHeadID || paddingID != voidID {
		t.Fatalf("the fixture does not begin with a SeekHead and padding: %x %x", id, paddingID)
	}
	layout.paddingEnd = layout.paddingAt + paddingHeader + paddingSize
	return layout
}

// behindSecondSeekHead appends the elements to an MKV, gap bytes apart, listed
// by a second SeekHead, which alone the first one is made to name. It also
// returns where the first appended element begins.
func behindSecondSeekHead(t *testing.T, body []byte, gap int, appended ...[]byte) ([]byte, int) {
	t.Helper()
	layout := layoutOf(t, body)
	out := bytes.Clone(body)
	firstAt := len(out)
	var entries [][]byte
	for index, each := range appended {
		id, _, _ := elementAt(each, 0)
		entries = append(entries, seekEntry(id, len(out)-layout.start))
		out = append(out, each...)
		out = append(out, void(gap, "gap"+strings.Repeat(".", index))...)
	}
	secondAt := len(out) - layout.start
	out = append(out, element(seekHeadID, entries...)...)
	out = append(out, void(100<<10, "tail")...)

	_, header, size := elementAt(body, layout.seekHead)
	old := body[layout.seekHead+header : layout.seekHead+header+size]
	first := element(seekHeadID, old, seekEntry(seekHeadID, secondAt))
	spare := layout.paddingEnd - layout.seekHead - len(first)
	if spare < 9 {
		t.Fatalf("the fixture's padding has no room for one more entry: %d bytes", spare)
	}
	copy(out[layout.seekHead:], append(first, void(spare, "spare")...))
	binary.BigEndian.PutUint64(out[layout.start-8:], 1<<56|uint64(len(out)-layout.start))
	return out, firstAt
}

// chapterBehindSecondSeekHead is an MKV whose chapters are reached only through a
// second SeekHead, and the same film with the chapter renamed there.
func chapterBehindSecondSeekHead(t *testing.T) (original, edited []byte) {
	t.Helper()
	plain := longHeadedMKV(t, "-map", "0:v", "-map", "1:a", "-c:v", "libx264", "-preset", "ultrafast", "-qp", "0", "-c:a", "aac")
	atom := element(0xB6, element(0x73C4, []byte{1}), element(0x91, []byte{0}),
		element(0x80, element(0x85, []byte("Opening")), element(0x437C, []byte("eng"))))
	original, at := behindSecondSeekHead(t, plain, 9, element(chaptersID, element(0x45B9, atom)))
	return original, replacedOnce(t, original, at, "Opening", "Closing")
}

// manyTagsFarApart is an MKV whose second SeekHead points at count Tags
// elements, each far from the next.
func manyTagsFarApart(t *testing.T, count int) []byte {
	t.Helper()
	tags := element(tagsID, element(0x7373, element(0x63C0), element(0x67C8, element(0x45A3, []byte("NOTE")), element(0x4487, []byte("synthetic")))))
	film, _ := behindSecondSeekHead(t, smallFilm(t, ".mkv", "red"), 128<<10, slices.Repeat([][]byte{tags}, count)...)
	return film
}

// endlessMKV has an element that claims 2 to the 50th bytes.
func endlessMKV(t *testing.T) []byte {
	t.Helper()
	body := smallFilm(t, ".mkv", "blue")
	layout := layoutOf(t, body)
	claim := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(nil, tagsID), 1<<56|1<<50)
	copy(body[layout.paddingAt:layout.paddingEnd], claim)
	return body
}

// endlessMP4Table has a chapter text sample table that claims 0xFFFFFFFF entries
// of two bytes each, so that the claim needs no bytes to back it.
func endlessMP4Table(t *testing.T) []byte {
	t.Helper()
	body := smallFilm(t, ".mp4", "green", "-f", "mp4")
	chaptered := madeFilm(t, ".mp4", "-i", madeText(t, "film.mp4", string(body)),
		"-f", "ffmetadata", "-i", madeText(t, "chapters.txt", chapterMetadata), "-map", "0", "-map_chapters", "1", "-c", "copy")
	sizes := lastBox(t, chaptered, "stsz")
	binary.BigEndian.PutUint32(chaptered[sizes+8:], 2)
	binary.BigEndian.PutUint32(chaptered[sizes+12:], 0xFFFFFFFF)
	return chaptered
}
