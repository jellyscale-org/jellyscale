package subtitles

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

// stubReader reads a picture as the line its ink is wide, so that a test can tell which cue a text was read
// from, and which of the pictures it was handed a read was for.
type stubReader struct {
	check func(pack string) error
	read  func(ctx context.Context, pictures [][]byte) ([]string, error)
}

func (s stubReader) Check(pack string) error {
	if s.check == nil {
		return nil
	}
	return s.check(pack)
}

func (s stubReader) Read(ctx context.Context, _ string, pictures [][]byte) ([]string, error) {
	if s.read == nil {
		return linesOf(pictures), nil
	}
	return s.read(ctx, pictures)
}

// lineOf names a cue after the width of its ink, which is the width of its picture less the margins.
func lineOf(picture []byte) string {
	var width, height int
	if _, err := fmt.Sscanf(string(picture[:min(len(picture), 40)]), "P5\n%d %d\n", &width, &height); err != nil {
		panic(err)
	}
	return fmt.Sprintf("line %d", width-2*ocrMargin)
}

func linesOf(pictures [][]byte) []string {
	lines := make([]string, len(pictures))
	for i, picture := range pictures {
		lines[i] = lineOf(picture)
	}
	return lines
}

// cueTrack is n cues of ink 12, 13, 14... pixels wide, each shown for a second from the second 2i.
func cueTrack(n int) []timedSet {
	var sets []timedSet
	for i := range n {
		sets = append(sets, timedSet{int64(i) * 2000, shows(0, 0x80, false, bar(12+i))}, timedSet{int64(i)*2000 + 1000, clears(1)})
	}
	return sets
}

// filmOf is a film that gives the decoder these display sets and nothing else.
func filmOf(sets ...timedSet) func(context.Context, feedSet) error {
	return func(_ context.Context, feed feedSet) error {
		for _, s := range sets {
			if err := feed(s.pts, s.data); err != nil {
				return err
			}
		}
		return nil
	}
}

type derived struct {
	*derivation
	assets store.Store
}

func newDerived(t *testing.T, reader PictureReader) derived {
	t.Helper()
	assets := store.NewPosix(t.TempDir())
	src := media.Source{ID: "film", ETag: "v1"}
	return derived{&derivation{src: src, assets: assets, reader: reader, index: 3, stats: DerivedStats{Path: PathNone}}, assets}
}

// stored is what the derivation stored, and whether it stored anything.
func (d derived) stored(t *testing.T) (string, bool) {
	t.Helper()
	body, _, err := d.assets.Open(context.Background(), DerivedKey(d.src, d.index), 0, "")
	if errors.Is(err, store.ErrNotFound) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	text, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return string(text), true
}

func TestDerivePutsTheTextOfEveryCueOnceItHasAllOfIt(t *testing.T) {
	d := newDerived(t, stubReader{})
	if err := d.derive(context.Background(), "eng", filmOf(cueTrack(3)...)); err != nil {
		t.Fatal(err)
	}
	const want = `WEBVTT

00:00:00.000 --> 00:00:01.000
line 12

00:00:02.000 --> 00:00:03.000
line 13

00:00:04.000 --> 00:00:05.000
line 14

`
	if got, stored := d.stored(t); !stored || got != want {
		t.Fatalf("stored %v: %q, want %q", stored, got, want)
	}
	if s := d.stats; s.DisplaySets != 6 || s.Cues != 3 || s.Written != 3 || s.Empty != 0 || s.Unreadable != 0 || s.Oversize != 0 {
		t.Errorf("stats = %+v", s)
	}
}

// The text of each picture goes to its own cue though the chunks are read in any order: the first is the last
// to end.
func TestDeriveKeepsEachTextWithItsCueWhicheverChunkEndsFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const cues = 250
		release := make(chan struct{})
		var reads atomic.Int32
		d := newDerived(t, stubReader{read: func(ctx context.Context, pictures [][]byte) ([]string, error) {
			reads.Add(1)
			if lineOf(pictures[0]) == "line 12" {
				<-release // The first chunk is read last.
			}
			return linesOf(pictures), nil
		}})
		ended := make(chan error, 1)
		go func() { ended <- d.derive(context.Background(), "eng", filmOf(cueTrack(cues)...)) }()
		synctest.Wait() // The second and the third chunk have been read, and the first has not.
		if got := reads.Load(); got != 3 {
			t.Fatalf("%d reads started before the first ended, want the 3 chunks", got)
		}
		close(release)
		if err := <-ended; err != nil {
			t.Fatal(err)
		}
		var want []textCue
		for i := range cues {
			want = append(want, textCue{startMs: int64(i) * 2000, endMs: int64(i)*2000 + 1000, text: fmt.Sprintf("line %d", 12+i)})
		}
		if got, _ := d.stored(t); got != string(webVTT(want)) {
			t.Fatalf("a text went to a cue of another chunk:\n%.300s", got)
		}
	})
}

