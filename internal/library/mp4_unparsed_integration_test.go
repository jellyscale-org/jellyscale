//go:build integration

package library

// What becomes of an MP4 whose description or chapter tables jellyscale's own
// parsing can't make out: the media tool's word on it counts, and its picture is
// still the real one.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// namedChapterMetadata is ffmpeg's metadata for a film with that many chapters, each
// named, two seconds apart in a film of that many.
func namedChapterMetadata(count int) string {
	var text strings.Builder
	text.WriteString(";FFMETADATA1\n")
	for index := range count {
		fmt.Fprintf(&text, "[CHAPTER]\nTIMEBASE=1/1000\nSTART=%d\nEND=%d\ntitle=part %d\n", index*100, index*100+100, index)
	}
	return text.String()
}

// namedFilm is an MP4 of chapters named in text, and more that ffmpeg is given
// for its streams: extra input arguments, and extra output ones.
func namedFilm(t *testing.T, chapters int, inputs []string, outputs ...string) []byte {
	t.Helper()
	testenv.FFmpeg(t)
	folder := t.TempDir()
	meta := filepath.Join(folder, "chapters.txt")
	if err := os.WriteFile(meta, []byte(namedChapterMetadata(chapters)), 0o644); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(folder, "film.mp4")
	args := []string{"-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "color=c=blue:size=160x90:rate=10:duration=" + fmt.Sprint(max(2, chapters/10+1))}
	args = append(args, inputs...)
	args = append(args, "-i", meta)
	args = append(args, outputs...)
	if out, err := exec.Command("ffmpeg", append(args, file)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	return fileBytesForParity(t, file)
}

// rewritten is the box with the boxes of the kinds in replaced swapped for
// whole boxes, wherever they lie under the containers on the way to them.
func rewritten(body []byte, box parityBox, replaced map[string][]byte) []byte {
	if whole, found := replaced[box.kind]; found {
		return whole
	}
	switch box.kind {
	case "moov", "trak", "mdia", "minf", "stbl":
	default:
		return body[box.start : box.start+box.size]
	}
	inner := []byte{}
	for _, child := range parityBoxes(body, box.start+8, box.start+box.size) {
		inner = append(inner, rewritten(body, child, replaced)...)
	}
	return append(binary.BigEndian.AppendUint32(nil, uint32(8+len(inner))), append([]byte(box.kind), inner...)...)
}

func whole(kind string, body []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(8+len(body))), append([]byte(kind), body...)...)
}

// scatteredNames moves each chapter name of an MP4 whose index is at its end
// into a chunk of its own, gap bytes from the next, after the index.
func scatteredNames(t *testing.T, film []byte, gap int) []byte {
	t.Helper()
	layout := parityTextLayout(t, film)
	top := parityBoxes(film, 0, len(film))
	moov := top[len(top)-1]
	if moov.kind != "moov" {
		t.Fatal("the fixture's index is not at its end")
	}
	var text parityBox
	for _, track := range parityBoxes(film, moov.start+8, moov.start+moov.size) {
		handler := parityChild(film, parityChild(film, track, "mdia"), "hdlr")
		if track.kind == "trak" && handler.size != 0 && string(film[handler.start+16:handler.start+20]) == "text" {
			text = track
		}
	}
	index := func(places []int) []byte {
		offsets := binary.BigEndian.AppendUint32(nil, 0)
		offsets = binary.BigEndian.AppendUint32(offsets, uint32(len(places)))
		for _, place := range places {
			offsets = binary.BigEndian.AppendUint32(offsets, uint32(place))
		}
		runs := []byte{0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 0, 0, 1}
		replaced := map[string][]byte{"stco": whole("stco", offsets), "stsc": whole("stsc", runs)}
		var movie []byte
		for _, child := range parityBoxes(film, moov.start+8, moov.start+moov.size) {
			if child.start == text.start {
				movie = append(movie, rewritten(film, child, replaced)...)
				continue
			}
			movie = append(movie, film[child.start:child.start+child.size]...)
		}
		return whole("moov", movie)
	}
	count := len(layout.samples)
	start := moov.start + len(index(make([]int, count))) + 8
	places := make([]int, count)
	var data []byte
	for entry, sample := range layout.samples {
		places[entry] = start + entry*gap
		data = append(data, film[sample.start:sample.start+sample.size]...)
		data = append(data, make([]byte, gap-sample.size)...)
	}
	return bytes.Join([][]byte{film[:moov.start], index(places), whole("mdat", data)}, nil)
}

