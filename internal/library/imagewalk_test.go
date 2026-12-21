package library

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"jellyscale/internal/store"
)

// walkEvent is a packet of the fixture's subtitle track: its time on the file's
// clock and what it holds.
type walkEvent struct {
	ms      int
	payload []byte
}

// mkvSpec is the Matroska file walkFile builds: a video track (number 1, stream
// 0) and a PGS track (number 2, stream 1) whose events lie perCluster to a
// cluster, each after a block of the video, with Cues that name the subtitle
// track's blocks.
type mkvSpec struct {
	events     []walkEvent
	perCluster int
	zlib       bool
	videoBytes int  // The size of each video block.
	videoOnly  bool // The Cues name the video's blocks alone.
	noRelative bool // The Cues leave out where in a cluster a block lies.
	noCues     bool // The SeekHead names no Cues,
	chained    bool // names a SeekHead instead,
	dangling   bool // or names Cues beyond the file.
	encoding   []byte
	unknown    bool // The Segment's size is not declared.
	leading    bool // Each cluster opens with a CRC-32 and a Void, before its Timestamp.
	voids      int  // Each cluster has this many Voids of voidBytes more before its Timestamp.
	voidBytes  int
	stampBytes int // The bytes of each cluster's Timestamp, 4 if 0.
	scale      int // The nanoseconds of a step, if not the default's: an event's ms is then its steps.
}

// sparse is a video block too big for the reads that find a subtitle block to run
// into the reads of the next: a film's blocks of two tracks are never close.
const sparse = mkvMaxRangeGap + 2*mkvInitialBlockWindow

// walkLayout is a file, and where the subtitle block of each event is in it (the
// offset of its element) and the cluster that holds it.
type walkLayout struct {
	file     []byte
	blocks   []int
	clusters []int
}

// A SimpleBlock element is an ID of 1 byte, a size of 4, then the block: the
// track number (1 byte here), a time of 2 bytes and the flags.
const (
	blockTrackAt = 5
	blockTimeAt  = 6
	blockFlagsAt = 8
)

