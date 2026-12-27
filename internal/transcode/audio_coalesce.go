package transcode

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"

	playback "jellyscale/internal/spec"
)

// audioSample is one decoded-order audio access unit extracted from a
// per-frame fMP4 fragment emitted by ffmpeg.
type audioSample struct {
	dts      uint64
	duration uint32
	flags    uint32
	data     []byte
}

// audioTrackDefaults holds the track metadata learned from the fMP4 moov box.
type audioTrackDefaults struct {
	trackID               uint32
	timescale             uint32
	defaultSampleDuration uint32
	defaultSampleSize     uint32
	defaultSampleFlags    uint32
}

// audioCoalescer consumes a stream of per-frame fMP4 fragments produced by
// ffmpeg with +empty_moov+default_base_moof+frag_discont+frag_every_frame+delay_moov
// and coalesces them into one moof/mdat pair per segment aligned to the shared
// video Layout boundaries.
type audioCoalescer struct {
	layout     playback.Layout
	videoStart float64
	startSeg   int

	onInit     func(data []byte) error
	onSegment  func(n int, data []byte) error
	onProgress func(filmSeconds float64)

	ftyp      []byte
	initDone  bool
	defaults  audioTrackDefaults
	originDTS int64

	currentSeg int
	buf        []audioSample
}

func newAudioCoalescer(layout playback.Layout, videoStart float64, startSeg int, onInit func([]byte) error, onSegment func(int, []byte) error, onProgress func(float64)) *audioCoalescer {
	return &audioCoalescer{
		layout:     layout,
		videoStart: videoStart,
		startSeg:   startSeg,
		currentSeg: startSeg,
		onInit:     onInit,
		onSegment:  onSegment,
		onProgress: onProgress,
	}
}

// audioTail holds the final in-progress segment buffered when the fragment
// stream reaches EOF. Callers must persist it only after confirming ffmpeg
// exited cleanly with no source read error.
type audioTail struct {
	seg     int
	trackID uint32
	samples []audioSample
}

func (t *audioTail) bytes() []byte {
	return buildCoalescedSegment(t.trackID, uint32(t.seg+1), t.samples)
}

// coalesceAudioDir coalesces completed segments into dir as init.mp4 and
// <n>.m4s files written atomically via rename. The final in-progress segment
// is returned as tail rather than written so a crashed ffmpeg never leaves a
// truncated segment on disk.
func coalesceAudioDir(r io.Reader, dir string, layout playback.Layout, videoStart float64, startSeg int, onProgress func(float64)) (*audioTail, error) {
	writeAtomic := func(name string, data []byte) error {
		tmp := name + ".tmp"
		if err := os.WriteFile(tmp, data, 0o644); err != nil {
			return err
		}
		return os.Rename(tmp, name)
	}
	c := newAudioCoalescer(
		layout,
		videoStart,
		startSeg,
		func(data []byte) error {
			return writeAtomic(filepath.Join(dir, "init.mp4"), data)
		},
		func(n int, data []byte) error {
			return writeAtomic(filepath.Join(dir, strconv.Itoa(n)+".m4s"), data)
		},
		onProgress,
	)
	return c.run(r)
}

func (c *audioCoalescer) boundaryDTS(seg int) int64 {
	ticks, _ := c.layout.Segment(seg)
	return c.originDTS + int64(math.Ceil(float64(ticks)*float64(c.defaults.timescale)/float64(ticksPerSecond)-1e-6))
}

func (c *audioCoalescer) run(r io.Reader) (*audioTail, error) {
	var pendingMoof []byte
	for {
		boxType, raw, err := readBox(r)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("reading audio fragment stream: %w", err)
		}
		switch boxType {
		case "ftyp":
			if !c.initDone {
				c.ftyp = append([]byte(nil), raw...)
			}
		case "moov":
			if c.initDone {
				continue
			}
			defaults, err := parseAudioMoov(raw[8:])
			if err != nil {
				return nil, fmt.Errorf("parsing audio init segment: %w", err)
			}
			c.defaults = defaults
			c.originDTS = int64(tsOffset)*int64(defaults.timescale) + int64(math.Round(c.videoStart*float64(defaults.timescale)))
			init := make([]byte, 0, len(c.ftyp)+len(raw))
			init = append(init, c.ftyp...)
			init = append(init, raw...)
			c.ftyp = nil
			c.initDone = true
			if c.onInit != nil {
				if err := c.onInit(init); err != nil {
					return nil, err
				}
			}
		case "moof":
			if !c.initDone {
				return nil, errors.New("audio fragment arrived before moov init segment")
			}
			if pendingMoof != nil {
				return nil, errors.New("audio fragment moof arrived before previous mdat")
			}
			pendingMoof = raw[8:]
		case "mdat":
			if pendingMoof == nil {
				continue
			}
			payload := mdatPayload(raw)
			samples, err := parseFragmentSamples(pendingMoof, payload, c.defaults)
			pendingMoof = nil
			if err != nil {
				return nil, fmt.Errorf("parsing audio fragment: %w", err)
			}
			for _, s := range samples {
				if err := c.pushSample(s); err != nil {
					return nil, err
				}
			}
		default:
			// Ignore container metadata boxes such as free, skip, styp, or sidx.
		}
	}
	if pendingMoof != nil {
		return nil, errors.New("audio fragment stream ended with moof missing mdat")
	}
	if !c.initDone {
		return nil, errors.New("audio stream ended without init segment")
	}
	if len(c.buf) > 0 && c.currentSeg < c.layout.Count() {
		tail := &audioTail{
			seg:     c.currentSeg,
			trackID: c.defaults.trackID,
			samples: c.buf,
		}
		c.buf = nil
		return tail, nil
	}
	return nil, nil
}