// callCounting counts the reads a store is asked for.
type callCounting struct {
	store.Store
	reads atomic.Int64
}

func (counting *callCounting) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	counting.reads.Add(1)
	return counting.Store.Open(ctx, key, from, version)
}

func (counting *callCounting) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	counting.reads.Add(1)
	return counting.Store.ReadRange(ctx, key, from, length, version)
}

// undescribed says a fingerprint was refused for a file's description, which is
// no fault of a store.
func undescribed(err error) bool {
	var refused *Unfingerprinted
	return errors.As(err, &refused)
}

// A film's tables that jellyscale can't make out but ffprobe reads have it read
// as ffprobe reads it, and no fingerprint: its chapters can't be told apart
// from another file's by the bytes the fingerprint covers.
func TestAnMP4WhoseTablesFFprobeReadsButWeCannotMakeOutHasNoFingerprint(t *testing.T) {
	base := parityChapterFilm(t)
	cases := map[string][]byte{
		"an entry past the end":            patchedTable(t, base, "stco", 16, uint32(len(base)+1000)),
		"a chunk run that starts late":     patchedTable(t, base, "stsc", 16, 2),
		"a chunk run of no samples":        patchedTable(t, base, "stsc", 20, 0),
		"decode times for too few samples": patchedTable(t, base, "stts", 16, 0),
		"fewer sizes than it says":         patchedTable(t, base, "stsz", 16, 900),
		"fewer chunk offsets than it says": patchedTable(t, base, "stco", 12, 9),
		"no chunk offsets":                 patchedTable(t, base, "stco", 4, fourcc("free")),
	}
	layout := parityTextLayout(t, base)
	unscaled := bytes.Clone(base)
	binary.BigEndian.PutUint32(unscaled[layout.mdhd+20:], 0)
	cases["no media timescale"] = unscaled
	longEdits := bytes.Clone(base)
	binary.BigEndian.PutUint32(longEdits[layout.elst+12:], 50)
	cases["an edit list shorter than it says"] = longEdits

	var asserted []string
	defer func() {
		// A case ffprobe can't read says nothing, but not all of them may be so.
		t.Logf("asserted of %d cases: %v", len(cases), asserted)
		if len(asserted) == 0 {
			t.Error("ffprobe reads none of the cases")
		}
	}()
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "film.mp4")
			if err := os.WriteFile(file, body, 0o644); err != nil {
				t.Fatal(err)
			}
			if exec.Command("ffprobe", "-v", "error", "-show_streams", "-show_chapters", file).Run() != nil {
				// Nothing says what a reading of a file it can't read would hold.
				return
			}
			asserted = append(asserted, name)
			films, object := written(t, "film.mp4", body)
			fingerprint, err := Open(films, object).Fingerprint(context.Background())
			if !undescribed(err) {
				t.Errorf("fingerprint %q and %v; want none because the description can't be fingerprinted", fingerprint, err)
			}
		})
	}
}