func walkFile(t *testing.T, spec mkvSpec) walkLayout {
	t.Helper()
	perCluster := max(spec.perCluster, 1)
	encodings := spec.encoding
	if spec.zlib {
		encodings = mkvEl(mkvEncodings, mkvEl(mkvEncoding, mkvEl(mkvCompression, mkvEl(mkvCompAlgo, []byte{mkvCompZlib}))))
	}
	tracks := mkvEl(mkvTracks,
		mkvEl(mkvTrackEntry, mkvEl(mkvTrackNumber, mkvUint4(1)), mkvEl(mkvTrackType, mkvUint4(1))),
		mkvEl(mkvTrackEntry, mkvEl(mkvTrackNumber, mkvUint4(2)), mkvEl(mkvTrackType, mkvUint4(17)),
			mkvEl(mkvTrackCodec, []byte("S_HDMV/PGS")), encodings))
	seek := func(id uint32, at int) []byte {
		return mkvEl(mkvSeek, mkvEl(mkvSeekID, mkvUint4(int(id))), mkvEl(mkvSeekPosition, mkvUint4(at)))
	}
	var info []byte
	if spec.scale != 0 {
		info = mkvEl(mkvInfo, mkvEl(mkvTimecodeUnit, mkvUint4(spec.scale)))
	}
	seekHead := func(infoAt, tracksAt, cuesAt int) []byte {
		entries := [][]byte{seek(mkvTracks, tracksAt)}
		if info != nil {
			entries = append(entries, seek(mkvInfo, infoAt))
		}
		switch {
		case spec.chained:
			entries = append(entries, seek(mkvSeekHead, cuesAt))
		case spec.dangling:
			entries = append(entries, seek(mkvCues, 1<<24))
		case !spec.noCues:
			entries = append(entries, seek(mkvCues, cuesAt))
		}
		return mkvEl(mkvSeekHead, entries...)
	}
	head := mkvEl(ebmlHeader, mkvEl(0x4282, []byte("matroska")))
	segmentHeader := 8 // The Segment's ID and size follow the EBML header.
	if spec.unknown {
		segmentHeader = 12
	}
	base := len(head) + segmentHeader // Where the Segment's data begins.
	infoAt := len(seekHead(0, 0, 0))
	tracksAt := infoAt + len(info)
	at := tracksAt + len(tracks) // Where the next cluster begins, in the Segment's data.
	var layout walkLayout
	var clusters, points []byte
	for first := 0; first < len(spec.events); first += perCluster {
		group := spec.events[first:min(first+perCluster, len(spec.events))]
		var body []byte
		if spec.leading {
			body = append(mkvEl(mkvCRC32, make([]byte, 4)), mkvEl(mkvVoid)...)
		}
		for range spec.voids {
			body = append(body, mkvEl(mkvVoid, make([]byte, spec.voidBytes))...)
		}
		body = append(body, mkvEl(mkvClusterTimestamp, mkvUint(uint64(group[0].ms), cmp.Or(spec.stampBytes, 4)))...)
		for _, event := range group {
			rel := int16(event.ms - group[0].ms)
			payload := event.payload
			if spec.zlib {
				payload = zlibCompress(t, payload)
			}
			body = append(body, mkvEl(mkvSimpleBlock, mkvBlockBytes(1, rel, make([]byte, spec.videoBytes)))...)
			relative := len(body)
			body = append(body, mkvEl(mkvSimpleBlock, mkvBlockBytes(2, rel, payload))...)

			number := 2
			if spec.videoOnly {
				number = 1
			}
			position := mkvEl(mkvCueTrack, mkvUint4(number))
			position = append(position, mkvEl(mkvCueCluster, mkvUint4(at))...)
			if !spec.noRelative {
				position = append(position, mkvEl(mkvCueRelative, mkvUint4(relative))...)
			}
			points = append(points, mkvEl(mkvCuePoint, mkvEl(mkvCueTime, mkvUint4(event.ms)), mkvEl(mkvCuePosition, position))...)
			layout.blocks = append(layout.blocks, base+at+8+relative)
			layout.clusters = append(layout.clusters, base+at)
		}
		cluster := mkvEl(mkvCluster, body)
		clusters = append(clusters, cluster...)
		at += len(cluster)
	}
	segment := bytes.Join([][]byte{seekHead(infoAt, tracksAt, at), info, tracks, clusters, mkvEl(mkvCues, points)}, nil)
	layout.file = append(head, mkvEl(mkvSegment, segment)...)
	if spec.unknown {
		// The size is one byte of marker and seven of ones.
		unknownSize := []byte{0x01, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}
		layout.file = append(append(head, mkvEl(mkvSegment)[:4]...), append(unknownSize, segment...)...)
	}
	return layout
}

func walkEvents(n int) []walkEvent {
	events := make([]walkEvent, n)
	for i := range events {
		events[i] = walkEvent{ms: 1000 + 700*i, payload: fmt.Appendf(nil, "display set %d of the track", i)}
	}
	return events
}

// walkTrack is the track a scan of the file stores, as the job reads it back.
func walkTrack(t *testing.T, file []byte) ImageTrack {
	t.Helper()
	st := &countingRangeStore{data: file, etag: "v1"}
	found, err := ReadImageCuesVersion(t.Context(), st, "film.mkv", int64(len(file)), "v1")
	if err != nil || found[1].Codec != "pgs" {
		t.Fatalf("reading the track: %v, %v", found, err)
	}
	return found[1]
}

// walkOf walks track over a store that holds file.
func walkOf(ctx context.Context, track ImageTrack, st store.Store, size int, visit func(ImagePacket) error) (WalkStats, error) {
	return track.WalkImagePackets(ctx, st, store.Object{Key: "film.mkv", Size: int64(size), ETag: "v1"}, visit)
}

