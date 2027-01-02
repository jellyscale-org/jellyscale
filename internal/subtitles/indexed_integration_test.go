//go:build integration

package subtitles

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// meteredStore counts what is read of a film, and makes each request of it take delay.
type meteredStore struct {
	store.Store
	delay     time.Duration
	failRange bool
	bytes     atomic.Int64
	requests  atomic.Int64
}

func (s *meteredStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	s.requests.Add(1)
	time.Sleep(s.delay) // The storage's delay being simulated, not a wait for anything.
	body, object, err := s.Store.Open(ctx, key, from, version)
	if err != nil {
		return nil, object, err
	}
	return &meteredBody{ReadCloser: body, bytes: &s.bytes}, object, nil
}

func (s *meteredStore) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	s.requests.Add(1)
	time.Sleep(s.delay)
	if s.failRange {
		return nil, store.ErrFailed
	}
	data, err := s.Store.ReadRange(ctx, key, from, length, version)
	s.bytes.Add(int64(len(data)))
	return data, err
}

type meteredBody struct {
	io.ReadCloser
	bytes *atomic.Int64
}

func (b *meteredBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.bytes.Add(int64(n))
	return n, err
}

const indexedASS = `[Script Info]
ScriptType: v4.00+
PlayResX: 384
PlayResY: 288

[V4+ Styles]
Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding
Style: Default,Arial,16,&Hffffff,&Hffffff,&H0,&H0,0,0,0,0,100,100,0,0,1,1,0,2,10,10,10,1
Style: Sign,Courier New,24,&H00ffff,&Hffffff,&H0,&H0,-1,0,0,0,100,100,0,0,1,2,0,8,10,10,10,1

[Events]
Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text
Dialogue: 0,0:00:01.50,0:00:04.00,Default,,0,0,0,,{\i1}Styled line{\i0}
Dialogue: 0,0:00:01.50,0:00:05.00,Sign,,0,0,0,,A sign, at the same time
`

// muxedFilm builds a film with an SRT, an ASS and a PGS track and a font, starting at
// 2.5 s. With tags, each subtitle track has a frame statistic that claims more blocks
// than the track has by more.
func muxedFilm(t *testing.T, seconds int, tags bool, more int, extra ...string) (dir string, src media.Source) {
	t.Helper()
	testenv.FFmpeg(t)
	dir = t.TempDir()
	write := func(name string, data []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	srt := write("a.srt", []byte("1\n00:00:01,000 --> 00:00:03,000\nFirst line, café\n\n2\n00:00:30,000 --> 00:00:33,500\n<i>Last line</i>\n"))
	ass := write("b.ass", []byte(indexedASS))
	sup := write("c.sup", testenv.PGS(640, 360,
		testenv.Cue{Start: 6, End: 10, X: 100, Y: 100, W: 300, H: 60},
		testenv.Cue{Start: 22, End: 30, X: 100, Y: 200, W: 200, H: 60}))
	font := write("font.ttf", []byte("not a real font"))
	mux := func(out string, stats ...string) {
		args := []string{"-nostdin", "-v", "error", "-y",
			"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=10:duration=%d", seconds),
			"-f", "lavfi", "-i", fmt.Sprintf("anoisesrc=d=%d:c=white:r=48000:a=0.4:seed=7", seconds),
			"-i", srt, "-i", ass, "-i", sup,
			"-map", "0:v", "-map", "1:a", "-map", "2:s", "-map", "3:s", "-map", "4:s",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "20", "-c:a", "flac", "-c:s", "copy",
			"-attach", font, "-metadata:s:t", "mimetype=application/x-truetype-font",
			"-metadata:s:s:0", "language=eng", "-metadata:s:s:1", "language=eng", "-metadata:s:s:2", "language=spa",
			"-output_ts_offset", "2.5"}
		args = append(append(append(args, stats...), extra...), out)
		if res, err := testenv.Command(t, "ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg fixture: %v: %s", err, res)
		}
	}
	film := filepath.Join(dir, "film.mkv")
	mux(film)
	if tags {
		var stats []string
		for i := range 3 {
			out, err := testenv.Command(t, "ffprobe", "-v", "error", "-select_streams", "s:"+strconv.Itoa(i), "-count_packets",
				"-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", film).Output()
			if err != nil {
				t.Fatal(err)
			}
			n, err := strconv.Atoi(strings.TrimSpace(strings.Trim(strings.TrimSpace(string(out)), ",")))
			if err != nil {
				t.Fatalf("packet count %q: %v", out, err)
			}
			stats = append(stats, "-metadata:s:s:"+strconv.Itoa(i), "NUMBER_OF_FRAMES="+strconv.Itoa(n+more))
		}
		mux(film, stats...)
	}
	return dir, filmSource(t, dir)
}