func TestDeriveReadsTwoChunksAtOnceAndNoMore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var started, running, most atomic.Int32
		var mu sync.Mutex
		var sizes []int
		d := newDerived(t, stubReader{read: func(ctx context.Context, pictures [][]byte) ([]string, error) {
			started.Add(1)
			mu.Lock()
			sizes = append(sizes, len(pictures))
			mu.Unlock()
			now := running.Add(1)
			for seen := most.Load(); now > seen && !most.CompareAndSwap(seen, now); seen = most.Load() {
			}
			<-release
			running.Add(-1)
			return linesOf(pictures), nil
		}})
		ended := make(chan error, 1)
		go func() { ended <- d.derive(context.Background(), "eng", filmOf(cueTrack(350)...)) }() // 100, 100, 100 and 50 cues.
		synctest.Wait()
		if got := started.Load(); got != 2 {
			t.Fatalf("%d reads started with none ended, want two, the third chunk waiting for one of them", got)
		}
		release <- struct{}{}
		synctest.Wait()
		if got := started.Load(); got != 3 {
			t.Fatalf("%d reads started after one ended, want the third chunk's, and the last waiting for another", got)
		}
		release <- struct{}{}
		synctest.Wait()
		if got := started.Load(); got != 4 {
			t.Fatalf("%d reads started after two ended, want all four", got)
		}
		close(release)
		if err := <-ended; err != nil {
			t.Fatal(err)
		}
		if got := most.Load(); got != 2 {
			t.Errorf("%d reads at once at most, want 2", got)
		}
		slices.Sort(sizes)
		if !slices.Equal(sizes, []int{50, 100, 100, 100}) {
			t.Errorf("the reads were of %v pictures, want a hundred to each but the last", sizes)
		}
	})
}

// A read that fails ends the others, which are of no use now, and is the run's error rather than what the
// film's reading reports of the run having ended.
func TestDeriveEndsEveryReadWhenOneFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		crashed := errors.New("tesseract crashed")
		var reads, endedWith atomic.Int32
		d := newDerived(t, stubReader{read: func(ctx context.Context, pictures [][]byte) ([]string, error) {
			if reads.Add(1) == 2 {
				return nil, crashed
			}
			<-ctx.Done()
			endedWith.Add(1)
			return nil, ctx.Err()
		}})
		err := d.derive(context.Background(), "eng", filmOf(cueTrack(350)...))
		if !errors.Is(err, crashed) {
			t.Fatalf("err = %v, want the read's", err)
		}
		if endedWith.Load() == 0 {
			t.Error("the read that was under way was left to finish")
		}
		if _, stored := d.stored(t); stored {
			t.Error("a text was stored by a run that failed")
		}
	})
}

func TestDeriveRefusesADamagedTrackWithoutStoringAnything(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDerived(t, stubReader{read: func(ctx context.Context, pictures [][]byte) ([]string, error) {
			<-ctx.Done() // Under way when the track is found to be damaged.
			return nil, ctx.Err()
		}})
		cues := cueTrack(150)
		film := filmOf(append(cues, timedSet{400_000, []byte{0x16, 0x00}})...) // A segment header cut short.
		err := d.derive(context.Background(), "eng", film)
		if !errors.Is(err, ErrBadFile) {
			t.Fatalf("err = %v, want the file's refusal and not the end of a read", err)
		}
		if _, stored := d.stored(t); stored {
			t.Error("a text was stored for a damaged track")
		}
	})
}

func TestDeriveFailsWhenAReaderGivesTheWrongNumberOfTexts(t *testing.T) {
	d := newDerived(t, stubReader{read: func(_ context.Context, pictures [][]byte) ([]string, error) {
		return linesOf(pictures)[1:], nil
	}})
	err := d.derive(context.Background(), "eng", filmOf(cueTrack(3)...))
	if err == nil || errors.Is(err, ErrBadFile) || !strings.Contains(err.Error(), "2 texts for 3 pictures") {
		t.Fatalf("err = %v, want a failure of the reader, which is not the file's", err)
	}
}