func TestWalkImagePacketsReadsTheTrackInOrder(t *testing.T) {
	for _, zlibbed := range []bool{false, true} {
		t.Run(fmt.Sprintf("zlib=%v", zlibbed), func(t *testing.T) {
			events := walkEvents(10) // Two batches of four and one of two, in clusters of three.
			file := walkFile(t, mkvSpec{events: events, perCluster: 3, zlib: zlibbed, videoBytes: sparse}).file
			st := &countingRangeStore{data: file, etag: "v1"}
			var packets []ImagePacket
			stats, err := walkOf(t.Context(), walkTrack(t, file), st, len(file), func(packet ImagePacket) error {
				packets = append(packets, packet)
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(packets) != len(events) {
				t.Fatalf("walked %d packets, want %d", len(packets), len(events))
			}
			for i, packet := range packets {
				if packet.PtsMs != int64(events[i].ms) || !bytes.Equal(packet.Data, events[i].payload) {
					t.Errorf("packet %d = %d ms %q, want %d ms %q", i, packet.PtsMs, packet.Data, events[i].ms, events[i].payload)
				}
			}
			// The stats are what the store was asked for, which is not the film.
			if stats.Points != len(events) || stats.Reads != int(st.rangeCalls.Load()) || stats.Bytes != st.bytesRead.Load() {
				t.Errorf("stats = %+v, the store served %d reads of %d bytes", stats, st.rangeCalls.Load(), st.bytesRead.Load())
			}
			if stats.Bytes > int64(len(file))/4 {
				t.Errorf("read %d bytes of a file of %d: the walk is not by ranges", stats.Bytes, len(file))
			}
		})
	}
}

// ffmpeg writes a CRC-32 in front of the Timestamp of every cluster it muxes.
func TestWalkImagePacketsReadsClustersThatOpenWithACRC(t *testing.T) {
	events := walkEvents(10)
	file := walkFile(t, mkvSpec{events: events, perCluster: 3, leading: true, videoBytes: sparse}).file
	var got []int64
	_, err := walkOf(t.Context(), walkTrack(t, file), &countingRangeStore{data: file, etag: "v1"}, len(file), func(packet ImagePacket) error {
		got = append(got, packet.PtsMs)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for i, event := range events {
		if i >= len(got) || got[i] != int64(event.ms) {
			t.Fatalf("walked packets at %v ms, want those of %d events from %d ms", got, len(events), events[0].ms)
		}
	}
}

// walkAll walks the track of the file spec describes and gives the packets it
// handed on. Its stats must be what the store was asked for, whatever the file.
func walkAll(t *testing.T, spec mkvSpec) ([]ImagePacket, WalkStats, error) {
	t.Helper()
	file := walkFile(t, spec).file
	st := &countingRangeStore{data: file, etag: "v1"}
	var packets []ImagePacket
	stats, err := walkOf(t.Context(), walkTrack(t, file), st, len(file), func(packet ImagePacket) error {
		packets = append(packets, packet)
		return nil
	})
	if err == nil && (stats.Reads != int(st.rangeCalls.Load()) || stats.Bytes != st.bytesRead.Load()) {
		t.Errorf("stats = %+v, the store served %d reads of %d bytes", stats, st.rangeCalls.Load(), st.bytesRead.Load())
	}
	return packets, stats, err
}

// A Timestamp is an unsigned integer of up to 8 bytes, and a Void may stand
// before it, of any length: the walk reads what the file may hold. A Void is
// skipped, not read: it is longer than the reads of a cluster's header and its
// block run together across.
func TestWalkImagePacketsReadsWhatAClusterMayHold(t *testing.T) {
	const gap, huge = 2 * mkvMaxRangeGap, 1 << 20
	cases := []struct {
		name string
		spec mkvSpec
	}{
		{"a Timestamp of eight bytes", mkvSpec{stampBytes: 8}},
		{"a Void of a megabyte", mkvSpec{voids: 1, voidBytes: huge}},
		{"a CRC-32, a Void, and as many more as a walk reads on past", mkvSpec{leading: true, voids: maxClusterHops, voidBytes: gap}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.spec.events, tc.spec.perCluster = walkEvents(10), 3
			packets, stats, err := walkAll(t, tc.spec)
			if err != nil || len(packets) != len(tc.spec.events) {
				t.Fatalf("walk = %d packets, %v; want %d", len(packets), err, len(tc.spec.events))
			}
			for i, packet := range packets {
				if packet.PtsMs != int64(tc.spec.events[i].ms) {
					t.Errorf("packet %d at %d ms, want %d", i, packet.PtsMs, tc.spec.events[i].ms)
				}
			}
			if tc.spec.voidBytes == huge && stats.Bytes >= huge {
				t.Errorf("read %d bytes of a file whose Voids are %d each: the walk read through them", stats.Bytes, huge)
			}
		})
	}
}

// The bytes read of a cluster end where they end: inside a Void, or inside the
// header or the body of the Timestamp that follows it, and the walk reads on.
func TestWalkImagePacketsFindsATimestampWhereverTheReadEnds(t *testing.T) {
	for voidBytes := range 2 * walkHeaderLen {
		spec := mkvSpec{events: walkEvents(4), perCluster: 2, videoBytes: sparse, voids: 1, voidBytes: voidBytes}
		if packets, _, err := walkAll(t, spec); err != nil || len(packets) != len(spec.events) {
			t.Fatalf("walk of clusters with a Void of %d bytes before the Timestamp = %d packets, %v", voidBytes, len(packets), err)
		}
	}
}

// A walk reads on past a few of the Voids that stand before a Timestamp, and
// not past an unbounded run of them: each is a read of the store.
func TestWalkImagePacketsStopsReadingOnPastTooManyVoids(t *testing.T) {
	_, _, err := walkAll(t, mkvSpec{events: walkEvents(10), perCluster: 3, voids: maxClusterHops + 1, voidBytes: 2 * mkvMaxRangeGap})
	if !errors.Is(err, ErrDamagedTrack) || !strings.Contains(err.Error(), "does not begin with a Timestamp") {
		t.Errorf("walk of clusters with %d Voids before the Timestamp = %v, want ErrDamagedTrack", maxClusterHops+1, err)
	}
}

// The step of a file is a number of nanoseconds, and the time of a block is the
// steps it counts times that: a step a nanosecond over a millisecond is an hour
// and a few seconds late at the end of an hour, as the cue point says, and a step
// under 100 ns, which no tick of 100 ns holds, is no less exact.
func TestWalkImagePacketsCountsTimeInTheStepsOfTheFile(t *testing.T) {
	cases := []struct {
		name                     string
		scale                    int
		first, every, perCluster int // The events' times are in steps; a block's is within a cluster's by 16 bits of them.
	}{
		{"a step of a millisecond and a nanosecond", 1_000_001, 3_600_000, 700, 3},
		{"a step of 50 ns", 50, 40_000_000, 40_000_000, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := make([]walkEvent, 6)
			for i := range events {
				events[i] = walkEvent{ms: tc.first + tc.every*i, payload: fmt.Appendf(nil, "display set %d", i)}
			}
			packets, _, err := walkAll(t, mkvSpec{events: events, perCluster: tc.perCluster, scale: tc.scale})
			if err != nil || len(packets) != len(events) {
				t.Fatalf("walk = %d packets, %v; want %d", len(packets), err, len(events))
			}
			for i, packet := range packets {
				if want := ticksToMs(int64(events[i].ms) * int64(tc.scale) / 100); packet.PtsMs != want {
					t.Errorf("packet %d at %d ms, want %d", i, packet.PtsMs, want)
				}
			}
		})
	}
}

// A track that does not say how long its steps are cannot be timed, and is no
// better for another try: it is damaged, not one the walk cannot read yet.
func TestWalkImagePacketsRefusesATrackWithoutAStep(t *testing.T) {
	file := walkFile(t, mkvSpec{events: walkEvents(3)}).file
	track := walkTrack(t, file)
	track.Unit, track.Scale = 0, 0
	st := &countingRangeStore{data: file, etag: "v1"}
	_, err := walkOf(t.Context(), track, st, len(file), func(ImagePacket) error { return nil })
	if !errors.Is(err, ErrDamagedTrack) || errors.Is(err, ErrUnknownPicture) || st.rangeCalls.Load() != 0 {
		t.Errorf("walk = %v after %d reads, want ErrDamagedTrack before any", err, st.rangeCalls.Load())
	}
}

func TestWalkImagePacketsStopsWhereVisitDoes(t *testing.T) {
	file := walkFile(t, mkvSpec{events: walkEvents(10), perCluster: 3}).file
	stop := errors.New("the decoder refused")
	var seen int
	_, err := walkOf(t.Context(), walkTrack(t, file), &countingRangeStore{data: file, etag: "v1"}, len(file), func(ImagePacket) error {
		if seen++; seen == 6 {
			return stop
		}
		return nil
	})
	if !errors.Is(err, stop) || errors.Is(err, ErrDamagedTrack) || seen != 6 {
		t.Errorf("walk after %d packets = %v, want the decoder's error alone", seen, err)
	}
}

// A file that its own index does not describe is damaged, however it came to be.
func TestWalkImagePacketsRefusesWhatTheCuesDoNotDescribe(t *testing.T) {
	events := walkEvents(10)
	plain := walkFile(t, mkvSpec{events: events, perCluster: 3, videoBytes: 200})
	packed := walkFile(t, mkvSpec{events: events, perCluster: 3, zlib: true, videoBytes: 200})
	wide := walkFile(t, mkvSpec{events: events, perCluster: 3, stampBytes: 8, videoBytes: 200})
	huge := walkEvents(10)
	huge[6].payload = make([]byte, mkvMaxBlockBytes+(128<<10))
	big := walkFile(t, mkvSpec{events: huge, perCluster: 3})
	// The seventh packet is in the second batch, of the fifth to the eighth, and
	// in the third cluster: what is wrong with it is not found by the walk's start.
	const seventh = 6
	cases := []struct {
		name   string
		layout walkLayout
		damage func(file []byte, layout walkLayout)
		size   int    // Of the file the store holds; 0 for all of it.
		reason string // What the error says.
		also   error
	}{
		{name: "a file cut short", layout: plain, size: len(plain.file) - 40, reason: "the Segment declares"},
		{name: "a cluster that is not one", layout: plain, reason: "no cluster at", damage: func(file []byte, l walkLayout) {
			copy(file[l.clusters[seventh]:], []byte{0, 0, 0, 0})
		}},
		{name: "a cluster without a Timestamp", layout: plain, reason: "does not begin with a Timestamp", damage: func(file []byte, l walkLayout) {
			file[l.clusters[seventh]+8]++ // The ID of its first child, after the cluster's own ID and size.
		}},
		{name: "a Timestamp that no time is made of", layout: wide, reason: "does not begin with a Timestamp", damage: func(file []byte, l walkLayout) {
			file[l.clusters[seventh]+13] = 0x7F // The first of its 8 bytes, after the cluster's header and its own.
		}},
		{name: "a block of another track", layout: plain, reason: "is of track 3, not 2", damage: func(file []byte, l walkLayout) {
			file[l.blocks[seventh]+blockTrackAt] = 0x83
		}},
		{name: "a block of another track than the first", layout: plain, reason: "is of track 2, not 3", damage: func(file []byte, l walkLayout) {
			file[l.blocks[0]+blockTrackAt] = 0x83
		}},
		{name: "a laced block", layout: plain, reason: "laced or short block", damage: func(file []byte, l walkLayout) {
			file[l.blocks[seventh]+blockFlagsAt] = 0x02
		}},
		{name: "a block at another time", layout: plain, reason: "leads to a block at 5201 ms", damage: func(file []byte, l walkLayout) {
			file[l.blocks[seventh]+blockTimeAt+1]++
		}},
		{name: "a block that does not inflate", layout: packed, reason: "zlib", damage: func(file []byte, l walkLayout) {
			file[l.blocks[seventh]+blockFlagsAt+4] ^= 0xFF
		}},
		{name: "a block over the limit", layout: big, reason: "size limit", also: ErrBlockTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			file := bytes.Clone(tc.layout.file)
			if tc.damage != nil {
				tc.damage(file, tc.layout)
			}
			size := cmp.Or(tc.size, len(file))
			st := &countingRangeStore{data: file[:size], etag: "v1"}
			_, err := walkOf(t.Context(), walkTrack(t, tc.layout.file), st, size, func(ImagePacket) error { return nil })
			if !errors.Is(err, ErrDamagedTrack) || (tc.also != nil && !errors.Is(err, tc.also)) || !strings.Contains(err.Error(), tc.reason) {
				t.Errorf("walk = %v, want ErrDamagedTrack (and %v) saying %q", err, tc.also, tc.reason)
			}
		})
	}
}

// A time that does not fit in the clock is the file's fault, even when it wraps
// around to the time of the cue point.
func TestWalkImagePacketsRefusesATimeThatDoesNotFit(t *testing.T) {
	track := ImageTrack{Unit: 10_000}
	packet := ImagePacket{blockTrack: 2, clusterSteps: 1 << 60} // 2^60 steps of 10^4 ticks are 625 times 2^64.
	if err := track.checkPacket(packet, 0, 2); !errors.Is(err, ErrDamagedTrack) {
		t.Errorf("check of a packet at %d steps = %v, want ErrDamagedTrack", packet.clusterSteps, err)
	}
}

// Damage is what the file is; a store that fails is not.
func TestWalkImagePacketsDoesNotBlameTheFileForTheStore(t *testing.T) {
	file := walkFile(t, mkvSpec{events: walkEvents(10), perCluster: 3, videoBytes: sparse}).file
	track := walkTrack(t, file)
	for _, fault := range []error{store.ErrInterrupted, store.ErrChanged, context.Canceled} {
		st := &failingRangeStore{countingRangeStore: &countingRangeStore{data: file, etag: "v1"}, after: 3, err: fault}
		_, err := walkOf(t.Context(), track, st, len(file), func(ImagePacket) error { return nil })
		if !errors.Is(err, fault) || errors.Is(err, ErrDamagedTrack) {
			t.Errorf("walk over a store failing with %v = %v", fault, err)
		}
	}
}

type failingRangeStore struct {
	*countingRangeStore
	after int64 // Reads that succeed.
	err   error
}

func (f *failingRangeStore) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	if f.rangeCalls.Load() >= f.after {
		return nil, f.err
	}
	return f.countingRangeStore.ReadRange(ctx, key, from, length, version)
}

