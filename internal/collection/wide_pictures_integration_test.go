//go:build integration

package collection_test

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func jpegSized(width, height int) []byte {
	var out bytes.Buffer
	if err := jpeg.Encode(&out, image.NewGray(image.Rect(0, 0, width, height)), nil); err != nil {
		panic(err)
	}
	return out.Bytes()
}

func pngSized(width, height int) []byte {
	var out bytes.Buffer
	if err := png.Encode(&out, image.NewGray(image.Rect(0, 0, width, height))); err != nil {
		panic(err)
	}
	return out.Bytes()
}

// webpSized is the start of an extended WebP, which states its size.
func webpSized(width, height int) []byte {
	chunk := []byte{0, 0, 0, 0}
	for _, side := range []int{width - 1, height - 1} {
		chunk = append(chunk, byte(side), byte(side>>8), byte(side>>16))
	}
	out := append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(12+len(chunk)))...)
	out = append(out, "WEBPVP8X"...)
	return append(binary.LittleEndian.AppendUint32(out, uint32(len(chunk))), chunk...)
}

// segmented is a JPEG with a segment of the marker and content put first.
func segmented(picture []byte, marker byte, content []byte) []byte {
	out := append([]byte{0xff, 0xd8, 0xff, marker}, binary.BigEndian.AppendUint16(nil, uint16(len(content)+2))...)
	return append(append(out, content...), picture[2:]...)
}

// oriented is a JPEG whose EXIF gives the orientation.
func oriented(picture []byte, orientation uint16) []byte {
	order := binary.LittleEndian
	exif := order.AppendUint32([]byte("Exif\x00\x00II*\x00"), 8)
	exif = order.AppendUint16(exif, 1)      // One entry:
	exif = order.AppendUint16(exif, 0x0112) // the orientation,
	exif = order.AppendUint16(exif, 3)      // a short,
	exif = order.AppendUint32(exif, 1)      // one of them.
	exif = order.AppendUint32(exif, uint32(orientation))
	return segmented(picture, 0xe1, order.AppendUint32(exif, 0))
}

// behind is a JPEG whose size lies past at least padding bytes.
func behind(picture []byte, padding int) []byte {
	for ; padding > 0; padding -= 60000 {
		picture = segmented(picture, 0xfe, make([]byte, 60000))
	}
	return picture
}

type wideRow struct {
	ID    string `db:"id"`
	Found string `db:"found"`
}

const wideSQL = `SELECT id::text AS id, COALESCE(wide_key || ' ' || wide_width || 'x' || wide_height
	|| CASE WHEN wide_lettering THEN ' lettered' ELSE '' END, '') AS found FROM items`

// expectWide checks the wide picture the title remembered as label records:
// "<key> <width>x<height>[ lettered]", or "" for none.
func expectWide(label, want string) op {
	return func(scene *scenario) {
		scene.t.Helper()
		for _, row := range rowsOf[wideRow](scene.t, scene.deploy.db.Name, wideSQL) {
			if row.ID != scene.ids[label] {
				continue
			}
			if row.Found != want {
				scene.t.Errorf("title %s (%s) records the wide picture %q, want %q", row.ID, label, row.Found, want)
			}
			return
		}
		scene.t.Errorf("title %s (%s) is not in the store", scene.ids[label], label)
	}
}

// chmodded makes a file of a disk location refuse or allow reads; a listing
// shows it the same either way.
func chmodded(name, key string, allowed bool) op {
	return func(scene *scenario) {
		mode := os.FileMode(0)
		if allowed {
			mode = 0o600
		}
		if err := os.Chmod(filepath.Join(scene.deploy.places[name].folder, key), mode); err != nil {
			scene.t.Fatal(err)
		}
	}
}

