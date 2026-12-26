package library

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

// countListing gives a listing to a counter as ffprobe would write it, in the
// pieces given, and says what it measures. The picture is stream 0.
func countListing(text string, size int64, pieces func(string) []string) (media.Peak, error) {
	listing := newPacketListing(0, size)
	for _, piece := range pieces(text) {
		if _, err := io.WriteString(listing, piece); err != nil {
			return media.Peak{}, err
		}
	}
	return listing.peak()
}

func inOneWrite(text string) []string { return []string{text} }

// A picture of a packet a second, with one second of a thousand bytes, and a
// sound of a packet every two seconds. The heaviest four seconds start at two
// or three seconds in: the picture's burst at five seconds and the sound's
// packets at two, four and six.
const sixSeconds = `packet,1,0,10
packet,0,0,100
packet,0,1000,100
packet,1,2000,10
packet,0,2000,100
packet,0,3000,100
packet,1,4000,10
packet,0,4000,100
packet,0,5000,1000
packet,1,6000,10
packet,0,6000,100
stream,0,1/1000,0
stream,1,1/1000,0
`

func TestAListingGivesTheHeaviestFourSecondsOfItsPackets(t *testing.T) {
	// From 2s to 6s: 110 + 100 + 110 + 1000 bytes, and from 3s to 7s as many; the
	// picture alone is 100 + 100 + 100 + 1000 from 2s on.
	want := media.Peak{Bps: 2640, VideoBps: 2600, Exact: true}
	got, err := countListing(sixSeconds, 1<<20, inOneWrite)
	if err != nil || got != want {
		t.Errorf("%+v, %v; want %+v", got, err, want)
	}
}

func TestAListingIsCountedAlikeHoweverItIsWritten(t *testing.T) {
	want, err := countListing(sixSeconds, 1<<20, inOneWrite)
	if err != nil {
		t.Fatal(err)
	}
	for name, pieces := range map[string]func(string) []string{
		"a byte at a time": func(text string) []string { return strings.Split(text, "") },
		"lines": func(text string) []string {
			lines := strings.SplitAfter(text, "\n")
			return lines
		},
		"seven bytes at a time": func(text string) (pieces []string) {
			for len(text) > 7 {
				pieces, text = append(pieces, text[:7]), text[7:]
			}
			return append(pieces, text)
		},
	} {
		got, err := countListing(sixSeconds, 1<<20, pieces)
		if err != nil || got != want {
			t.Errorf("%s: %+v, %v; want %+v", name, got, err, want)
		}
	}
}

// ffprobe cannot say when the first packets of a stream with B-frames are
// decoded until it has seen those after them. They are counted as decoded when
// the first that has a time is: dropped, the window would be short of them, and
// at the start of the file, they would be in a window they are not in.
func TestPacketsBeforeTheFirstDecodeTimeAreCountedAtIt(t *testing.T) {
	text := `packet,0,N/A,300
packet,0,N/A,200
packet,0,5000,100
packet,0,9000,100
stream,0,1/1000,0
`
	// 600 bytes at 5s, and the packet at 9s is outside the four seconds from it.
	want := media.Peak{Bps: 1200, VideoBps: 1200, Exact: true}
	got, err := countListing(text, 1<<20, inOneWrite)
	if err != nil || got != want {
		t.Errorf("%+v, %v; want %+v", got, err, want)
	}
}

// ffprobe gives a packet no decode time where it finds that a stream has more
// B-frames than it thought, which a film whose picture starts late does within
// its first packets, and not only at the start of the stream. The packet is
// counted when the next that has a time is decoded: dropped, the window would be
// short of it, and put with the one before, it would be in a window it is not in.
func TestAPacketWithoutADecodeTimeIsCountedWhenTheNextOneHasIt(t *testing.T) {
	text := `packet,0,0,100
packet,0,N/A,300
packet,0,8000,100
packet,0,9000,100
stream,0,1/1000,0
`
	// 300 bytes with the packet at 8s, and 100 more at 9s, in the four seconds from it.
	want := media.Peak{Bps: 1000, VideoBps: 1000, Exact: true}
	got, err := countListing(text, 1<<20, inOneWrite)
	if err != nil || got != want {
		t.Errorf("%+v, %v; want %+v", got, err, want)
	}
}

// A cover the file carries is listed as a picture of its own, on a clock of its
// own, with a packet that has no time. It does not play: the film is measured
// without it, and its bytes are in no window.
func TestAPictureTheFileCarriesIsNotCounted(t *testing.T) {
	text := `packet,2,N/A,4000
packet,0,0,100
packet,1,0,50
packet,0,1000,100
stream,0,1/1000,0
stream,1,1/1000,0
stream,2,1/90000,1
`
	want := media.Peak{Bps: 500, VideoBps: 400, Exact: true}
	got, err := countListing(text, 1<<20, inOneWrite)
	if err != nil || got != want {
		t.Errorf("%+v, %v; want %+v", got, err, want)
	}
}