func TestWalkImagePacketsChecksTheSegmentAgainstTheFile(t *testing.T) {
	events := walkEvents(5)
	file := walkFile(t, mkvSpec{events: events, perCluster: 3}).file
	unknown := walkFile(t, mkvSpec{events: events, perCluster: 3, unknown: true}).file
	cases := []struct {
		name    string
		file    []byte // The file the store holds.
		track   []byte // The file the track was read from.
		damaged bool
	}{
		{"a Segment that fills the file", file, file, false},
		{"a byte after the Segment", append(bytes.Clone(file), 0), file, false},
		{"two bytes after the Segment", append(bytes.Clone(file), 0, 0), file, false},
		{"a Segment of unknown size", unknown, unknown, false},
		{"a byte missing", file[:len(file)-1], file, true},
		{"a file of a few bytes", file[:20], file, true},
		{"a file that is not Matroska", bytes.Repeat([]byte{0x47, 0x40, 0x11}, 100), file, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &countingRangeStore{data: tc.file, etag: "v1"}
			_, err := walkOf(t.Context(), walkTrack(t, tc.track), st, len(tc.file), func(ImagePacket) error { return nil })
			if damaged := errors.Is(err, ErrDamagedTrack); damaged != tc.damaged || (!tc.damaged && err != nil) {
				t.Errorf("walk = %v, want damage %v", err, tc.damaged)
			}
		})
	}
}