func (c *audioCoalescer) pushSample(s audioSample) error {
	for c.currentSeg+1 < c.layout.Count() && int64(s.dts) >= c.boundaryDTS(c.currentSeg+1) {
		if len(c.buf) > 0 {
			if err := c.flush(c.currentSeg); err != nil {
				return err
			}
		}
		c.currentSeg++
	}
	c.buf = append(c.buf, s)
	if c.onProgress != nil && c.defaults.timescale > 0 {
		filmSec := float64(int64(s.dts)+int64(s.duration)-c.originDTS) / float64(c.defaults.timescale)
		if filmSec >= 0 {
			c.onProgress(filmSec)
		}
	}
	return nil
}

func (c *audioCoalescer) flush(seg int) error {
	data := buildCoalescedSegment(c.defaults.trackID, uint32(seg+1), c.buf)
	c.buf = c.buf[:0]
	if seg < c.startSeg || c.onSegment == nil {
		return nil
	}
	return c.onSegment(seg, data)
}

func readBox(r io.Reader) (kind string, raw []byte, err error) {
	var header [8]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return "", nil, err
	}
	size := uint64(binary.BigEndian.Uint32(header[0:4]))
	kind = string(header[4:8])
	headerLen := uint64(8)
	if size == 1 {
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return "", nil, err
		}
		size = binary.BigEndian.Uint64(ext[:])
		headerLen = 16
	}
	if size < headerLen {
		return "", nil, fmt.Errorf("invalid %q box size %d", kind, size)
	}
	const maxBoxBytes = 64 << 20
	if size > maxBoxBytes {
		return "", nil, fmt.Errorf("%q box size %d exceeds limit", kind, size)
	}
	raw = make([]byte, size)
	copy(raw[0:8], header[:])
	if headerLen == 16 {
		binary.BigEndian.PutUint64(raw[8:16], size)
	}
	if _, err := io.ReadFull(r, raw[headerLen:]); err != nil {
		return "", nil, err
	}
	return kind, raw, nil
}

func mdatPayload(raw []byte) []byte {
	if len(raw) >= 16 && binary.BigEndian.Uint32(raw[0:4]) == 1 {
		return raw[16:]
	}
	if len(raw) >= 8 {
		return raw[8:]
	}
	return nil
}

func parseAudioMoov(body []byte) (audioTrackDefaults, error) {
	var out audioTrackDefaults
	trak := findBox(body, "trak")
	if len(trak) == 0 {
		return out, errors.New("moov has no trak box")
	}
	if tkhd := findBox(trak, "tkhd"); len(tkhd) >= 16 {
		at := 12
		if tkhd[0] == 1 && len(tkhd) >= 24 {
			at = 20
		}
		out.trackID = binary.BigEndian.Uint32(tkhd[at:])
	}
	mdhd := findBox(findBox(trak, "mdia"), "mdhd")
	if len(mdhd) < 20 {
		return out, errors.New("moov has no valid mdhd box")
	}
	at := 12
	if mdhd[0] == 1 {
		if len(mdhd) < 28 {
			return out, errors.New("moov has truncated mdhd v1 box")
		}
		at = 20
	}
	out.timescale = binary.BigEndian.Uint32(mdhd[at:])
	if out.timescale == 0 {
		return out, errors.New("audio timescale is zero")
	}
	if out.trackID == 0 {
		out.trackID = 1
	}
	if mvex := findBox(body, "mvex"); len(mvex) > 0 {
		for rest := mvex; ; {
			kind, boxBody, after, ok := nextBox(rest)
			if !ok {
				break
			}
			rest = after
			if kind != "trex" || len(boxBody) < 24 {
				continue
			}
			tid := binary.BigEndian.Uint32(boxBody[4:8])
			if tid == out.trackID || out.defaultSampleDuration == 0 && out.defaultSampleSize == 0 {
				out.defaultSampleDuration = binary.BigEndian.Uint32(boxBody[12:16])
				out.defaultSampleSize = binary.BigEndian.Uint32(boxBody[16:20])
				out.defaultSampleFlags = binary.BigEndian.Uint32(boxBody[20:24])
				if tid == out.trackID {
					break
				}
			}
		}
	}
	return out, nil
}