// A film whose chapter names ffprobe finds in more places than the tool may ask
// for is not read, and says why: our limit, with the store asked for no more
// than any film's bound.
func TestAnMP4WithScatteredNamesAndABrokenTableEndsAsOurLimitOnRequests(t *testing.T) {
	// Far enough apart that no read of the tool brings a second name.
	const chapters, bound, gap = 80, 128, 256 << 10
	film := namedFilm(t, chapters, nil, "-map", "0:v", "-map_chapters", "1", "-c:v", "libx264", "-preset", "ultrafast")
	film = scatteredNames(t, patchedTable(t, film, "stts", 16, 0), gap)
	file := filepath.Join(t.TempDir(), "film.mp4")
	if err := os.WriteFile(file, film, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_chapters", "-of", "csv=p=0", file).Output()
	if err != nil || bytes.Count(out, []byte("\n")) != chapters {
		t.Fatalf("ffprobe reads %d chapters of the fixture (%v); want %d", bytes.Count(out, []byte("\n")), err, chapters)
	}

	films, object := written(t, "film.mp4", film)
	counting := &callCounting{Store: films}
	attempt := Open(counting, object)
	if _, err := attempt.Fingerprint(context.Background()); !undescribed(err) {
		t.Fatalf("fingerprint: %v; want none because the description can't be fingerprinted", err)
	}
	_, err = attempt.Read(context.Background(), slog.New(slog.DiscardHandler))
	if limitName(err) != "requests" || errors.Is(err, ErrInvalidData) {
		t.Errorf("reading it ended with %v; want our limit on requests, which is not damage and is not tried again on a timer", err)
	}
	if reads := counting.reads.Load(); reads > bound {
		t.Errorf("the store was asked %d times; want at most %d", reads, bound)
	}
}

// thumbnailChapters adds a video track of thumbnails, before the picture, that
// every track with chapter links links to, as some tools write it.
func thumbnailChapters(t *testing.T, film []byte) []byte {
	t.Helper()
	const thumbnailID = 9
	top := parityBoxes(film, 0, len(film))
	moov := top[len(top)-1]
	var thumbnail, movie []byte
	for _, track := range parityBoxes(film, moov.start+8, moov.start+moov.size) {
		if track.kind != "trak" || parityChild(film, track, "tref").size == 0 {
			movie = append(movie, film[track.start:track.start+track.size]...)
			continue
		}
		handler := parityChild(film, parityChild(film, track, "mdia"), "hdlr")
		if string(film[handler.start+16:handler.start+20]) == "vide" {
			// The thumbnails are the picture's own samples under another ID, with
			// no links of their own.
			thumbnail = rewritten(film, track, map[string][]byte{"tref": {}})
			binary.BigEndian.PutUint32(thumbnail[bytes.Index(thumbnail, []byte("tkhd"))+16:], thumbnailID)
		}
		movie = append(movie, linkedToo(film, track, thumbnailID)...)
	}
	if thumbnail == nil {
		t.Fatal("the fixture has no picture track that links to its chapters")
	}
	return bytes.Join([][]byte{film[:moov.start], whole("moov", append(thumbnail, movie...))}, nil)
}

// linkedToo is the track with its chapter links naming one track more.
func linkedToo(film []byte, track parityBox, added uint32) []byte {
	var inner []byte
	for _, child := range parityBoxes(film, track.start+8, track.start+track.size) {
		if child.kind != "tref" {
			inner = append(inner, film[child.start:child.start+child.size]...)
			continue
		}
		var links []byte
		for _, link := range parityBoxes(film, child.start+8, child.start+child.size) {
			body := bytes.Clone(film[link.start+8 : link.start+link.size])
			if link.kind == "chap" {
				body = binary.BigEndian.AppendUint32(body, added)
			}
			links = append(links, whole(link.kind, body)...)
		}
		inner = append(inner, whole("tref", links)...)
	}
	return whole("trak", inner)
}

// A film that tells its chapters in a text track whose table we can't make out,
// and keeps thumbnails of them in a video track, is read by ffprobe's word on
// it: its picture, with its keyframes and its end, is the real one, a chapter
// track is listed nowhere, and the cover picture the film really has is kept.
func TestAnMP4WithABrokenChapterTableAndThumbnailChaptersListsNoChapterTrack(t *testing.T) {
	film := namedFilm(t, 3, []string{"-f", "lavfi", "-i", "color=c=red:size=64x64:duration=1"},
		"-map", "0:v", "-map", "1:v", "-map_chapters", "2", "-c:v:0", "libx264", "-preset", "ultrafast",
		"-c:v:1", "png", "-disposition:v:1", "attached_pic")
	film = thumbnailChapters(t, patchedTable(t, film, "stts", 16, 0))
	file := filepath.Join(t.TempDir(), "film.mp4")
	if err := os.WriteFile(file, film, 0o644); err != nil {
		t.Fatal(err)
	}
	wantChapters := defaultParityChapters(t, file)
	if len(wantChapters) != 3 {
		t.Fatalf("ffprobe reads %d chapters of the fixture; want its 3", len(wantChapters))
	}
	files, object := written(t, "film.mp4", film)
	if _, err := Open(files, object).Fingerprint(context.Background()); !undescribed(err) {
		t.Fatalf("fingerprint: %v; want none, the fixture's description being one we can't make out", err)
	}

	probe, err := quietRead(files, object)
	if err != nil {
		t.Fatalf("reading it ended with %v", err)
	}
	if probe.Picture.Codec != "h264" || probe.Picture.Index != 1 || probe.PictureNumber != 1 {
		t.Errorf("the picture is %q, stream %d, video %d; want the film's own, the second video stream", probe.Picture.Codec, probe.Picture.Index, probe.PictureNumber)
	}
	if len(probe.Keyframes) == 0 || probe.VideoEnd <= 0 {
		t.Errorf("its keyframes are %v and its end %d; want those of its picture", probe.Keyframes, probe.VideoEnd)
	}
	if got := parityFacts(t, probe.Chapters); !reflect.DeepEqual(got, wantChapters) {
		t.Errorf("chapters:\n got %#v\nwant %#v, as ffprobe reads them", got, wantChapters)
	}
	reading := probe.Reading()
	if len(reading.Tracks) != 0 {
		t.Errorf("tracks %+v; want none, a chapter track being none", reading.Tracks)
	}
	var attached []int
	for _, attachment := range reading.Attachments {
		attached = append(attached, attachment.Index)
	}
	// The thumbnails are the first stream, the cover the last.
	if len(attached) != 1 || attached[0] != 3 {
		t.Errorf("attachments are streams %v; want the cover picture, stream 3, and no track of chapter thumbnails", attached)
	}
}

// moveUdtaFirst moves the udta box inside moov ahead of every trak box, as
// taggers often write cover art before the tracks.
func moveUdtaFirst(t *testing.T, film []byte) []byte {
	t.Helper()
	top := parityBoxes(film, 0, len(film))
	moov := top[len(top)-1]
	if moov.kind != "moov" {
		t.Fatal("the fixture's index is not at its end")
	}
	var head, udta, rest []byte
	for _, child := range parityBoxes(film, moov.start+8, moov.start+moov.size) {
		raw := film[child.start : child.start+child.size]
		switch child.kind {
		case "mvhd":
			head = append(head, raw...)
		case "udta":
			udta = append(udta, raw...)
		default:
			rest = append(rest, raw...)
		}
	}
	if len(udta) == 0 {
		t.Fatal("the fixture has no udta box")
	}
	return bytes.Join([][]byte{film[:moov.start], whole("moov", bytes.Join([][]byte{head, udta, rest}, nil))}, nil)
}

// Cover art stored under moov/udta ahead of the trak boxes makes ffprobe emit
// the cover at stream index 0 with track ID 0x0, shifting every trak's stream
// index by one. Matching chapter tracks and keyframes by track ID keeps audio,
// keyframes and cover art intact while hiding the chapter text track.
func TestAnMP4WithCoverArtBeforeItsTracksKeepsItsAudioKeyframesAndHidesChapters(t *testing.T) {
	film := namedFilm(t, 3,
		[]string{
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=2",
			"-f", "lavfi", "-i", "color=c=red:size=64x64:duration=1",
		},
		"-map", "0:v", "-map", "1:a", "-map", "2:v", "-map_chapters", "3",
		"-c:v:0", "libx264", "-preset", "ultrafast", "-c:a", "aac",
		"-c:v:1", "png", "-disposition:v:1", "attached_pic")
	film = moveUdtaFirst(t, film)
	files, object := written(t, "film.mp4", film)

	probe, err := quietRead(files, object)
	if err != nil {
		t.Fatalf("reading it ended with %v", err)
	}
	if probe.Picture.Codec != "h264" {
		t.Errorf("picture codec = %q; want h264", probe.Picture.Codec)
	}
	if len(probe.Keyframes) == 0 || probe.VideoEnd <= 0 {
		t.Errorf("keyframes %v, video end %d; want keyframes and video end from the picture track", probe.Keyframes, probe.VideoEnd)
	}
	if len(probe.Chapters) != 3 {
		t.Errorf("%d chapters; want 3", len(probe.Chapters))
	}
	reading := probe.Reading()
	if len(reading.Tracks) != 1 || reading.Tracks[0].Type != "Audio" {
		t.Errorf("tracks = %+v; want only the audio track (chapter text track hidden)", reading.Tracks)
	}
	if len(reading.Attachments) != 1 {
		t.Errorf("attachments = %+v; want the cover art attachment", reading.Attachments)
	}
}

// A compressed movie box (cmov) cannot be parsed by jellyscale's own MP4
// reader regardless of whether moov uses an 8-byte or 16-byte size header.
func TestACompressedMovieBoxFallsBackToFFprobe(t *testing.T) {
	ftyp := whole("ftyp", []byte("isom\x00\x00\x02\x00isom"))
	cmov := whole("cmov", whole("dcom", []byte("zlib")))
	moov8 := whole("moov", cmov)
	moov16 := append(binary.BigEndian.AppendUint32(nil, 1), []byte("moov")...)
	moov16 = binary.BigEndian.AppendUint64(moov16, uint64(16+len(cmov)))
	moov16 = append(moov16, cmov...)

	for name, body := range map[string][]byte{
		"8-byte moov header":  append(bytes.Clone(ftyp), moov8...),
		"16-byte moov header": append(bytes.Clone(ftyp), moov16...),
	} {
		t.Run(name, func(t *testing.T) {
			files, object := written(t, "compressed.mov", body)
			if _, ok, err := describeMP4(context.Background(), &boundedFile{films: files, object: object}); !ok || !errors.Is(err, errInvalidMP4) {
				t.Errorf("describeMP4: ok=%v, err=%v; want ok=true, errInvalidMP4", ok, err)
			}
			if fp, err := Open(files, object).Fingerprint(context.Background()); !undescribed(err) {
				t.Errorf("Fingerprint = %q, %v; want *Unfingerprinted", fp, err)
			}
		})
	}
}

// A secondary PQ video stream that decodes no frame must not be probed for
// HDR10+ or fail the reading once the primary picture stream has been chosen.
func TestASecondaryPQVideoStreamDoesNotFailReading(t *testing.T) {
	testenv.FFmpeg(t)
	folder := t.TempDir()
	path := filepath.Join(folder, "two-video.mp4")
	args := []string{"-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "color=c=blue:size=160x90:rate=10:duration=2",
		"-f", "lavfi", "-i", "color=c=red:size=160x90:rate=10:duration=1",
		"-map", "0:v", "-map", "1:v",
		"-c:v:0", "libx264", "-preset", "ultrafast",
		"-c:v:1", "libx264", "-preset", "ultrafast",
		"-color_trc:v:1", "smpte2084", "-color_primaries:v:1", "bt2020", "-colorspace:v:1", "bt2020nc",
		path}
	if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg: %v: %s", err, out)
	}
	film := bytes.Clone(fileBytesForParity(t, path))

	// Corrupt every sample of the second video track so probing it for a frame decodes none.
	top := parityBoxes(film, 0, len(film))
	moov := top[len(top)-1]
	videos := 0
	var second parityBox
	for _, track := range parityBoxes(film, moov.start+8, moov.start+moov.size) {
		handler := parityChild(film, parityChild(film, track, "mdia"), "hdlr")
		if track.kind == "trak" && handler.size != 0 && string(film[handler.start+16:handler.start+20]) == "vide" {
			videos++
			if videos == 2 {
				second = track
			}
		}
	}
	if second.size == 0 {
		t.Fatal("the fixture has no second video track")
	}
	stbl := parityChild(film, parityChild(film, parityChild(film, second, "mdia"), "minf"), "stbl")
	stco := parityChild(film, stbl, "stco")
	stsz := parityChild(film, stbl, "stsz")
	if stco.size < 20 || stsz.size < 24 {
		t.Fatal("the fixture's second video track lacks stco or stsz")
	}
	chunkOffset := int(binary.BigEndian.Uint32(film[stco.start+16:]))
	sampleCount := int(binary.BigEndian.Uint32(film[stsz.start+16:]))
	total := 0
	for i := range sampleCount {
		total += int(binary.BigEndian.Uint32(film[stsz.start+20+4*i:]))
	}
	for i := chunkOffset; i < chunkOffset+total && i < len(film); i++ {
		film[i] = 0
	}

	// Positive control: the secondary PQ stream genuinely decodes no frame.
	corrupt := filepath.Join(folder, "corrupt-secondary.mp4")
	if err := os.WriteFile(corrupt, film, 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v:1", "-show_frames", "-of", "compact", corrupt).Output()
	if err != nil {
		t.Fatalf("ffprobe control: %v", err)
	}
	if len(bytes.TrimSpace(out)) != 0 {
		t.Fatalf("positive control failed: secondary PQ stream still decoded frames: %s", out)
	}

	files, object := written(t, "film.mp4", film)
	probe, err := quietRead(files, object)
	if err != nil {
		t.Fatalf("reading it ended with %v; want success from the primary SDR stream", err)
	}
	if probe.Picture.Codec != "h264" || probe.Picture.VideoRange != "SDR" {
		t.Errorf("picture = %q (%s); want h264 SDR", probe.Picture.Codec, probe.Picture.VideoRange)
	}
}
