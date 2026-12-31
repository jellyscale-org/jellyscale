package library

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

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
	perSecond, err := matroskaPerSecond(ctx, film)
	if err != nil {
		return media.Peak{}, err
	}
	var peak media.Peak
	// All of the film is read once, and what ffprobe asks of its ends first is
	// read again, within what a reading may be given beyond it.
	err = film.withInputUpTo(ctx, object.Size+maxToolBytes, func(input string, _ *servedStore, reading *readingInput) error {
		var err error
		peak, err = scanPeak(ctx, input, picture, object.Size, perSecond, reading)
		return err
	})
	if err != nil {
		return media.Peak{}, err
	}
	return peak, nil
}

// matroskaPerSecond reads a Matroska file's TimestampScale before streaming
// packets so the 4 s sliding window uses the file's real tick clock (not only
// 1 ms). Store faults are returned immediately; non-Matroska or headerless
// inputs fall back to assumedPerSecond and let ffprobe validate the clock.
func matroskaPerSecond(ctx context.Context, film *Film) (int64, error) {
	file := &indexFile{
		ctx:     ctx,
		store:   film.films,
		key:     film.object.Key,
		size:    film.object.Size,
		version: film.object.ETag,
		bounded: &film.index,
	}
	_, where, _, err := file.seekHead()
	if err != nil {
		if storeFault(err) {
			return 0, err
		}
		return assumedPerSecond, nil
	}
	unit := int64(1_000_000)
	if at, ok := where[mkvInfo]; ok {
		_, info, _, err := file.element(at, ebml)
		if err != nil {
			if storeFault(err) {
				return 0, err
			}
			return assumedPerSecond, nil
		}
		ebmlChildren(info, func(id uint32, value []byte) {
			if id == mkvTimecodeUnit {
				unit = int64(ebmlUint(value))
			}
		})
	}
	if unit <= 0 || 1_000_000_000%unit != 0 {
		return assumedPerSecond, nil
	}
	perSecond := int64(1_000_000_000) / unit
	if perSecond <= 0 || perSecond > maxPeakScale {
		return assumedPerSecond, nil
	}
	return perSecond, nil
}

func scanPeak(ctx context.Context, input string, picture int, size, perSecond int64, reading *readingInput) (media.Peak, error) {
	options := readingOptions(reading)
	// The run takes hours, and what it writes is more than a result may hold.
	options.Uncounted = true
	args := []string{"-v", "error", "-show_entries", "stream=index,time_base:stream_disposition=attached_pic:packet=stream_index,dts,size",
		"-of", "csv=p=1", input}
	return runScanPeak(ctx, readingArgs(args), options, picture, size, perSecond)
}

// ScanPeakReader counts the exact peak of a Matroska stream read sequentially
// from r (pipe:0), sharing a single store.Open with another consumer such as
// subtitle extraction. It uses the same packet listing and bounded sliding
// window as ScanPeak.
func ScanPeakReader(ctx context.Context, r io.Reader, picture int, size, perSecond int64, progress func() int64) (media.Peak, error) {
	options := mediatool.Options{
		Stdin:        r,
		WaitDelay:    time.Second,
		Background:   true,
		Stall:        readingStall,
		Progress:     progress,
		AddressSpace: readingAddressSpace,
		Uncounted:    true,
	}
	args := []string{
		"-threads", "1", "-max_streams", strconv.Itoa(maxTracks + 1),
		"-protocol_whitelist", "pipe", "-format_whitelist", "matroska",
		"-f", "matroska",
		"-v", "error", "-show_entries", "stream=index,time_base:stream_disposition=attached_pic:packet=stream_index,dts,size",
		"-of", "csv=p=1", "-i", "pipe:0",
	}
	return runScanPeak(ctx, args, options, picture, size, perSecond)
}