func parseFragmentSamples(moofBody, mdatBody []byte, defaults audioTrackDefaults) ([]audioSample, error) {
	traf := findBox(moofBody, "traf")
	if len(traf) == 0 {
		return nil, errors.New("moof has no traf box")
	}
	defDur := defaults.defaultSampleDuration
	defSize := defaults.defaultSampleSize
	defFlags := defaults.defaultSampleFlags
	if tfhd := findBox(traf, "tfhd"); len(tfhd) >= 8 {
		flags := binary.BigEndian.Uint32(tfhd[0:4]) & 0x00ffffff
		off := 8
		if flags&0x000001 != 0 {
			off += 8
		}
		if flags&0x000002 != 0 {
			off += 4
		}
		if flags&0x000008 != 0 {
			if len(tfhd) < off+4 {
				return nil, errors.New("truncated tfhd default_sample_duration")
			}
			defDur = binary.BigEndian.Uint32(tfhd[off:])
			off += 4
		}
		if flags&0x000010 != 0 {
			if len(tfhd) < off+4 {
				return nil, errors.New("truncated tfhd default_sample_size")
			}
			defSize = binary.BigEndian.Uint32(tfhd[off:])
			off += 4
		}
		if flags&0x000020 != 0 {
			if len(tfhd) < off+4 {
				return nil, errors.New("truncated tfhd default_sample_flags")
			}
			defFlags = binary.BigEndian.Uint32(tfhd[off:])
		}
	}
	tfdt := findBox(traf, "tfdt")
	if len(tfdt) < 8 {
		return nil, errors.New("traf has no tfdt box")
	}
	var baseDTS uint64
	if tfdt[0] == 1 {
		if len(tfdt) < 12 {
			return nil, errors.New("truncated tfdt v1 box")
		}
		baseDTS = binary.BigEndian.Uint64(tfdt[4:12])
	} else {
		baseDTS = uint64(binary.BigEndian.Uint32(tfdt[4:8]))
	}
	trun := findBox(traf, "trun")
	if len(trun) < 8 {
		return nil, errors.New("traf has no trun box")
	}
	flags := binary.BigEndian.Uint32(trun[0:4]) & 0x00ffffff
	rawCount := binary.BigEndian.Uint32(trun[4:8])
	off := 8
	if flags&0x000001 != 0 {
		off += 4
	}
	hasFirstFlags := flags&0x000004 != 0
	var firstFlags uint32
	if hasFirstFlags {
		if len(trun) < off+4 {
			return nil, errors.New("truncated trun first_sample_flags")
		}
		firstFlags = binary.BigEndian.Uint32(trun[off:])
		off += 4
	}
	hasDur := flags&0x000100 != 0
	hasSize := flags&0x000200 != 0
	hasFlags := flags&0x000400 != 0
	hasCTO := flags&0x000800 != 0
	perSample := 0
	if hasDur {
		perSample += 4
	}
	if hasSize {
		perSample += 4
	}
	if hasFlags {
		perSample += 4
	}
	if hasCTO {
		perSample += 4
	}
	if off > len(trun) {
		return nil, fmt.Errorf("trun box truncated at offset %d (len %d)", off, len(trun))
	}
	if perSample > 0 {
		maxCount := uint64(len(trun)-off) / uint64(perSample)
		if uint64(rawCount) > maxCount {
			return nil, fmt.Errorf("trun sample_count %d exceeds remaining box bytes %d", rawCount, len(trun)-off)
		}
	} else {
		const maxImplicitSamples = 1 << 20
		if uint64(rawCount) > maxImplicitSamples || (defSize > 0 && uint64(rawCount)*uint64(defSize) > uint64(len(mdatBody))) {
			return nil, fmt.Errorf("trun sample_count %d exceeds mdat bounds (%d bytes)", rawCount, len(mdatBody))
		}
	}
	count := int(rawCount)
	samples := make([]audioSample, 0, count)
	dts := baseDTS
	dataOff := 0
	for i := range count {
		dur, size, sflags := defDur, defSize, defFlags
		if hasFirstFlags && i == 0 {
			sflags = firstFlags
		}
		if hasDur {
			if len(trun) < off+4 {
				return nil, errors.New("truncated trun sample_duration")
			}
			dur = binary.BigEndian.Uint32(trun[off:])
			off += 4
		}
		if hasSize {
			if len(trun) < off+4 {
				return nil, errors.New("truncated trun sample_size")
			}
			size = binary.BigEndian.Uint32(trun[off:])
			off += 4
		}
		if hasFlags {
			if len(trun) < off+4 {
				return nil, errors.New("truncated trun sample_flags")
			}
			sflags = binary.BigEndian.Uint32(trun[off:])
			off += 4
		}
		if hasCTO {
			if len(trun) < off+4 {
				return nil, errors.New("truncated trun sample_composition_time_offset")
			}
			off += 4
		}
		if dataOff+int(size) > len(mdatBody) {
			return nil, fmt.Errorf("sample %d extends past mdat (%d + %d > %d)", i, dataOff, size, len(mdatBody))
		}
		payload := make([]byte, size)
		copy(payload, mdatBody[dataOff:dataOff+int(size)])
		dataOff += int(size)
		samples = append(samples, audioSample{
			dts:      dts,
			duration: dur,
			flags:    sflags,
			data:     payload,
		})
		dts += uint64(dur)
	}
	return samples, nil
}