func TestAListingIsNotMeasuredWhenWhatItLeavesOutWouldMatter(t *testing.T) {
	good := "packet,0,0,100\npacket,1,0,50\nstream,0,1/1000,0\nstream,1,1/1000,0\n"
	if _, err := countListing(good, 1<<20, inOneWrite); err != nil {
		t.Fatalf("the listing the cases are made from is not measured: %v", err)
	}
	for name, text := range map[string]string{
		"a stream that ends in packets with no time":       "packet,0,0,100\npacket,0,N/A,100\nstream,0,1/1000,0\n",
		"a stream not said to be a carried picture or not": "packet,0,0,100\nstream,0,1/1000,2\n",
		"a stream with no say on whether it is carried":    "packet,0,0,100\nstream,0,1/1000\n",
		"a stream none of whose packets has a time":        "packet,0,0,100\npacket,1,N/A,50\nstream,0,1/1000,0\nstream,1,1/1000,0\n",
		"streams on clocks of their own":                   "packet,0,0,100\npacket,1,0,50\nstream,0,1/1000,0\nstream,1,1/48000,0\n",
		"a clock that is not whole ticks of a second":      "packet,0,0,100\nstream,0,1001/30000,0\n",
		"a stream with packets and no time base":           "packet,0,0,100\npacket,1,0,50\nstream,0,1/1000,0\n",
		"no picture":                                       "packet,1,0,50\nstream,1,1/1000,0\n",
		"no packets":                                       "stream,0,1/1000,0\n",
		"a listing cut in the middle of a line":            "packet,0,0,100\nstream,0,1/1000,0\npacket,0,",
		"more bytes in the packets than the file holds":    "packet,0,0,600\npacket,0,1,600\nstream,0,1/1000,0\n",
		"a packet that is not one of the file":             "packet,0,0,100\nframe,0,1,5\nstream,0,1/1000,0\n",
		"a packet of too many fields":                      "packet,0,0,100,7\nstream,0,1/1000,0\n",
		"a packet of too few":                              "packet,0,100\nstream,0,1/1000,0\n",
		"a stream that is not a number":                    "packet,x,0,100\nstream,0,1/1000,0\n",
		"a time that is not a whole number":                "packet,0,1.5,100\nstream,0,1/1000,0\n",
		"a size under nothing":                             "packet,0,0,-1\nstream,0,1/1000,0\n",
		"a size that is not a number":                      "packet,0,0,N/A\nstream,0,1/1000,0\n",
		"a time base that is not a ratio":                  "packet,0,0,100\nstream,0,1000,0\n",
		"a time base of nothing a second":                  "packet,0,0,100\nstream,0,0/1000,0\n",
		"a time base of a second in no ticks":              "packet,0,0,100\nstream,0,1/0,0\n",
		"a blank line":                                     "packet,0,0,100\n\nstream,0,1/1000,0\n",
		"a time of three hundred digits":                   "packet,0," + strings.Repeat("9", 300) + ",1\n",
		"a line that never ends":                           strings.Repeat("p", maxListedLine+1),
		"a time too late for a window to be counted":       "packet,0,9223372036854775807,100\npacket,0,0,100\nstream,0,1/1000,0\n",
		"a clock finer than the tracks of a file are on":   "packet,0,0,100\nstream,0,1/9999999999,0\n",
	} {
		// The film holds 1000 bytes: the cases are within it but the one that says so.
		if got, err := countListing(text, 1000, inOneWrite); !errors.Is(err, ErrNoPeak) || got != (media.Peak{}) {
			t.Errorf("%s: %+v, %v; want no peak", name, got, err)
		}
	}
}