// A track may lose one cue in a hundred to pictures that cannot be read, and the pictures too large to read
// are such: past that the text would have holes, and none is kept.
func TestDeriveRefusesATrackThatLosesMoreThanOneCueInAHundred(t *testing.T) {
	unreadable := set(pcsOf(0, 0x80, 0, 0, refOf(0, 0, 0, 0)), paletteOf(0, inkWhite), objectOf(0, 4, 1, []byte{1, 0, 0}), endSegment)
	wide := set(pcsSized(4096, 4096, 0, 0x80, 0, 0, refOf(0, 0, 0, 0)), paletteOf(0, inkWhite), objectOf(0, 4090, 1, runLengths(strings.Repeat("1", 4090))), endSegment)
	track := func(replaced ...[]byte) []timedSet {
		sets := cueTrack(100)
		for i, picture := range replaced {
			sets[2*i].data = picture
		}
		return sets
	}
	for _, tc := range []struct {
		name                          string
		sets                          []timedSet
		refused                       bool
		written, unreadable, oversize int
	}{
		{"a picture too wide to draw", track(wide), false, 99, 0, 1},
		{"a picture that cannot be decoded", track(unreadable), false, 99, 1, 0},
		{"two of the first", track(wide, wide), true, 0, 0, 2},
		{"one of each", track(wide, unreadable), true, 0, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDerived(t, stubReader{})
			err := d.derive(context.Background(), "eng", filmOf(tc.sets...))
			if got, stored := d.stored(t); stored == tc.refused {
				t.Errorf("stored = %v, refused = %v: %.100q", stored, tc.refused, got)
			}
			if tc.refused != errors.Is(err, ErrBadFile) || (err != nil) != tc.refused {
				t.Errorf("err = %v, refused = %v", err, tc.refused)
			}
			if s := d.stats; s.Unreadable != tc.unreadable || s.Oversize != tc.oversize || s.Written != tc.written {
				t.Errorf("stats = %+v, want %d unreadable, %d oversize, %d written", s, tc.unreadable, tc.oversize, tc.written)
			}
		})
	}
}

func TestDeriveLeavesOutACueInWhichNothingWasReadAndRefusesATrackOfNoText(t *testing.T) {
	blank := func(skip ...int) stubReader {
		return stubReader{read: func(_ context.Context, pictures [][]byte) ([]string, error) {
			lines := linesOf(pictures)
			for _, i := range skip {
				lines[i] = " \n\f "
			}
			return lines, nil
		}}
	}
	t.Run("some", func(t *testing.T) {
		d := newDerived(t, blank(1))
		if err := d.derive(context.Background(), "eng", filmOf(cueTrack(3)...)); err != nil {
			t.Fatal(err)
		}
		got, _ := d.stored(t)
		if strings.Contains(got, "line 13") || !strings.Contains(got, "line 12") || !strings.Contains(got, "line 14") || d.stats.Empty != 1 || d.stats.Written != 2 {
			t.Fatalf("stats = %+v: %q", d.stats, got)
		}
	})
	t.Run("all", func(t *testing.T) {
		d := newDerived(t, blank(0, 1, 2))
		if err := d.derive(context.Background(), "eng", filmOf(cueTrack(3)...)); !errors.Is(err, ErrBadFile) {
			t.Fatalf("err = %v, want a track of pictures with no text refused", err)
		}
		if _, stored := d.stored(t); stored {
			t.Error("a text with no cue was stored for pictures that hold none")
		}
	})
	t.Run("a track with no cue", func(t *testing.T) {
		d := newDerived(t, stubReader{})
		if err := d.derive(context.Background(), "eng", filmOf()); err != nil {
			t.Fatal(err)
		}
		if got, stored := d.stored(t); !stored || got != "WEBVTT\n\n" {
			t.Fatalf("stored %v: %q, want a text with no cue, which is what the track shows", stored, got)
		}
	})
}

func TestDerivedTextIsBoundedInCuesAndInBytes(t *testing.T) {
	t.Run("cues", func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		reads := newPictureReads(ctx, cancel, stubReader{read: func(_ context.Context, pictures [][]byte) ([]string, error) {
			return make([]string, len(pictures)), nil
		}}, "eng")
		var err error
		added := 0
		for ; err == nil && added <= maxDerivedCues+1; added++ {
			err = reads.add(textCue{}, []byte("P5\n"))
		}
		reads.wait()
		if !errors.Is(err, ErrBadFile) || added != maxDerivedCues+1 {
			t.Fatalf("added %d cues, err = %v, want the cue after %d refused", added, err, maxDerivedCues)
		}
	})
	t.Run("bytes", func(t *testing.T) {
		d := newDerived(t, stubReader{})
		huge := &pictureReads{chunks: []*chunk{{cues: []textCue{{endMs: 1, text: strings.Repeat("a", maxDerivedBytes)}}}}}
		d.stats.Cues = 1
		if _, err := d.text(huge); !errors.Is(err, ErrBadFile) {
			t.Fatalf("err = %v, want a text of more than %d bytes refused", err, maxDerivedBytes)
		}
	})
}

