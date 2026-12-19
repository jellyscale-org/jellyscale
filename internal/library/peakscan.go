package library

import (
	"bytes"
	"context"
	"errors"
	"strconv"
	"strings"

	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	"jellyscale/internal/store"
)

// ScanPeak is the exact peak of a film, counted over every packet ffprobe lists
// in it, which the index of a Matroska film cannot give: it reads all of the
// film. It is the worker's to do beside its other work, one film at a time,
// and never in the course of a request. picture is the index of the film's
// picture stream, as its reading stored it. The peak has no init bytes: they are
// not a matter of packets.
func ScanPeak(ctx context.Context, films store.Store, object store.Object, picture int) (media.Peak, error) {
	film := Open(films, object)
	var peak media.Peak
	// All of the film is read once, and what ffprobe asks of its ends first is
	// read again, within what a reading may be given beyond it.
	err := film.withInputUpTo(ctx, object.Size+maxToolBytes, func(input string, _ *servedStore, reading *readingInput) error {
		var err error
		peak, err = scanPeak(ctx, input, picture, object.Size, reading)
		return err
	})
	if err != nil {
		return media.Peak{}, err
	}
	return peak, nil
}

func scanPeak(ctx context.Context, input string, picture int, size int64, reading *readingInput) (media.Peak, error) {
	listing := &packetListing{picture: picture, size: size, streams: map[int]*listedStream{}}
	options := readingOptions(reading)
	// The run takes hours, and what it writes is more than a result may hold.
	options.Uncounted, options.Stdout = true, listing
	args := []string{"-v", "error", "-show_entries", "stream=index,time_base:stream_disposition=attached_pic:packet=stream_index,dts,size",
		"-of", "csv=p=1", input}
	res, err := mediatool.Run(ctx, "ffprobe", readingArgs(args), options)
	// A listing that cannot be counted ended the tool, and is why before how the
	// tool ended.
	if errors.Is(err, ErrNoPeak) {
		return media.Peak{}, err
	}
	if err := readingRun("ffprobe", res, err); err != nil {
		return media.Peak{}, err
	}
	return listing.peak()
}

// maxListedLine bounds a line of ffprobe's listing: the longest it writes is far
// under it, so a longer one is not the listing this counts.
const maxListedLine = 256

// A packetListing is the output of ffprobe's listing of a film's packets, taken
// as it is written: a "packet,<stream>,<dts>,<size>" line for each packet in the
// order the file holds them, and a "stream,<index>,<time base>,<attached>" line
// for each stream, after them. What it cannot count it does not skip, since a
// packet left out makes a peak less than it is: the film is not measured.
type packetListing struct {
	picture       int    // The index of the picture's stream.
	size          int64  // What the film holds, which its packets cannot hold more than.
	total         int64  // What its packets hold so far.
	partial       []byte // The start of the line the last write ended in.
	streams       map[int]*listedStream
	video, others []peakSample
}

type listedStream struct {
	packets bool
	// attached says the stream is a picture the file carries, such as a cover.
	// Its one packet has no decode time, and is no part of what plays.
	attached bool
	// timed says a packet has been given a decode time. ffprobe cannot work out
	// the decode time of a packet of a stream with B-frames until it has seen those
	// after it, so it gives none to the first packets, and to some where it learns
	// that the stream has more of them than it thought. Such a packet is counted as
	// decoded when the next of its stream that has a time is, and waiting holds its
	// bytes until then.
	timed    bool
	waiting  int64
	num, den int64 // The time base, 0 until the listing gives it.
}

func (l *packetListing) Write(data []byte) (int, error) {
	l.partial = append(l.partial, data...)
	start := 0
	for {
		end := bytes.IndexByte(l.partial[start:], '\n')
		if end < 0 {
			break
		}
		if err := l.take(string(l.partial[start : start+end])); err != nil {
			return 0, err
		}
		start += end + 1
	}
	l.partial = append(l.partial[:0], l.partial[start:]...)
	if len(l.partial) > maxListedLine {
		return 0, noPeak("the listing has a line too long to be one")
	}
	return len(data), nil
}

func (l *packetListing) take(line string) error {
	kind, rest, _ := strings.Cut(line, ",")
	fields := strings.Split(rest, ",")
	switch {
	case kind == "packet" && len(fields) == 3:
		return l.packet(fields[0], fields[1], fields[2])
	case kind == "stream" && len(fields) == 3:
		return l.base(fields[0], fields[1], fields[2])
	}
	return noPeak("the listing has a line that is neither a packet nor a stream")
}

func (l *packetListing) stream(index int) *listedStream {
	stream := l.streams[index]
	if stream == nil {
		stream = &listedStream{}
		l.streams[index] = stream
	}
	return stream
}

func (l *packetListing) packet(index, dts, size string) error {
	of, errOf := strconv.Atoi(index)
	payload, errSize := strconv.ParseInt(size, 10, 64)
	if errOf != nil || errSize != nil || of < 0 || payload < 0 {
		return noPeak("a packet has no stream or no size")
	}
	if l.total += payload; l.total > l.size {
		return noPeak("the packets hold more than the file does")
	}
	if len(l.video)+len(l.others) >= maxPeakSamples {
		return noPeak("the film has more packets than are counted")
	}
	stream := l.stream(of)
	stream.packets = true
	if dts == "N/A" {
		stream.waiting += payload
		return nil
	}
	at, err := strconv.ParseInt(dts, 10, 64)
	if err != nil {
		return noPeak("a packet has a decode time that is not a number")
	}
	sample := peakSample{at: at, size: payload + stream.waiting}
	stream.timed, stream.waiting = true, 0
	if of == l.picture {
		l.video = append(l.video, sample)
	} else {
		l.others = append(l.others, sample)
	}
	return nil
}

func (l *packetListing) base(index, timeBase, attached string) error {
	of, errOf := strconv.Atoi(index)
	num, den, cut := strings.Cut(timeBase, "/")
	n, errNum := strconv.ParseInt(num, 10, 64)
	d, errDen := strconv.ParseInt(den, 10, 64)
	if errOf != nil || of < 0 || !cut || errNum != nil || errDen != nil || n <= 0 || d <= 0 {
		return noPeak("a stream has no time base")
	}
	if attached != "0" && attached != "1" {
		return noPeak("a stream is not said to be a picture the file carries or not")
	}
	stream := l.stream(of)
	stream.num, stream.den, stream.attached = n, d, attached == "1"
	return nil
}

// peak is the peak of what the listing held, once ffprobe has ended.
func (l *packetListing) peak() (media.Peak, error) {
	if len(l.partial) > 0 {
		return media.Peak{}, noPeak("the listing ends in the middle of a line")
	}
	// Every stream that has packets must count its time in the same whole ticks
	// of a second, as the streams of a Matroska file do.
	var perSecond int64
	for _, stream := range l.streams {
		switch {
		case !stream.packets || stream.attached:
		case !stream.timed:
			return media.Peak{}, noPeak("no packet of a stream has a decode time")
		case stream.waiting > 0:
			// There is no packet after them to count them with.
			return media.Peak{}, noPeak("a stream ends in packets that have no decode time")
		case stream.num != 1 || (perSecond != 0 && stream.den != perSecond):
			return media.Peak{}, noPeak("the streams do not share one clock of whole ticks")
		default:
			perSecond = stream.den
		}
	}
	return peakOf(l.video, l.others, perSecond)
}