// A long film with more than maxPeakSamples advancing packets (such as a long
// TrueHD remux) is counted exactly with bounded memory rather than failing as
// no-peak.
func TestAListingStreamsMoreThanMaxPeakSamplesWithBoundedMemory(t *testing.T) {
	listing := newPacketListing(0, 1<<40)
	const (
		totalTicks = 3600 * 1000 // 1 hour at 1 ms ticks.
		burstStart = 1_800_000   // Mid-film burst far behind the end.
		stepMs     = 40          // 25 fps video.
	)
	// Emit 1 video packet every 40 ms and 48 audio packets per video step (~1,225 pkt/s, >4.4M packets total).
	var buf strings.Builder
	buf.Grow(1 << 20)
	packets := 0
	for tick := 0; tick < totalTicks; tick += stepMs {
		vsize := 10
		if tick >= burstStart && tick < burstStart+4000 {
			vsize = 500
		}
		buf.WriteString("packet,0,")
		buf.WriteString(strconv.Itoa(tick))
		buf.WriteByte(',')
		buf.WriteString(strconv.Itoa(vsize))
		buf.WriteByte('\n')
		packets++
		for a := range 48 {
			at := tick + (a*stepMs)/48
			asize := 2
			if at >= burstStart && at < burstStart+4000 {
				asize = 20
			}
			buf.WriteString("packet,1,")
			buf.WriteString(strconv.Itoa(at))
			buf.WriteByte(',')
			buf.WriteString(strconv.Itoa(asize))
			buf.WriteByte('\n')
			packets++
		}
		if buf.Len() >= 512<<10 {
			if _, err := io.WriteString(listing, buf.String()); err != nil {
				t.Fatalf("after %d packets: %v", packets, err)
			}
			buf.Reset()
		}
	}
	if buf.Len() > 0 {
		if _, err := io.WriteString(listing, buf.String()); err != nil {
			t.Fatalf("writing tail: %v", err)
		}
	}
	if packets <= maxPeakSamples {
		t.Fatalf("generated %d packets; want more than maxPeakSamples (%d)", packets, maxPeakSamples)
	}
	if got := len(listing.all.pending); got >= maxPeakSamples/16 {
		t.Fatalf("pending buffer grew to %d packets; want bounded streaming window", got)
	}
	if _, err := io.WriteString(listing, "stream,0,1/1000,0\nstream,1,1/1000,0\n"); err != nil {
		t.Fatal(err)
	}
	got, err := listing.peak()
	if err != nil {
		t.Fatalf("peak: %v", err)
	}
	// Burst window [burstStart, burstStart+4000): 100 video packets * 500 + 4800 audio packets * 20.
	want := media.Peak{Bps: (100*500 + 4800*20) * 2, VideoBps: (100 * 500) * 2, Exact: true}
	if got != want {
		t.Errorf("peak = %+v, want %+v", got, want)
	}
}

// A hostile listing whose packets never advance past the streaming horizon
// still stops at maxPeakSamples instead of exhausting memory.
func TestAListingRefusesMoreThanMaxPeakSamplesInOneWindow(t *testing.T) {
	listing := newPacketListing(0, 1<<40)
	const lines = 1 << 16
	chunk := strings.Repeat("packet,0,0,1\n", lines)
	var err error
	written := 0
	for ; err == nil && written <= maxPeakSamples/lines; written++ {
		_, err = io.WriteString(listing, chunk)
	}
	if !errors.Is(err, ErrNoPeak) {
		t.Fatalf("%d packets at one timestamp: %v; want no peak", written*lines, err)
	}
	if counted := len(listing.all.pending); counted != maxPeakSamples {
		t.Errorf("%d packets buffered; want %d, the most", counted, maxPeakSamples)
	}
}

// A packet arriving out of order behind the already-evicted streaming horizon
// cannot be scored accurately, so the listing fails cleanly as ErrNoPeak.
func TestAListingRefusesOutOfOrderPacketPastStreamingWindow(t *testing.T) {
	listing := newPacketListing(0, 1<<40)
	var buf strings.Builder
	for i := range streamFlushPackets + 20_000 {
		buf.WriteString("packet,0,")
		buf.WriteString(strconv.Itoa(i * 2))
		buf.WriteString(",1\n")
	}
	if _, err := io.WriteString(listing, buf.String()); err != nil {
		t.Fatalf("priming stream: %v", err)
	}
	if !listing.video.evicted {
		t.Fatal("streaming window did not evict; test proves nothing")
	}
	if _, err := io.WriteString(listing, "packet,0,0,5000\n"); !errors.Is(err, ErrNoPeak) {
		t.Errorf("late packet gave %v; want ErrNoPeak", err)
	}
}