func TestDeriveTextAsksTheReaderBeforeItReadsTheFilm(t *testing.T) {
	src := media.Source{ID: "film", ETag: "v1", Container: "mkv", Streams: []media.MediaStream{
		{Index: 3, Type: "Subtitle", Codec: "PGSSUB", Language: "spa"},
		{Index: 4, Type: "Subtitle", Codec: "PGSSUB", Language: "tlh"},
		{Index: 5, Type: "Subtitle", Codec: "SUBRIP", Language: "eng"},
	}}
	cannot := errors.New("no pack for spa")
	var asked []string
	reader := stubReader{check: func(pack string) error { asked = append(asked, pack); return cannot }}
	assets := store.NewPosix(t.TempDir())
	// With no store for the film, any read of it is a panic.
	stats, err := DeriveText(context.Background(), src, nil, assets, nil, reader, 3, 0, slog.New(slog.DiscardHandler))
	if !errors.Is(err, cannot) || !slices.Equal(asked, []string{"spa"}) {
		t.Fatalf("err = %v after asking %v, want the reader's refusal of the spanish pack", err, asked)
	}
	if stats.Path != PathNone {
		t.Errorf("path = %q, want none: the film was not read", stats.Path)
	}
	for _, index := range []int{4, 5, 9} {
		if _, err := DeriveText(context.Background(), src, nil, assets, nil, reader, index, 0, slog.New(slog.DiscardHandler)); err == nil || errors.Is(err, cannot) {
			t.Errorf("stream %d: err = %v, want a refusal before the reader is asked", index, err)
		}
	}
	if len(asked) != 1 {
		t.Errorf("asked %v: the reader was asked about a stream it does not read", asked)
	}
}

func TestDeriveFailsWhenTheLastReadFailsAfterTheFilmIsRead(t *testing.T) {
	crashed := errors.New("tesseract was killed")
	d := newDerived(t, stubReader{read: func(context.Context, [][]byte) ([]string, error) { return nil, crashed }})
	if err := d.derive(context.Background(), "eng", filmOf(cueTrack(3)...)); !errors.Is(err, crashed) {
		t.Fatalf("err = %v, want the read's", err)
	}
	if got, stored := d.stored(t); stored {
		t.Fatalf("a text was stored for pictures that were not read: %q", got)
	}
}

// Pictures wait in memory to be read, so a chunk is cut by their bytes as well as by their number.
func TestPictureReadsCutAChunkOfLargePictures(t *testing.T) {
	var mu sync.Mutex
	var sizes []int
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	reads := newPictureReads(ctx, cancel, stubReader{read: func(_ context.Context, pictures [][]byte) ([]string, error) {
		mu.Lock()
		sizes = append(sizes, len(pictures))
		mu.Unlock()
		return make([]string, len(pictures)), nil
	}}, "eng")
	for range 8 {
		if err := reads.add(textCue{}, make([]byte, chunkBytes/4)); err != nil {
			t.Fatal(err)
		}
	}
	reads.wait()
	if !slices.Equal(sizes, []int{4, 4}) {
		t.Fatalf("the reads were of %v pictures of a quarter of a chunk, want 4 and 4", sizes)
	}
}

// A picture is let go of once it has been read: a track holds thousands of them, and only the chunks that wait or are
// being read may be in memory.
func TestPictureReadsLetGoOfAPictureOnceItIsRead(t *testing.T) {
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	reads := newPictureReads(ctx, cancel, stubReader{read: func(_ context.Context, pictures [][]byte) ([]string, error) {
		return make([]string, len(pictures)), nil
	}}, "eng")
	for range chunkPictures + 1 {
		if err := reads.add(textCue{}, []byte("P5\n")); err != nil {
			t.Fatal(err)
		}
	}
	if err := reads.send(); err != nil {
		t.Fatal(err)
	}
	reads.wait()
	for i, c := range reads.chunks {
		if c.pictures != nil {
			t.Errorf("chunk %d still holds %d pictures", i, len(c.pictures))
		}
	}
}