func runScanPeak(ctx context.Context, args []string, options mediatool.Options, picture int, size, perSecond int64) (media.Peak, error) {
	listing := newPacketListingPerSecond(picture, size, perSecond)
	options.Stdout = listing
	res, err := mediatool.Run(ctx, "ffprobe", args, options)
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

// MatroskaPerSecondFromHeader extracts a Matroska file's TimestampScale tick
// rate from the initial bytes of a sequential stream without extra storage
// reads. found reports whether Info (with TimestampScale or default 1 ms) was
// located before Cluster in header; when false, callers should treat a
// streaming clock-mismatch ErrNoPeak as retryable by standalone ScanPeak.
func MatroskaPerSecondFromHeader(header []byte) (perSecond int64, found bool) {
	id, off, size, ok := ebml(header)
	if !ok || id != ebmlHeader || size < 0 || off+size > int64(len(header)) {
		return assumedPerSecond, false
	}
	pos := off + size
	id, off, _, ok = ebml(header[pos:])
	if !ok || id != mkvSegment {
		return assumedPerSecond, false
	}
	pos += off
	unit := int64(1_000_000)
	infoSeen := false
	for pos < int64(len(header)) {
		id, off, size, ok = ebml(header[pos:])
		if !ok {
			break
		}
		if id == mkvCluster {
			break
		}
		if size < 0 || pos+off+size > int64(len(header)) {
			break
		}
		if id == mkvInfo {
			infoSeen = true
			ebmlChildren(header[pos+off:pos+off+size], func(cid uint32, value []byte) {
				if cid == mkvTimecodeUnit {
					unit = int64(ebmlUint(value))
				}
			})
			break
		}
		pos += off + size
	}
	if !infoSeen || unit <= 0 || 1_000_000_000%unit != 0 {
		return assumedPerSecond, false
	}
	perSecond = int64(1_000_000_000) / unit
	if perSecond <= 0 || perSecond > maxPeakScale {
		return assumedPerSecond, false
	}
	return perSecond, true
}

// maxListedLine bounds a line of ffprobe's listing: the longest it writes is far
// under it, so a longer one is not the listing this counts.
const maxListedLine = 256

const (
	// assumedPerSecond is Matroska's default TimestampScale (1 ms ticks), used
	// to bound the streaming 4 s sliding window before ffprobe prints stream
	// time bases at EOF. If EOF reports another clock and no packet was evicted,
	// peak() recomputes from the retained buffer.
	assumedPerSecond = 1000
	// streamHorizonSeconds is how far behind the furthest seen picture decode
	// time a packet may still arrive out of order while streaming. A 60 s margin
	// covers B-frame reordering and muxer interleaving across tracks in bounded
	// memory (about 3 MiB of slice capacity in a 2 h synthetic 1,300 pkt/s TrueHD listing).
	streamHorizonSeconds = 60
	// streamFlushStep bounds how often compactions run once the buffer is full.
	streamFlushStep = 10
	// streamFlushPackets is the buffer size above which old windows are scored
	// and evicted.
	streamFlushPackets = 1 << 16
)

func byPeakTime(a, b peakSample) int { return cmp.Compare(a.at, b.at) }

// slidingPeak tracks the heaviest rolling peakWindow seconds (in bytes) across
// a stream of packets using bounded memory once decode time advances past the
// window plus reorder margin.
type slidingPeak struct {
	pending      []peakSample
	perSecond    int64
	heaviest     int64 // Most bytes seen in any completed [t, t+4s) window.
	evicted      bool
	evictedUntil int64 // Any later packet with at < evictedUntil is past the scored horizon.
	hasFlush     bool
	lastFlush    int64
}

func newSlidingPeak(perSecond int64) slidingPeak {
	return slidingPeak{perSecond: perSecond}
}

func (w *slidingPeak) add(sample peakSample) error {
	if sample.at < -maxPeakTicks || sample.at > maxPeakTicks || sample.size < 0 {
		return noPeak("a packet has a time or size out of range")
	}
	if w.evicted && sample.at < w.evictedUntil {
		return noPeak("a packet arrived out of order past the streaming window")
	}
	if len(w.pending) >= maxPeakSamples {
		return noPeak("the film has more packets than are counted")
	}
	w.pending = append(w.pending, sample)
	return nil
}

// compact scores and evicts packets whose [t, t+4s) windows end at or before
// anchorAt - margin, guaranteeing all packets inside those windows have arrived
// within the reorder horizon.
func (w *slidingPeak) compact(anchorAt int64) error {
	if w.perSecond <= 0 || w.perSecond > maxPeakScale || len(w.pending) < streamFlushPackets {
		return nil
	}
	width := peakWindow * w.perSecond
	margin := streamHorizonSeconds * w.perSecond
	if anchorAt < -maxPeakTicks+width+margin {
		return nil
	}
	step := streamFlushStep * w.perSecond
	if w.hasFlush && anchorAt-w.lastFlush < step {
		return nil
	}
	cutoff := anchorAt - width - margin
	if w.evicted && cutoff < w.evictedUntil-width {
		return nil
	}
	slices.SortFunc(w.pending, byPeakTime)
	var held int64
	start, end := 0, 0
	for start < len(w.pending) && w.pending[start].at < cutoff {
		first := w.pending[start]
		for end < len(w.pending) && w.pending[end].at-first.at < width {
			if held > math.MaxInt64-w.pending[end].size {
				return noPeak("a packet has a time or size out of range")
			}
			held += w.pending[end].size
			end++
		}
		w.heaviest = max(w.heaviest, held)
		held -= first.size
		start++
	}
	w.lastFlush, w.hasFlush = anchorAt, true
	if start == 0 {
		return nil
	}
	remaining := copy(w.pending, w.pending[start:])
	w.pending = w.pending[:remaining]
	w.evicted = true
	w.evictedUntil = cutoff + width
	return nil
}

// finish returns the heaviest rolling window in bits per second on perSecond.
func (w *slidingPeak) finish(perSecond int64) (int64, error) {
	if perSecond != w.perSecond && w.evicted {
		return 0, noPeak("the film's clock does not match the streaming window")
	}
	slices.SortFunc(w.pending, byPeakTime)
	tailBps, err := peakBitrate(w.pending, perSecond)
	if err != nil {
		return 0, err
	}
	if w.heaviest > math.MaxInt64/peakBitsPerByte {
		return 0, noPeak("the bytes of a window do not fit in bits")
	}
	return max(w.heaviest*peakBitsPerByte, tailBps), nil
}

// A packetListing is the output of ffprobe's listing of a film's packets, taken
// as it is written: a "packet,<stream>,<dts>,<size>" line for each packet in the
// order the file holds them, and a "stream,<index>,<time base>,<attached>" line
// for each stream, after them. What it cannot count it does not skip, since a
// packet left out makes a peak less than it is: the film is not measured.
type packetListing struct {
	picture    int    // The index of the picture's stream.
	size       int64  // What the film holds, which its packets cannot hold more than.
	total      int64  // What its packets hold so far.
	partial    []byte // The start of the line the last write ended in.
	streams    map[int]*listedStream
	video, all slidingPeak
	hasAnchor  bool
	anchorAt   int64
}

func newPacketListing(picture int, size int64) *packetListing {
	return newPacketListingPerSecond(picture, size, assumedPerSecond)
}

func newPacketListingPerSecond(picture int, size, perSecond int64) *packetListing {
	if perSecond <= 0 || perSecond > maxPeakScale {
		perSecond = assumedPerSecond
	}
	return &packetListing{
		picture: picture,
		size:    size,
		streams: map[int]*listedStream{},
		video:   newSlidingPeak(perSecond),
		all:     newSlidingPeak(perSecond),
	}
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
	if err := l.all.add(sample); err != nil {
		return err
	}
	if of == l.picture {
		if err := l.video.add(sample); err != nil {
			return err
		}
		if !l.hasAnchor || at > l.anchorAt {
			l.anchorAt, l.hasAnchor = at, true
		}
		if err := l.video.compact(l.anchorAt); err != nil {
			return err
		}
		if err := l.all.compact(l.anchorAt); err != nil {
			return err
		}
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
		case !stream.packets:
		case stream.attached:
			// Cover art normally has dts=N/A and stays in stream.waiting. If a
			// carried picture ever emitted a timed packet it entered the
			// streaming window and cannot be subtracted safely.
			if stream.timed {
				return media.Peak{}, noPeak("a carried picture stream has timed packets")
			}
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
	videoBps, err := l.video.finish(perSecond)
	if err != nil {
		return media.Peak{}, err
	}
	if videoBps == 0 {
		return media.Peak{}, noPeak("the picture has no packets")
	}
	wholeBps, err := l.all.finish(perSecond)
	if err != nil {
		return media.Peak{}, err
	}
	return media.Peak{Bps: wholeBps, VideoBps: videoBps, Exact: true}, nil
}