// TestAWidePictureIsChosenByItsNameABackgroundBeforeALandscape checks the order
// of names and extensions, that a landscape is offered as lettered only with no
// background, which pictures the report names, and that a folder's picture is no
// film's while the folder holds two.
func TestAWidePictureIsChosenByItsNameABackgroundBeforeALandscape(t *testing.T) {
	onDiskFilms(t,
		put("films", "Or Film (2001)/Or Film (2001).mkv", content("or", 4096)),
		put("films", "Or Film (2001)/Or Film (2001)-fanart.png", pngSized(32, 18)),
		put("films", "Or Film (2001)/Or Film (2001)-backdrop.jpg", jpegSized(34, 18)),
		put("films", "Or Film (2001)/fanart.jpg", jpegSized(36, 18)),
		put("films", "Or Film (2001)/landscape.jpg", jpegSized(38, 18)),
		put("films", "La Film (2001)/La Film (2001).mkv", content("la", 4096)),
		put("films", "La Film (2001)/landscape.webp", webpSized(1920, 1080)),
		put("films", "La Film (2001)/La Film (2001)-landscape.jpg", jpegSized(40, 18)),
		put("films", "La Show (2009)/landscape.jpg", jpegSized(42, 18)),
		put("films", "La Show (2009)/Season 01/La Show (2009) - S01E01 - One.mkv", content("la-one", 4096)),
		put("films", "Two/Tw One (2001).mkv", content("tw-one", 4096)),
		put("films", "Two/Tw Two (2002).mkv", content("tw-two", 4096)),
		put("films", "Two/fanart.jpg", jpegSized(44, 18)),
		startWorker(),
		remember("ordered", "films", "Or Film (2001)/Or Film (2001).mkv"),
		expectWide("ordered", "Or Film (2001)/Or Film (2001)-fanart.png 32x18"),
		expectLines(
			"Picture Or Film (2001)/Or Film (2001)-backdrop.jpg is not used: Or Film (2001)/Or Film (2001)-fanart.png comes first.",
			"Picture Or Film (2001)/fanart.jpg is not used: Or Film (2001)/Or Film (2001)-fanart.png comes first.",
		),
		expectNoLine(regexp.MustCompile(`Or Film \(2001\)/landscape`)),
		remember("lettered", "films", "La Film (2001)/La Film (2001).mkv"),
		expectWide("lettered", "La Film (2001)/La Film (2001)-landscape.jpg 40x18 lettered"),
		expectLines("Picture La Film (2001)/landscape.webp is not used: La Film (2001)/La Film (2001)-landscape.jpg comes first."),
		rememberShow("show", "films", "La Show (2009)/Season 01/La Show (2009) - S01E01 - One.mkv"),
		expectWide("show", "La Show (2009)/landscape.jpg 42x18 lettered"),
		remember("shared", "films", "Two/Tw One (2001).mkv"),
		expectWide("shared", ""),
		remove("films", "La Film (2001)/La Film (2001)-landscape.jpg"),
		scanNow(),
		expectWide("lettered", "La Film (2001)/landscape.webp 1920x1080 lettered"),
	)
}