// A run that has ended starts no read, though a child is free: the pictures are of no use.
func TestPictureReadsStartNoReadOnceTheRunHasEnded(t *testing.T) {
	over := errors.New("the run is over")
	for range 50 { // The choice between a free child and the end of the run is the select's, so ask it often.
		ctx, cancel := context.WithCancelCause(context.Background())
		var read atomic.Bool
		reads := newPictureReads(ctx, cancel, stubReader{read: func(_ context.Context, pictures [][]byte) ([]string, error) {
			read.Store(true)
			return make([]string, len(pictures)), nil
		}}, "eng")
		cancel(over)
		var err error
		for range chunkPictures {
			err = reads.add(textCue{}, []byte("P5\n"))
		}
		reads.wait()
		if !errors.Is(err, over) || read.Load() {
			t.Fatalf("err = %v, read = %v, want the end of the run and no read", err, read.Load())
		}
	}
}

// blocksReads is a film's store that answers no read until the caller gives up.
type blocksReads struct{ store.Store }

func (blocksReads) ReadRange(ctx context.Context, _ string, _, _ int64, _ string) ([]byte, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (blocksReads) Open(ctx context.Context, _ string, _ int64, _ string) (io.ReadCloser, store.Object, error) {
	<-ctx.Done()
	return nil, store.Object{}, ctx.Err()
}

// The film is read for as long as the timeout allows, which is an hour unless the worker says otherwise, and no text is
// kept of the part that was.
func TestDeriveTextGivesUpAtItsTimeout(t *testing.T) {
	src := media.Source{ID: "film", ETag: "v1", Container: "mkv", Size: 1 << 20, Streams: []media.MediaStream{{Index: 3, Type: "Subtitle", Codec: "PGSSUB", Language: "eng"}}}
	cues := library.ImageCues{3: {Codec: "pgs", HasRelativePos: true, Unit: 1_000_000, Points: [][4]int64{{0, 1000, 0, 0}}}}
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		want    string
	}{
		{"set", 10 * time.Minute, "10m0s"},
		{"not set", 0, "1h0m0s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				assets := store.NewPosix(t.TempDir())
				stats, err := DeriveText(context.Background(), src, blocksReads{}, assets, cues, stubReader{}, 3, tc.timeout, slog.New(slog.DiscardHandler))
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "took longer than "+tc.want) {
					t.Fatalf("err = %v, want the timeout of %s", err, tc.want)
				}
				if errors.Is(err, ErrBadFile) {
					t.Errorf("a film that was slow is not a refusal of the film: %v", err)
				}
				if stats.Path != PathRanged {
					t.Errorf("path = %q, want the film to be read by its cue points", stats.Path)
				}
			})
		})
	}
}

// The last cue of a track is often one that nothing clears: it lasts as long as a cue does.
func TestDeriveGivesTheCueThatNothingEndsTheLengthOfACue(t *testing.T) {
	d := newDerived(t, stubReader{})
	if err := d.derive(context.Background(), "eng", filmOf(timedSet{5000, shows(0, 0x80, false, bar(12))})); err != nil {
		t.Fatal(err)
	}
	want := string(webVTT([]textCue{{startMs: 5000, endMs: 5000 + defaultMaxCueDurationMs, text: "line 12"}}))
	if got, _ := d.stored(t); got != want {
		t.Fatalf("stored %q, want %q", got, want)
	}
}

// What the children ran is counted for each, so that two that ran together count twice. The clock is the bubble's,
// which moves only as far as the reads sleep.
func TestDeriveCountsTheTimeTheChildrenRanTogether(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		d := newDerived(t, stubReader{read: func(_ context.Context, pictures [][]byte) ([]string, error) {
			time.Sleep(3 * time.Second)
			return linesOf(pictures), nil
		}})
		if err := d.derive(context.Background(), "eng", filmOf(cueTrack(150)...)); err != nil { // Two chunks, read together.
			t.Fatal(err)
		}
		if got := d.stats.Reading; got != 6*time.Second {
			t.Errorf("reading = %s, want the 3 s of each of two reads", got)
		}
	})
}

// Tesseract is the reader unless a worker is given another: with none of it on the path, the run says so before it
// reads the film.
func TestDeriveTextReadsWithTesseractUnlessGivenAnotherReader(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	src := media.Source{ID: "film", ETag: "v1", Streams: []media.MediaStream{{Index: 3, Type: "Subtitle", Codec: "PGSSUB", Language: "eng"}}}
	assets := store.NewPosix(t.TempDir())
	_, err := DeriveText(context.Background(), src, nil, assets, nil, nil, 3, 0, slog.New(slog.DiscardHandler))
	if err == nil || !strings.Contains(err.Error(), "tesseract") {
		t.Fatalf("err = %v, want the absence of tesseract", err)
	}
	if errors.Is(err, ErrBadFile) {
		t.Errorf("a worker without tesseract is not a film that is refused: %v", err)
	}
}