// filmSource is the source a scan would make of dir/film.mkv.
func filmSource(t *testing.T, dir string) media.Source {
	t.Helper()
	ctx := context.Background()
	object, err := store.NewPosix(dir).Stat(ctx, "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	probe, err := library.ProbeInput(ctx, filepath.Join(dir, "film.mkv"))
	if err != nil {
		t.Fatal(err)
	}
	return media.Source{
		ID: "indexed", Key: object.Key, ETag: object.ETag, Size: object.Size, Container: probe.Container,
		StartTicks: probe.StartTicks, Streams: (media.Reading{Tracks: probe.Tracks}).Streams(),
	}
}

// el is an EBML element with an 8-byte size.
func el(id uint32, body ...[]byte) []byte {
	var out []byte
	for shift := 24; shift >= 0; shift -= 8 {
		if b := byte(id >> shift); b != 0 || len(out) > 0 {
			out = append(out, b)
		}
	}
	all := bytes.Join(body, nil)
	out = binary.BigEndian.AppendUint64(out, 1<<56|uint64(len(all)))
	return append(out, all...)
}

func num(id uint32, v uint64) []byte { return el(id, binary.BigEndian.AppendUint64(nil, v)) }

func block(track byte, rel int16, flags byte, payload ...[]byte) []byte {
	return append([]byte{0x80 | track, byte(rel >> 8), byte(rel), flags}, bytes.Join(payload, nil)...)
}

func deflate(t *testing.T, data string) []byte {
	t.Helper()
	var out bytes.Buffer
	w := zlib.NewWriter(&out)
	if _, err := w.Write([]byte(data)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

type handMade struct {
	dropCue  bool // The index leaves out the last block of the first track.
	cueInner bool // One cue points at the Block inside its group, not at the group.
}

// handMadeFilm writes the encodings ffmpeg's muxer cannot: a zlib track, a
// header-stripped track, a laced block, two blocks at one time and an ASS track,
// beside sound that is the film's bulk.
func handMadeFilm(t *testing.T, how handMade) (dir string, src media.Source) {
	t.Helper()
	testenv.FFmpeg(t)
	entry := func(number, kind uint64, codec string, more ...[]byte) []byte {
		return el(0xAE, append([][]byte{num(0xD7, number), num(0x73C5, 100+number), num(0x83, kind), el(0x86, []byte(codec))}, more...)...)
	}
	encoding := func(compression ...[]byte) []byte { return el(0x6D80, el(0x6240, el(0x5034, compression...))) }
	header, _, _ := strings.Cut(indexedASS, "Dialogue:")
	tracks := el(0x1654AE6B,
		entry(1, 2, "A_PCM/INT/LIT", el(0xE1, el(0xB5, binary.BigEndian.AppendUint64(nil, 0x40E7700000000000)), num(0x9F, 1), num(0x6264, 16))),
		entry(2, 17, "S_TEXT/UTF8", encoding(num(0x4254, 0))),
		entry(3, 17, "S_TEXT/UTF8", encoding(num(0x4254, 3), el(0x4255, []byte("Stripped ")))),
		entry(4, 17, "S_TEXT/ASS", el(0x63A2, []byte(header))),
	)
	// Track 3 has three blocks, one of two laced frames: the statistic counts frames.
	frames := map[uint64]int{2: 3, 3: 4, 4: 2}
	var tagged [][]byte
	for number, n := range frames {
		tagged = append(tagged, el(0x7373, el(0x63C0, num(0x63C5, 100+number)),
			el(0x67C8, el(0x45A3, []byte("NUMBER_OF_FRAMES")), el(0x447A, []byte("eng")), el(0x4487, []byte(strconv.Itoa(n))))))
	}
	tags := el(0x1254C367, tagged...)
	info := el(0x1549A966, num(0x2AD7B1, 1_000_000))

	type cue struct {
		time, track   uint64
		cluster, into int
	}
	var clusters []byte
	var cues []cue
	group := func(b []byte, duration uint64) []byte { return el(0xA0, el(0xA1, b), num(0x9B, duration)) }
	for i := range 120 {
		at := uint64(i) * 500
		body := num(0xE7, at)
		add := func(track uint64, rel int16, element []byte, inner int) {
			cues = append(cues, cue{at + uint64(rel), track, len(clusters), len(body) + inner})
			body = append(body, element...)
		}
		// Sound first, so that the subtitle blocks are not at the cluster's start.
		body = append(body, el(0xA3, block(1, 0, 0x80, make([]byte, 32<<10)))...)
		switch i {
		case 2:
			add(2, 0, group(block(2, 0, 0, deflate(t, "Zlib line one")), 900), 0)
			add(3, 0, group(block(3, 0, 0, []byte("line one")), 800), 0)
			add(4, 10, group(block(4, 10, 0, []byte("0,0,Default,,0,0,0,,Dialogue one")), 700), 0)
		case 40:
			// Two blocks of one track at one time.
			add(2, 5, group(block(2, 5, 0, deflate(t, "Zlib line two")), 900), 0)
			add(2, 5, group(block(2, 5, 0, deflate(t, "Zlib line two, again")), 900), 0)
			inner := 0
			if how.cueInner {
				inner = 9 // Past the group's ID and 8-byte size.
			}
			add(3, 7, group(block(3, 7, 0, []byte("line two")), 800), inner)
		case 90:
			// Two frames laced in one block (Xiph lacing): one more, then the first's length.
			add(3, 0, group(block(3, 0, 0x02, []byte{1, 5}, []byte("laced"), []byte("frame")), 1000), 0)
			add(4, 0, group(block(4, 0, 0, []byte("1,0,Sign,,0,0,0,,Dialogue two")), 600), 0)
		}
		clusters = append(clusters, el(0x1F43B675, body)...)
	}

	// Four entries, each an ID of 4 bytes and a position of 8, all sizes 8 bytes long.
	const seekHeadLen = 12 + 4*((2+8)+(2+8+4)+(2+8+8))
	infoAt := seekHeadLen
	tracksAt := infoAt + len(info)
	tagsAt := tracksAt + len(tracks)
	clustersAt := tagsAt + len(tags)
	cuesAt := clustersAt + len(clusters)
	seek := func(id uint32, at int) []byte {
		return el(0x4DBB, el(0x53AB, binary.BigEndian.AppendUint32(nil, id)), num(0x53AC, uint64(at)))
	}
	seekHead := el(0x114D9B74, seek(0x1549A966, infoAt), seek(0x1654AE6B, tracksAt), seek(0x1254C367, tagsAt), seek(0x1C53BB6B, cuesAt))
	if len(seekHead) != seekHeadLen {
		t.Fatalf("SeekHead is %d bytes, not %d", len(seekHead), seekHeadLen)
	}
	if how.dropCue {
		for i := len(cues) - 1; i >= 0; i-- {
			if cues[i].track == 2 {
				cues = append(cues[:i], cues[i+1:]...)
				break
			}
		}
	}
	var points []byte
	for _, c := range cues {
		points = append(points, el(0xBB, num(0xB3, c.time),
			el(0xB7, num(0xF7, c.track), num(0xF1, uint64(clustersAt+c.cluster)), num(0xF0, uint64(c.into))))...)
	}
	film := append(el(0x1A45DFA3, el(0x4282, []byte("matroska"))),
		el(0x18538067, seekHead, info, tracks, tags, clusters, el(0x1C53BB6B, points))...)
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "film.mkv"), film, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, filmSource(t, dir)
}

// masked is a stored image track without what ffmpeg draws at random for each
// file it writes: the segment's and the track's identifiers, and the checksums
// over them.
func masked(data []byte) []byte {
	out := bytes.Clone(data)
	maskRandom(out)
	return out
}

func maskRandom(b []byte) {
	for len(b) > 1 {
		idLen := 1
		for mask := byte(0x80); idLen < 4 && b[0]&mask == 0; mask >>= 1 {
			idLen++
		}
		var id uint32
		for _, c := range b[:idLen] {
			id = id<<8 | uint32(c)
		}
		sizeLen := 1
		for mask := byte(0x80); sizeLen < 8 && b[idLen]&mask == 0; mask >>= 1 {
			sizeLen++
		}
		size := int(b[idLen]) & (0xFF >> sizeLen)
		for _, c := range b[idLen+1 : idLen+sizeLen] {
			size = size<<8 | int(c)
		}
		body := b[idLen+sizeLen:]
		body = body[:min(size, len(body))]
		switch id {
		case 0x73A4, 0x73C5, 0x63C5, 0xBF: // SegmentUID, TrackUID, TagTrackUID, CRC-32.
			clear(body)
		case 0x18538067, 0x1549A966, 0x1654AE6B, 0xAE, 0x1254C367, 0x7373, 0x63C0:
			maskRandom(body)
		}
		b = b[idLen+sizeLen+len(body):]
	}
}

func stored(t *testing.T, assets store.Store, key string) []byte {
	t.Helper()
	body, _, err := assets.Open(context.Background(), key, 0, "")
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func sameAssets(t *testing.T, src media.Source, want, got store.Store) {
	t.Helper()
	for _, i := range TextTracks(src) {
		for _, key := range []string{Key(src, i), WebVTTKey(src, i)} {
			w, g := stored(t, want, key), stored(t, got, key)
			if len(w) == 0 || !bytes.Equal(w, g) {
				t.Errorf("track %d, %s: got %q\nthe whole read makes %q", i, filepath.Base(key), g, w)
			}
		}
	}
	for _, i := range ImageTracks(src) {
		w, g := stored(t, want, ImageKey(src, i)), stored(t, got, ImageKey(src, i))
		if len(w) == 0 || !bytes.Equal(masked(w), masked(g)) {
			t.Errorf("image track %d: got %d bytes, the whole read makes %d, and they differ", i, len(g), len(w))
		}
	}
}

func wholeRead(t *testing.T, dir string, src media.Source) store.Store {
	t.Helper()
	assets := store.NewPosix(t.TempDir())
	films := store.NewPosix(dir)
	discard := slog.New(slog.DiscardHandler)
	if err := fillTextWhole(context.Background(), src, films, assets, 0, 0, discard); err != nil {
		t.Fatalf("whole text read: %v", err)
	}
	if _, err := fillImagesWhole(context.Background(), src, films, assets, 0, discard); err != nil {
		t.Fatalf("whole image read: %v", err)
	}
	return assets
}

// fill runs each of the ways a film's tracks are made, into fresh assets.
var fills = map[string]func(ctx context.Context, t *testing.T, src media.Source, films, assets store.Store){
	"text then images": func(ctx context.Context, t *testing.T, src media.Source, films, assets store.Store) {
		if err := FillTextStalling(ctx, src, films, assets, 0, 0, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
		if _, err := FillImages(ctx, src, films, assets, 0, slog.New(slog.DiscardHandler)); err != nil {
			t.Fatal(err)
		}
	},
	"shared": func(ctx context.Context, t *testing.T, src media.Source, films, assets store.Store) {
		res := FillShared(ctx, src, films, assets, SharedOptions{WantText: true, WantImages: true})
		if res.TextErr != nil || res.ImageErr != nil || len(res.ImageLeft) > 0 {
			t.Fatalf("shared: %+v", res)
		}
	},
}

func TestSubtitlesReadThroughTheIndexMatchTheWholeRead(t *testing.T) {
	films := map[string]func(t *testing.T) (string, media.Source){
		"muxed, starting late": func(t *testing.T) (string, media.Source) { return muxedFilm(t, 40, true, 0) },
		"zlib, stripped and laced": func(t *testing.T) (string, media.Source) {
			return handMadeFilm(t, handMade{})
		},
		"a cue at the block inside its group": func(t *testing.T) (string, media.Source) {
			return handMadeFilm(t, handMade{cueInner: true})
		},
	}
	for name, build := range films {
		t.Run(name, func(t *testing.T) {
			dir, src := build(t)
			if len(TextTracks(src)) < 2 {
				t.Fatalf("fixture has %d text tracks", len(TextTracks(src)))
			}
			want := wholeRead(t, dir, src)
			for way, fill := range fills {
				t.Run(way, func(t *testing.T) {
					metered := &meteredStore{Store: store.NewPosix(dir)}
					got := store.NewPosix(t.TempDir())
					fill(context.Background(), t, src, metered, got)
					sameAssets(t, src, want, got)
					if read := metered.bytes.Load(); read >= src.Size/2 {
						t.Errorf("read %d bytes of a film of %d: not by its index", read, src.Size)
					}
				})
			}
		})
	}
}

func TestSubtitlesReadTheWholeFilmWhenTheIndexCannotBeShownComplete(t *testing.T) {
	films := map[string]func(t *testing.T) (string, media.Source){
		"no frame statistic":                  func(t *testing.T) (string, media.Source) { return muxedFilm(t, 40, false, 0) },
		"more frames than the index leads to": func(t *testing.T) (string, media.Source) { return muxedFilm(t, 40, true, 1) },
		"a block the index leaves out": func(t *testing.T) (string, media.Source) {
			return handMadeFilm(t, handMade{dropCue: true})
		},
		"no index":                       func(t *testing.T) (string, media.Source) { return muxedFilm(t, 40, true, 0, "-live", "1") },
		"too small to gain by its index": func(t *testing.T) (string, media.Source) { return muxedFilm(t, 2, true, 0) },
	}
	for name, build := range films {
		t.Run(name, func(t *testing.T) {
			dir, src := build(t)
			want := wholeRead(t, dir, src)
			metered := &meteredStore{Store: store.NewPosix(dir)}
			got := store.NewPosix(t.TempDir())
			fills["shared"](context.Background(), t, src, metered, got)
			sameAssets(t, src, want, got)
			if read := metered.bytes.Load(); read < src.Size {
				t.Errorf("read %d bytes of a film of %d: the whole film was not read", read, src.Size)
			}
		})
	}
}

func TestSubtitlesThroughTheIndexRefuseWhatTheWholeReadRefuses(t *testing.T) {
	dir, src := muxedFilm(t, 40, true, 0)
	film := filepath.Join(dir, "film.mkv")
	if err := os.Truncate(film, src.Size/2); err != nil {
		t.Fatal(err)
	}
	object, err := store.NewPosix(dir).Stat(context.Background(), "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	src.Size, src.ETag = object.Size, object.ETag
	discard := slog.New(slog.DiscardHandler)
	whole := fillTextWhole(context.Background(), src, store.NewPosix(dir), store.NewPosix(t.TempDir()), 0, 0, discard)
	assets := store.NewPosix(t.TempDir())
	got := FillTextStalling(context.Background(), src, store.NewPosix(dir), assets, 0, 0, discard)
	if whole == nil || got == nil || errors.Is(whole, ErrBadFile) != errors.Is(got, ErrBadFile) {
		t.Fatalf("cut film: got %v, the whole read says %v", got, whole)
	}
	for _, i := range TextTracks(src) {
		if stored(t, assets, Key(src, i)) != nil {
			t.Errorf("track %d was stored from a cut film", i)
		}
	}
}

func TestSubtitlesThroughTheIndexKeepStoreFaultsAndVersions(t *testing.T) {
	dir, src := muxedFilm(t, 40, true, 0)
	discard := slog.New(slog.DiscardHandler)
	assets := store.NewPosix(t.TempDir())
	faulty := &meteredStore{Store: store.NewPosix(dir), failRange: true}
	err := FillTextStalling(context.Background(), src, faulty, assets, 0, 0, discard)
	if !errors.Is(err, store.ErrFailed) || errors.Is(err, ErrBadFile) {
		t.Errorf("a store that fails: %v, want the store's error", err)
	}
	stale := src
	stale.ETag = "another-version"
	err = FillTextStalling(context.Background(), stale, store.NewPosix(dir), assets, 0, 0, discard)
	if !errors.Is(err, store.ErrChanged) {
		t.Errorf("a file that changed: %v, want store.ErrChanged", err)
	}
	for _, i := range TextTracks(src) {
		if stored(t, assets, Key(src, i)) != nil || stored(t, assets, Key(stale, i)) != nil {
			t.Errorf("track %d was stored", i)
		}
	}
}

// With the count that used to share the read, a film is read whole once at most.
func TestSubtitlesAndPeakCountReadNoMoreThanBeforePlusTheRanges(t *testing.T) {
	for name, tags := range map[string]bool{"by the index": true, "whole": false} {
		t.Run(name, func(t *testing.T) {
			dir, src := muxedFilm(t, 40, tags, 0)
			ctx := context.Background()
			metered := &meteredStore{Store: store.NewPosix(dir)}
			object := store.Object{Key: src.Key, Size: src.Size, ETag: src.ETag}
			var shared bool
			res := FillShared(ctx, src, metered, store.NewPosix(t.TempDir()), SharedOptions{WantText: true, WantImages: true,
				Peak: &PeakTarget{Run: func(ctx context.Context, r io.Reader, perSecond int64, progress func() int64) (media.Peak, error) {
					shared = true
					return library.ScanPeakReader(ctx, r, 0, src.Size, perSecond, progress)
				}}})
			if res.TextErr != nil || res.ImageErr != nil {
				t.Fatalf("shared: %+v", res)
			}
			subtitles := metered.bytes.Load()
			if shared != res.PeakRan || shared == tags {
				t.Fatalf("the count shared the read: %v, ran: %v", shared, res.PeakRan)
			}
			if !res.PeakRan {
				// The count's own scan, as a worker runs it for a claim given back.
				if _, err := library.ScanPeak(ctx, metered, object, 0); err != nil {
					t.Fatal(err)
				}
			}
			ranged := int64(0)
			if tags {
				ranged = subtitles
			}
			if total := metered.bytes.Load(); total > src.Size+max(ranged, src.Size/8) {
				t.Errorf("%d bytes read of a film of %d, subtitles %d", total, src.Size, subtitles)
			}
		})
	}
}

// The bytes and time of a long film both ways, on storage with a delay for each
// request and the server's 20 MB/s limit on background reads.
func TestSubtitlesByIndexReadFarLessOfALongFilm(t *testing.T) {
	dir, src := muxedFilm(t, 600, true, 0)
	measure := func(run func(films store.Store, assets store.Store) error) (int64, int64, time.Duration) {
		metered := &meteredStore{Store: store.NewPosix(dir), delay: 5 * time.Millisecond}
		began := time.Now()
		if err := run(store.Paced(metered, store.NewPace(20<<20)), store.NewPosix(t.TempDir())); err != nil {
			t.Fatal(err)
		}
		return metered.bytes.Load(), metered.requests.Load(), time.Since(began)
	}
	discard := slog.New(slog.DiscardHandler)
	beforeBytes, beforeRequests, before := measure(func(films, assets store.Store) error {
		return fillTextWhole(context.Background(), src, films, assets, 0, 0, discard)
	})
	afterBytes, afterRequests, after := measure(func(films, assets store.Store) error {
		return FillTextStalling(context.Background(), src, films, assets, 0, 0, discard)
	})
	t.Logf("film %d bytes: whole read %d bytes, %d requests, %s; by index %d bytes, %d requests, %s",
		src.Size, beforeBytes, beforeRequests, before, afterBytes, afterRequests, after)
	if afterBytes*10 > beforeBytes {
		t.Errorf("by index %d bytes, whole read %d: not a tenth", afterBytes, beforeBytes)
	}
}