// TestAWidePicturesSizeIsReadFromItsHeaderAsItIsShown checks a JPEG turned by
// its EXIF orientation, one whose size lies past the first read, and that a file
// whose size can't be read, or that isn't wider than tall, is passed over for
// the next name with a line, while other titles get theirs.
func TestAWidePicturesSizeIsReadFromItsHeaderAsItIsShown(t *testing.T) {
	onDiskFilms(t,
		put("films", "Tu Film (2001).mkv", content("tu", 4096)),
		put("films", "Tu Film (2001)-fanart.jpg", oriented(jpegSized(18, 32), 6)),
		put("films", "Up Film (2001).mkv", content("up", 4096)),
		put("films", "Up Film (2001)-fanart.jpg", oriented(jpegSized(32, 18), 8)),
		put("films", "Up Film (2001)-backdrop.jpg", oriented(jpegSized(32, 18), 3)),
		put("films", "Fa Film (2001).mkv", content("fa", 4096)),
		put("films", "Fa Film (2001)-fanart.jpg", behind(jpegSized(32, 18), 70000)),
		put("films", "To Film (2001).mkv", content("to", 4096)),
		put("films", "To Film (2001)-fanart.jpg", behind(jpegSized(32, 18), 270000)),
		put("films", "Ba Film (2001).mkv", content("ba", 4096)),
		put("films", "Ba Film (2001)-fanart.jpg", pngSized(32, 18)),
		put("films", "Ba Film (2001)-backdrop.png", pngSized(18, 18)),
		put("films", "Ba Film (2001)-landscape.png", content("ba-noise", 2048)),
		put("films", "Lg Film (2001).mkv", content("lg", 4096)),
		put("films", "Lg Film (2001)-fanart.jpg", content("lg-large", 10<<20+1)),
		startWorker(),
		remember("turned", "films", "Tu Film (2001).mkv"),
		expectWide("turned", "Tu Film (2001)-fanart.jpg 32x18"),
		remember("upright", "films", "Up Film (2001).mkv"),
		expectWide("upright", "Up Film (2001)-backdrop.jpg 32x18"),
		remember("far", "films", "Fa Film (2001).mkv"),
		expectWide("far", "Fa Film (2001)-fanart.jpg 32x18"),
		remember("too-far", "films", "To Film (2001).mkv"),
		expectWide("too-far", ""),
		remember("bad", "films", "Ba Film (2001).mkv"),
		expectWide("bad", ""),
		expectLines(
			"Picture Up Film (2001)-fanart.jpg is not used: it is not wider than it is tall.",
			"Picture To Film (2001)-fanart.jpg is not used: its width and height could not be read (its header is not within the first 256 KiB or the file ends before it). It is tried again at the next scan.",
			"Picture Ba Film (2001)-fanart.jpg is not used: its width and height could not be read (invalid JPEG format: missing SOI marker). It is tried again at the next scan.",
			"Picture Ba Film (2001)-backdrop.png is not used: it is not wider than it is tall.",
			"Picture Ba Film (2001)-landscape.png is not used: its width and height could not be read (png: invalid format: not a PNG file). It is tried again at the next scan.",
			"Picture Lg Film (2001)-fanart.jpg is not used: it is larger than 10 MiB.",
		),
	)
}

// TestAWidePictureThatCannotBeReadNowLeavesTheOneRecorded checks that a store's
// fault keeps what the title has and never moves it to a lower name, that a
// picture already recorded is not read again, and that one replaced by a file
// with no readable size is dropped.
func TestAWidePictureThatCannotBeReadNowLeavesTheOneRecorded(t *testing.T) {
	onDiskFilms(t,
		put("films", "Ke Film (2001).mkv", content("ke", 4096)),
		put("films", "Ke Film (2001)-landscape.jpg", jpegSized(32, 18)),
		startWorker(),
		remember("film", "films", "Ke Film (2001).mkv"),
		put("films", "Ke Film (2001)-fanart.jpg", jpegSized(34, 18)),
		put("films", "Ke Film (2001)-backdrop.jpg", jpegSized(36, 18)),
		chmodded("films", "Ke Film (2001)-fanart.jpg", false),
		scanNow(),
		expectWide("film", "Ke Film (2001)-landscape.jpg 32x18 lettered"),
		expectLines("Picture Ke Film (2001)-fanart.jpg could not be read in location films: the store refused access. The title keeps its wide picture until the next scan."),
		chmodded("films", "Ke Film (2001)-fanart.jpg", true),
		scanNow(),
		expectWide("film", "Ke Film (2001)-fanart.jpg 34x18"),
		chmodded("films", "Ke Film (2001)-fanart.jpg", false),
		scanNow(),
		expectWide("film", "Ke Film (2001)-fanart.jpg 34x18"),
		expectNoLine(regexp.MustCompile(`could not be read in location`)),
		chmodded("films", "Ke Film (2001)-fanart.jpg", true),
		put("films", "Ke Film (2001)-fanart.jpg", content("ke-broken", 3000)),
		remove("films", "Ke Film (2001)-backdrop.jpg"),
		remove("films", "Ke Film (2001)-landscape.jpg"),
		scanNow(),
		expectWide("film", ""),
	)
}