// Streaming compaction matches offline peakOf exactly across negative starting
// audio times, duplicate timestamps, and reorder jitter within the horizon.
func TestAListingStreamingMatchesOfflinePeakBitrate(t *testing.T) {
	listing := newPacketListing(0, 1<<40)
	var video, others []peakSample
	var buf strings.Builder
	// Start audio at -5 ms like AC-3 priming, run 100 s with slight reorder jitter.
	add := func(stream int, at, sz int64) {
		buf.WriteString("packet,")
		buf.WriteString(strconv.Itoa(stream))
		buf.WriteByte(',')
		buf.WriteString(strconv.FormatInt(at, 10))
		buf.WriteByte(',')
		buf.WriteString(strconv.FormatInt(sz, 10))
		buf.WriteByte('\n')
		if stream == 0 {
			video = append(video, peakSample{at: at, size: sz})
		} else {
			others = append(others, peakSample{at: at, size: sz})
		}
	}
	add(1, -5, 1792)
	for i := int64(0); i < streamFlushPackets+15_000; i++ {
		at := i * 2
		// Inject a deterministic jitter within ±50 ms and a peak burst at 30 s.
		jitter := (i%7 - 3) * 15
		vsize := int64(100 + i%50)
		if at >= 30_000 && at < 34_000 {
			vsize += 900
		}
		if at+jitter >= 0 {
			add(0, at+jitter, vsize)
		} else {
			add(0, at, vsize)
		}
		if i%10 == 0 {
			add(1, at, 300)
		}
		if buf.Len() >= 256<<10 {
			if _, err := io.WriteString(listing, buf.String()); err != nil {
				t.Fatal(err)
			}
			buf.Reset()
		}
	}
	buf.WriteString("stream,0,1/1000,0\nstream,1,1/1000,0\n")
	if _, err := io.WriteString(listing, buf.String()); err != nil {
		t.Fatal(err)
	}
	if !listing.all.evicted {
		t.Fatal("streaming window did not evict; test proves nothing")
	}
	got, err := listing.peak()
	if err != nil {
		t.Fatalf("streaming peak: %v", err)
	}
	want, err := peakOf(video, others, 1000)
	if err != nil {
		t.Fatalf("offline peakOf: %v", err)
	}
	if got != want {
		t.Errorf("streaming %+v != offline %+v", got, want)
	}
}

// Non-1 ms clocks (e.g. Matroska TimestampScale = 100 us, 1/10000 ticks/s)
// stream and evict accurately when initialized with their real clock.
func TestAListingStreamsNonMillisecondClockWithBoundedMemory(t *testing.T) {
	const perSecond = 10_000
	listing := newPacketListingPerSecond(0, 1<<40, perSecond)
	var video, others []peakSample
	var buf strings.Builder
	// Emit > streamFlushPackets packets spanning ~140 s at 1/10000 ticks/s.
	const totalSteps = streamFlushPackets + 10_000
	for i := int64(0); i < totalSteps; i++ {
		at := i * 20 // 2 ms per packet -> ~151 s total (> 64 s horizon).
		vsize := int64(50)
		if at >= 40*perSecond && at < 44*perSecond {
			vsize = 500
		}
		buf.WriteString("packet,0,")
		buf.WriteString(strconv.FormatInt(at, 10))
		buf.WriteByte(',')
		buf.WriteString(strconv.FormatInt(vsize, 10))
		buf.WriteByte('\n')
		video = append(video, peakSample{at: at, size: vsize})
		if buf.Len() >= 256<<10 {
			if _, err := io.WriteString(listing, buf.String()); err != nil {
				t.Fatal(err)
			}
			buf.Reset()
		}
	}
	buf.WriteString("stream,0,1/10000,0\n")
	if _, err := io.WriteString(listing, buf.String()); err != nil {
		t.Fatal(err)
	}
	if !listing.video.evicted {
		t.Fatal("non-1ms streaming window did not evict; test proves nothing")
	}
	got, err := listing.peak()
	if err != nil {
		t.Fatalf("non-1ms streaming peak: %v", err)
	}
	want, err := peakOf(video, others, perSecond)
	if err != nil {
		t.Fatalf("offline peakOf: %v", err)
	}
	if got != want {
		t.Errorf("non-1ms streaming %+v != offline %+v", got, want)
	}
}

// A line that does not end is not held for ever: the listing is refused as it is
// written, and not when it is found to have no end.
func TestAListingWithALineThatNeverEndsIsRefusedAsItIsWritten(t *testing.T) {
	listing := newPacketListing(0, 1<<20)
	if _, err := io.WriteString(listing, strings.Repeat("p", maxListedLine+1)); !errors.Is(err, ErrNoPeak) {
		t.Errorf("%v; want no peak", err)
	}
}

// A scan is given the whole of a film, which the bytes a reading may be given
// fall short of for a long one; what any other use is given is bounded as ever.
func TestAUseIsGivenNoMoreOfAFilmThanItsLimit(t *testing.T) {
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, "film.mkv"), bytes.Repeat([]byte{7}, 64<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	films := store.NewPosix(folder)
	object, err := films.Stat(context.Background(), "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	readAll := func(input string, _ *servedStore, _ *readingInput) error {
		response, err := http.Get(input)
		if err != nil {
			return err
		}
		defer response.Body.Close()
		_, err = io.Copy(io.Discard, response.Body)
		return err
	}
	if err := Open(films, object).withInputUpTo(context.Background(), object.Size, readAll); err != nil {
		t.Errorf("a film read whole within a limit of its size: %v", err)
	}
	if err := Open(films, object).withInputUpTo(context.Background(), object.Size/2, readAll); !pastLimit(err, "bytes") {
		t.Errorf("a film read whole within a limit of half its size: %v; want the limit on bytes", err)
	}
}