// A track whose points do not say where their blocks lie is one the walk cannot
// follow, not one that is damaged: its file may be fine.
func TestWalkImagePacketsNeedsToKnowWhereBlocksLie(t *testing.T) {
	file := walkFile(t, mkvSpec{events: walkEvents(3), noRelative: true}).file
	st := &countingRangeStore{data: file, etag: "v1"}
	_, err := walkOf(t.Context(), walkTrack(t, file), st, len(file), func(ImagePacket) error { return nil })
	if !errors.Is(err, ErrUnknownPicture) || errors.Is(err, ErrDamagedTrack) || st.rangeCalls.Load() != 0 {
		t.Errorf("walk = %v after %d reads, want ErrUnknownPicture before any", err, st.rangeCalls.Load())
	}
}

// The packets of a walk are read four points at a time, so that what a walk holds
// does not grow with the track.
func TestWalkImagePacketsReadsFourPointsAtATime(t *testing.T) {
	file := walkFile(t, mkvSpec{events: walkEvents(10), perCluster: 3, videoBytes: sparse}).file
	st := &countingRangeStore{data: file, etag: "v1"}
	var served []int64
	_, err := walkOf(t.Context(), walkTrack(t, file), st, len(file), func(ImagePacket) error {
		served = append(served, st.bytesRead.Load())
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for batch := 0; batch < 3; batch++ {
		first, last := batch*4, min(batch*4+3, len(served)-1)
		if served[first] != served[last] || (batch > 0 && served[first] <= served[first-1]) {
			t.Errorf("bytes read as the packets were handed on = %v: points %d to %d are not one batch", served, first, last)
		}
	}
}

func TestNoCuePointsCause(t *testing.T) {
	events := walkEvents(4)
	noCompression := mkvEl(mkvEncodings, mkvEl(mkvEncoding, mkvEl(mkvCompression, mkvEl(mkvCompAlgo, []byte{1}))))
	cases := []struct {
		name string
		spec mkvSpec
		want string
	}{
		{"points that can be read", mkvSpec{events: events}, ""},
		{"a SeekHead without Cues", mkvSpec{events: events, noCues: true}, causeNoCues},
		{"a SeekHead of a SeekHead", mkvSpec{events: events, chained: true}, causeChainedSeekHead},
		{"Cues beyond the file", mkvSpec{events: events, dangling: true}, causeDanglingSeekHead},
		{"Cues of the video", mkvSpec{events: events, videoOnly: true}, causeVideoOnlyCues},
		{"a track compressed some other way", mkvSpec{events: events, encoding: noCompression}, causeUnsupportedEncoding},
		{"points without positions", mkvSpec{events: events, noRelative: true}, causeNoRelativePositions},
		{"more points than are kept", mkvSpec{events: events}, causeOverLimit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.want == causeOverLimit {
				was := maxImageCuePoints
				maxImageCuePoints = len(events) - 1
				t.Cleanup(func() { maxImageCuePoints = was })
			}
			file := walkFile(t, tc.spec).file
			st := &countingRangeStore{data: file, etag: "v1"}
			got, err := NoCuePointsCause(t.Context(), st, store.Object{Key: "film.mkv", Size: int64(len(file)), ETag: "v1"}, 1)
			if err != nil || got != tc.want {
				t.Errorf("cause = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
	t.Run("a file that is not Matroska", func(t *testing.T) {
		file := bytes.Repeat([]byte{0x47, 0x40, 0x11}, 100)
		st := &countingRangeStore{data: file, etag: "v1"}
		got, err := NoCuePointsCause(t.Context(), st, store.Object{Key: "film.ts", Size: int64(len(file)), ETag: "v1"}, 1)
		if err != nil || got != causeNoCues {
			t.Errorf("cause = %q, %v; want %q", got, err, causeNoCues)
		}
	})
}