// buildCoalescedSegment packs samples into one moof/mdat pair using
// default-base-is-moof and tfdt version 1.
func buildCoalescedSegment(trackID, seqNum uint32, samples []audioSample) []byte {
	uniformDur := true
	uniformFlags := true
	firstDur := samples[0].duration
	firstFlags := samples[0].flags
	payloadLen := 0
	for _, s := range samples {
		if s.duration != firstDur {
			uniformDur = false
		}
		if s.flags != firstFlags {
			uniformFlags = false
		}
		payloadLen += len(s.data)
	}

	const (
		mfhdSize = 16
		tfdtSize = 20 // version 1 with 64-bit baseMediaDecodeTime
	)
	tfhdFlags := uint32(0x020000) // default-base-is-moof
	tfhdSize := 16
	if uniformDur {
		tfhdFlags |= 0x000008 // default-sample-duration-present
		tfhdSize += 4
	}
	if uniformFlags {
		tfhdFlags |= 0x000020 // default-sample-flags-present
		tfhdSize += 4
	}

	trunFlags := uint32(0x000001 | 0x000200) // data-offset-present | sample-size-present
	perSample := 4
	if !uniformDur {
		trunFlags |= 0x000100 // sample-duration-present
		perSample += 4
	}
	if !uniformFlags {
		trunFlags |= 0x000400 // sample-flags-present
		perSample += 4
	}
	trunSize := 20 + len(samples)*perSample
	trafSize := 8 + tfhdSize + tfdtSize + trunSize
	moofSize := 8 + mfhdSize + trafSize
	mdatSize := 8 + payloadLen
	dataOffset := int32(moofSize + 8)

	out := make([]byte, moofSize+mdatSize)
	pos := 0
	putBox := func(size int, kind string) {
		binary.BigEndian.PutUint32(out[pos:], uint32(size))
		copy(out[pos+4:], kind)
		pos += 8
	}

	// moof
	putBox(moofSize, "moof")
	// mfhd
	putBox(mfhdSize, "mfhd")
	binary.BigEndian.PutUint32(out[pos:], 0)
	binary.BigEndian.PutUint32(out[pos+4:], seqNum)
	pos += 8
	// traf
	putBox(trafSize, "traf")
	// tfhd
	putBox(tfhdSize, "tfhd")
	binary.BigEndian.PutUint32(out[pos:], tfhdFlags)
	binary.BigEndian.PutUint32(out[pos+4:], trackID)
	pos += 8
	if uniformDur {
		binary.BigEndian.PutUint32(out[pos:], firstDur)
		pos += 4
	}
	if uniformFlags {
		binary.BigEndian.PutUint32(out[pos:], firstFlags)
		pos += 4
	}
	// tfdt v1
	putBox(tfdtSize, "tfdt")
	out[pos] = 1
	binary.BigEndian.PutUint64(out[pos+4:], samples[0].dts)
	pos += 12
	// trun
	putBox(trunSize, "trun")
	binary.BigEndian.PutUint32(out[pos:], trunFlags)
	binary.BigEndian.PutUint32(out[pos+4:], uint32(len(samples)))
	binary.BigEndian.PutUint32(out[pos+8:], uint32(dataOffset))
	pos += 12
	for _, s := range samples {
		if !uniformDur {
			binary.BigEndian.PutUint32(out[pos:], s.duration)
			pos += 4
		}
		binary.BigEndian.PutUint32(out[pos:], uint32(len(s.data)))
		pos += 4
		if !uniformFlags {
			binary.BigEndian.PutUint32(out[pos:], s.flags)
			pos += 4
		}
	}
	// mdat
	putBox(mdatSize, "mdat")
	for _, s := range samples {
		copy(out[pos:], s.data)
		pos += len(s.data)
	}
	return out
}
