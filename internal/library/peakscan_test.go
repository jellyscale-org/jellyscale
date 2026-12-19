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
	listing := &packetListing{picture: 0, size: size, streams: map[int]*listedStream{}}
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

// What it counts is bounded as what an index is: a film with more packets than
// are counted ends the listing, and is not measured over some of them.
func TestAListingWithMorePacketsThanAreCountedIsNotMeasured(t *testing.T) {
	listing := &packetListing{picture: 0, size: 1 << 40, streams: map[int]*listedStream{}}
	const lines = 1 << 16
	var chunk strings.Builder
	for at := range lines {
		chunk.WriteString("packet,0," + strconv.Itoa(at) + ",1\n")
	}
	var err error
	written := 0
	for ; err == nil && written <= maxPeakSamples/lines; written++ {
		_, err = io.WriteString(listing, chunk.String())
	}
	if !errors.Is(err, ErrNoPeak) {
		t.Fatalf("%d packets given: %v; want no peak", written*lines, err)
	}
	if counted := len(listing.video); counted != maxPeakSamples {
		t.Errorf("%d packets counted; want %d, the most", counted, maxPeakSamples)
	}
}

// A line that does not end is not held for ever: the listing is refused as it is
// written, and not when it is found to have no end.
func TestAListingWithALineThatNeverEndsIsRefusedAsItIsWritten(t *testing.T) {
	listing := &packetListing{picture: 0, size: 1 << 20, streams: map[int]*listedStream{}}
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
