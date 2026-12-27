//go:build integration

package library

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// listedPacket is a packet as ffprobe lists it: the stream it is of, the second
// it is decoded at, and its bytes.
type listedPacket struct {
	stream int
	at     *big.Rat
	size   int64
}

// listPackets asks ffprobe for every packet of a film and the index of its
// first picture stream. Times are rational seconds, so that nothing is rounded
// before it is compared. A cover the film carries is no packet of it.
func listPackets(t *testing.T, file string) (packets []listedPacket, picture int) {
	t.Helper()
	out, err := testenv.Command(t, "ffprobe", "-v", "error",
		"-show_entries", "stream=index,codec_type,time_base:stream_disposition=attached_pic:packet=stream_index,dts,size",
		"-of", "csv=p=1", file).Output()
	if err != nil {
		t.Fatal(err)
	}
	type base struct{ num, den int64 }
	type raw struct {
		stream int
		dts    int64
		known  bool
		size   int64
	}
	bases := map[int]base{}
	carried := map[int]bool{}
	var listed []raw
	picture = -1
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Split(line, ",")
		switch fields[0] {
		case "packet":
			stream, _ := strconv.Atoi(fields[1])
			dts, err := strconv.ParseInt(fields[2], 10, 64)
			size, _ := strconv.ParseInt(fields[3], 10, 64)
			listed = append(listed, raw{stream, dts, err == nil, size})
		case "stream":
			index, _ := strconv.Atoi(fields[1])
			num, den, _ := strings.Cut(fields[3], "/")
			n, _ := strconv.ParseInt(num, 10, 64)
			d, _ := strconv.ParseInt(den, 10, 64)
			bases[index] = base{n, d}
			carried[index] = fields[4] == "1"
			if fields[2] == "video" && !carried[index] && picture < 0 {
				picture = index
			}
		}
	}
	// Matroska gives a block no decode time: ffprobe works it out, and cannot for
	// the first packets of a stream with B-frames, nor where it finds the stream
	// has more of them than it thought. Such a packet is said to be decoded when
	// the next of its stream that has a time is.
	waiting := map[int]int64{}
	for _, p := range listed {
		if carried[p.stream] {
			continue
		}
		if !p.known {
			waiting[p.stream] += p.size
			continue
		}
		b := bases[p.stream]
		packets = append(packets, listedPacket{p.stream, new(big.Rat).SetFrac64(p.dts*b.num, b.den), p.size + waiting[p.stream]})
		waiting[p.stream] = 0
	}
	for stream, size := range waiting {
		if size > 0 {
			t.Fatalf("ffprobe gives no time for the last packets of stream %d of %s", stream, file)
		}
	}
	return packets, picture
}

// heaviestFourSeconds is the most bytes in any four seconds, as bits per
// second, worked the slow way: every time a packet is decoded at starts a
// window, and the window counts the packets from then to four seconds later,
// the later end not counted. It shares with the code under test only that
// definition.
func heaviestFourSeconds(packets []listedPacket, counted func(listedPacket) bool) int64 {
	var kept []listedPacket
	for _, p := range packets {
		if counted(p) {
			kept = append(kept, p)
		}
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].at.Cmp(kept[j].at) < 0 })
	before := make([]int64, len(kept)+1)
	for i, p := range kept {
		before[i+1] = before[i] + p.size
	}
	four := big.NewRat(4, 1)
	var heaviest int64
	for i, p := range kept {
		if i > 0 && kept[i-1].at.Cmp(p.at) == 0 {
			continue
		}
		end := new(big.Rat).Add(p.at, four)
		to := sort.Search(len(kept), func(j int) bool { return kept[j].at.Cmp(end) >= 0 })
		heaviest = max(heaviest, before[to]-before[i])
	}
	return heaviest * 2
}

// moovBytes is what the MP4's moov box takes, header and all, found by walking
// the file's boxes and not by reading the movie.
func moovBytes(t *testing.T, body []byte) int64 {
	t.Helper()
	for at := int64(0); at+8 <= int64(len(body)); {
		size := int64(binary.BigEndian.Uint32(body[at:]))
		if size == 1 {
			size = int64(binary.BigEndian.Uint64(body[at+8:]))
		} else if size == 0 {
			size = int64(len(body)) - at
		}
		if string(body[at+4:at+8]) == "moov" {
			return size
		}
		at += size
	}
	t.Fatal("no moov box in the file")
	return 0
}

// peakRead reads a film whole, as the reader does, and gives what it measured.
func peakRead(t *testing.T, extension string, body []byte) Probe {
	t.Helper()
	films, object := onDiskFilm(t, extension, body)
	probe, err := ReadFilm(context.Background(), films, object, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	return probe
}

// peakInputs make a film of three kinds of second: a picture that is light but
// for a keyframe now and then, and a sound that is silent but for two bursts.
// The bursts are what makes a window's place matter, so that a sound set a
// little off from the picture is told from one that is not.
func peakInputs(seconds int, delay string) []string {
	picture := []string{"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=" + strconv.Itoa(seconds)}
	sound := []string{"-f", "lavfi", "-i", "anoisesrc=color=white:seed=3:sample_rate=48000:amplitude=0.4:duration=" + strconv.Itoa(seconds)}
	if delay != "" {
		sound = slices.Concat([]string{"-itsoffset", delay}, sound)
	}
	return slices.Concat(picture, sound)
}

// The peak of an MP4 is what ffprobe's packets say, whatever the film's edit
// lists, the time scales of its tracks, or where its moov is.
func TestMP4PeakMatchesPackets(t *testing.T) {
	for _, c := range []struct {
		name  string
		delay string
		extra []string
	}{
		{"moov at the end", "", nil},
		{"moov in front", "", []string{"-movflags", "+faststart"}},
		{"sound after the picture", "1.5", nil},
		{"sound three seconds late", "3", []string{"-movflags", "+faststart"}},
		{"no edit list", "1.5", []string{"-use_editlist", "0"}},
		{"video second", "1.5", []string{"-map", "1:a", "-map", "0:v"}},
		{"ac3 sound", "", []string{"-c:a", "ac3"}},
		{"picture decoded before it is shown", "", []string{"-x264-params", "bframes=4:scenecut=0", "-movflags", "+negative_cts_offsets", "-c:a", "flac"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			args := slices.Concat(peakInputs(40, c.delay), peakEncoding, c.extra)
			matchesPackets(t, describedFilm(t, ".mp4", args...))
		})
	}
}

// peakEncoding makes the sound burst twice, and the picture show B-frames.
var peakEncoding = []string{"-af", "volume='if(between(t,12,16)+between(t,30,31),1,0)':eval=frame",
	"-c:v", "libx264", "-preset", "veryfast", "-x264-params", "bframes=2:scenecut=0",
	"-force_key_frames", capturedKeyframes, "-c:a", "aac"}

// matchesPackets fails the test unless the peak read of an MP4 is what the
// packets ffprobe lists say.
func matchesPackets(t *testing.T, body []byte) {
	t.Helper()
	packets, picture := listPackets(t, writtenFile(t, "film.mp4", body))
	probe := peakRead(t, ".mp4", body)

	want := media.Peak{
		Bps:       heaviestFourSeconds(packets, func(listedPacket) bool { return true }),
		VideoBps:  heaviestFourSeconds(packets, func(p listedPacket) bool { return p.stream == picture }),
		InitBytes: moovBytes(t, body),
		Exact:     true,
	}
	if probe.Peak != want {
		t.Errorf("peak %+v, ffprobe's packets say %+v", probe.Peak, want)
	}
	if probe.Peak.Bps <= probe.Peak.VideoBps {
		t.Errorf("the whole film's peak %d is not over the picture's %d: the sound is not counted", probe.Peak.Bps, probe.Peak.VideoBps)
	}
}

// A track that names the text of the film's chapters is read for them, and is
// no packet of the film: ffprobe lists none. Its text is heavy where the
// sound is, so that counting it would be told.
func TestMP4PeakLeavesOutTheTrackOfTheChapters(t *testing.T) {
	titles := writtenFile(t, "chapters.srt", []byte("1\n00:00:00,000 --> 00:00:13,000\nOpening\n\n"+
		"2\n00:00:13,000 --> 00:00:40,000\n"+strings.Repeat("Middle Part ", 50)+"\n"))
	args := slices.Concat(peakInputs(40, ""), []string{"-i", titles, "-map", "0:v", "-map", "1:a", "-map", "2:s", "-c:s", "mov_text"}, peakEncoding)
	matchesPackets(t, pointVideoAtTextTrack(t, describedFilm(t, ".mp4", args...)))
}

// A film cut into fragments has no sample tables to count packets in: it has no
// peak, and is read all the same.
func TestMP4PeakOfAFragmentedFilmIsNothing(t *testing.T) {
	args := slices.Concat(peakInputs(10, ""),
		[]string{"-c:v", "libx264", "-preset", "veryfast", "-force_key_frames", capturedKeyframes, "-c:a", "aac",
			"-movflags", "+frag_keyframe+delay_moov"})
	probe := peakRead(t, ".mp4", describedFilm(t, ".mp4", args...))
	if probe.Peak != (media.Peak{}) {
		t.Errorf("peak %+v, want none: a fragmented film is not measured", probe.Peak)
	}
	if probe.Picture == nil || probe.Keyframes == nil || len(probe.Keyframes) != 0 {
		t.Errorf("picture %v and keyframes %v, want a picture read and an index found empty", probe.Picture, probe.Keyframes)
	}
}

// matroskaInitBytes adds up what a Matroska film needs read before its first
// frame plays: the EBML header, and the segment's Info, Tracks and Cues, found
// by walking the file's elements and not by reading the index.
func matroskaInitBytes(t *testing.T, body []byte) int64 {
	t.Helper()
	// An element id keeps its length marker; a size does not.
	header := func(at int) (id uint32, whole, size int64) {
		idLen := 1
		for mask := byte(0x80); body[at]&mask == 0; mask >>= 1 {
			idLen++
		}
		for _, b := range body[at : at+idLen] {
			id = id<<8 | uint32(b)
		}
		sizeLen := 1
		for mask := byte(0x80); body[at+idLen]&mask == 0; mask >>= 1 {
			sizeLen++
		}
		size = int64(body[at+idLen] & (0xff >> sizeLen))
		for _, b := range body[at+idLen+1 : at+idLen+sizeLen] {
			size = size<<8 | int64(b)
		}
		return id, int64(idLen + sizeLen), size
	}
	var total int64
	for at := 0; at < len(body); {
		id, head, size := header(at)
		switch id {
		case 0x1A45DFA3: // the EBML header
			total += head + size
			at += int(head + size)
		case 0x18538067: // the segment, whose children are walked
			at += int(head)
			for at < len(body) {
				id, head, size := header(at)
				switch id {
				case 0x1549A966, 0x1654AE6B, 0x1C53BB6B: // Info, Tracks, Cues
					total += head + size
				}
				at += int(head + size)
			}
		default:
			t.Fatalf("unexpected element %x at %d", id, at)
		}
	}
	return total
}

type peakCase struct {
	name  string
	delay string
	extra []string
}

// matroskaPeakCases are films that lay their packets out differently: where the
// cues are, how late the sound is, which track comes first, how the sound is
// coded.
var matroskaPeakCases = []peakCase{
	{"cues at the end", "", nil},
	{"cues in front", "", []string{"-cues_to_front", "1"}},
	{"sound after the picture", "1.5", nil},
	{"video second", "1.5", []string{"-map", "1:a", "-map", "0:v"}},
	{"ac3 sound", "", []string{"-c:a", "ac3"}},
}

func matroskaPeakFilm(t *testing.T, c peakCase) []byte {
	t.Helper()
	args := slices.Concat(peakInputs(90, c.delay),
		[]string{"-af", "volume='if(between(t,12,16)+between(t,50,51),1,0)':eval=frame",
			"-c:v", "libx264", "-preset", "veryfast", "-x264-params", "bframes=2:scenecut=0",
			"-force_key_frames", capturedKeyframes, "-c:a", "aac"},
		c.extra)
	return describedFilm(t, ".mkv", args...)
}

// soundFirstFilm has a sound that begins before its picture and is at its
// heaviest there, noise for six seconds and silence after, and a black picture
// with B-frames that starts at six seconds: the film's heaviest four seconds
// lie in front of the first keyframe its Cues name, and ffprobe cannot say when
// one of the picture's first packets is decoded until it has seen those after it.
func soundFirstFilm(t *testing.T) []byte {
	t.Helper()
	return describedFilm(t, ".mkv",
		"-itsoffset", "6", "-f", "lavfi", "-i", "color=c=black:size=160x90:rate=24:duration=60",
		"-f", "lavfi", "-i", "anoisesrc=color=white:seed=3:sample_rate=48000:amplitude=0.9:duration=60",
		"-af", "volume='if(between(t,0,6),1,0)':eval=frame",
		"-c:v", "libx264", "-preset", "veryfast", "-x264-params", "bframes=2:scenecut=0",
		"-force_key_frames", "6,9,13,19,24,32,37,45,50,58", "-c:a", "flac")
}

// coverFilm carries a cover, which ffprobe lists as a picture of its own, on a
// clock of its own, with a packet that has no time.
func coverFilm(t *testing.T) []byte {
	t.Helper()
	cover := writtenFile(t, "cover.png", describedFilm(t, ".png", "-f", "lavfi", "-i", "color=c=red:size=64x96", "-frames:v", "1"))
	return matroskaPeakFilm(t, peakCase{extra: []string{"-attach", cover, "-metadata:s:t:0", "mimetype=image/png"}})
}

type matroskaFilm struct {
	name string
	made func(*testing.T) []byte
}

// matroskaFilms are the films a Matroska peak is tried on.
func matroskaFilms() []matroskaFilm {
	films := []matroskaFilm{{"sound before the picture", soundFirstFilm}, {"a cover the film carries", coverFilm}}
	for _, c := range matroskaPeakCases {
		films = append(films, matroskaFilm{c.name, func(t *testing.T) []byte { return matroskaPeakFilm(t, c) }})
	}
	return films
}

// A Matroska film's peak read with its index is a bound: never under what the
// packets say, never over what the file holds in four seconds, and said not to
// be exact. The bound is not tight (it counts whole stretches between cues, and
// the stretches next to them), which is what the background scan is for.
func TestMatroskaPeakIsABoundOnThePackets(t *testing.T) {
	for _, film := range matroskaFilms() {
		t.Run(film.name, func(t *testing.T) {
			body := film.made(t)
			packets, picture := listPackets(t, writtenFile(t, "film.mkv", body))
			probe := peakRead(t, ".mkv", body)

			truth := heaviestFourSeconds(packets, func(listedPacket) bool { return true })
			truthVideo := heaviestFourSeconds(packets, func(p listedPacket) bool { return p.stream == picture })
			peak := probe.Peak
			t.Logf("bound %d bit/s over %d, picture %d over %d", peak.Bps, truth, peak.VideoBps, truthVideo)
			if peak.Bps < truth || peak.VideoBps < truthVideo {
				t.Errorf("bound %+v is under the packets' %d and the picture's %d", peak, truth, truthVideo)
			}
			if limit := int64(len(body)) * 2; peak.Bps > limit || peak.VideoBps > limit {
				t.Errorf("bound %+v is over the %d bit/s a file of %d bytes holds in four seconds", peak, limit, len(body))
			}
			if peak.Exact {
				t.Errorf("the peak %+v is said to be exact: a Cue bound is not", peak)
			}
			if want := matroskaInitBytes(t, body); peak.InitBytes != want {
				t.Errorf("init bytes %d, the file's header, Info, Tracks and Cues are %d", peak.InitBytes, want)
			}
		})
	}
}

// The scan counts what ffprobe lists of the packets, and gives what they say to
// the byte: exact, and never over the bound the index gave.
func TestMatroskaScanIsThePeakOfThePackets(t *testing.T) {
	for _, film := range matroskaFilms() {
		t.Run(film.name, func(t *testing.T) {
			body := film.made(t)
			packets, picture := listPackets(t, writtenFile(t, "film.mkv", body))
			films, object := onDiskFilm(t, ".mkv", body)
			probe, err := quietRead(films, object)
			if err != nil {
				t.Fatal(err)
			}
			scanned, err := ScanPeak(context.Background(), films, object, probe.Picture.Index)
			if err != nil {
				t.Fatal(err)
			}
			want := media.Peak{
				Bps:      heaviestFourSeconds(packets, func(listedPacket) bool { return true }),
				VideoBps: heaviestFourSeconds(packets, func(p listedPacket) bool { return p.stream == picture }),
				Exact:    true,
			}
			if scanned != want {
				t.Errorf("scan %+v, ffprobe's packets say %+v", scanned, want)
			}
			if scanned.Bps > probe.Peak.Bps || scanned.VideoBps > probe.Peak.VideoBps {
				t.Errorf("scan %+v is over the bound %+v the index gave", scanned, probe.Peak)
			}
			t.Logf("bound %d, scan %d bit/s; picture %d, scan %d", probe.Peak.Bps, scanned.Bps, probe.Peak.VideoBps, scanned.VideoBps)
		})
	}
}

// A Matroska film with a non-1 ms TimestampScale (here 100 us = 1/10000 ticks/s)
// has its clock parsed before streaming and matches ffprobe's exact packets.
func TestMatroskaScanCountsNonMillisecondTimestampScale(t *testing.T) {
	body := slices.Clone(matroskaPeakFilm(t, matroskaPeakCases[0]))
	// Patch the EBML TimestampScale element (2A D7 B1, size 83, value 0F 42 40 = 1,000,000 ns)
	// to 01 86 A0 = 100,000 ns (10,000 ticks/s).
	needle := []byte{0x2A, 0xD7, 0xB1, 0x83, 0x0F, 0x42, 0x40}
	pos := bytes.Index(body, needle)
	if pos < 0 {
		t.Fatal("TimestampScale element (1,000,000 ns) not found in synthetic MKV")
	}
	copy(body[pos+4:pos+7], []byte{0x01, 0x86, 0xA0})
	packets, picture := listPackets(t, writtenFile(t, "fast.mkv", body))
	films, object := onDiskFilm(t, ".mkv", body)
	perSecond, err := matroskaPerSecond(context.Background(), Open(films, object))
	if err != nil || perSecond != 10_000 {
		t.Fatalf("matroskaPerSecond = %d, %v; want 10000", perSecond, err)
	}
	scanned, err := ScanPeak(context.Background(), films, object, picture)
	if err != nil {
		t.Fatalf("ScanPeak on 100us TimestampScale MKV: %v", err)
	}
	want := media.Peak{
		Bps:      heaviestFourSeconds(packets, func(listedPacket) bool { return true }),
		VideoBps: heaviestFourSeconds(packets, func(p listedPacket) bool { return p.stream == picture }),
		Exact:    true,
	}
	if scanned != want {
		t.Errorf("scan %+v != packets %+v", scanned, want)
	}
}

// A scan reads a film from its store once, and no more than a little again.
func TestAScanReadsAFilmOnce(t *testing.T) {
	films, object := onDiskFilm(t, ".mkv", matroskaPeakFilm(t, matroskaPeakCases[0]))
	var read atomic.Int64
	if _, err := ScanPeak(context.Background(), countedStore{films, &read}, object, 0); err != nil {
		t.Fatal(err)
	}
	if got := read.Load(); got < object.Size || got > object.Size+object.Size/4 {
		t.Errorf("%d bytes read of a film of %d; want the film once", got, object.Size)
	}
}

// pausingStore holds the first read of a film until the test lets it go.
type pausingStore struct {
	store.Store
	reached chan struct{} // Closed when a read is held.
	release chan struct{}
	once    sync.Once
}

type pausingBody struct {
	io.ReadCloser
	films *pausingStore
}

func (body pausingBody) Read(into []byte) (int, error) {
	read, err := body.ReadCloser.Read(into)
	body.films.once.Do(func() { close(body.films.reached) })
	<-body.films.release
	return read, err
}

func (films *pausingStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	body, object, err := films.Store.Open(ctx, key, from, version)
	if err != nil {
		return nil, object, err
	}
	return pausingBody{body, films}, object, nil
}

// A scan runs for as long as the film takes to read, beside everything else the
// worker does: it is no extraction the worker is making, which would hold its
// transcodes from being timed for as long as it has films to scan.
func TestAScanIsNotAnExtractionTheWorkerIsMaking(t *testing.T) {
	films, object := onDiskFilm(t, ".mkv", matroskaPeakFilm(t, matroskaPeakCases[0]))
	paused := &pausingStore{Store: films, reached: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(paused.release) })
	t.Cleanup(release)
	done := make(chan error, 1)
	go func() {
		_, err := ScanPeak(context.Background(), paused, object, 0)
		done <- err
	}()
	select {
	case <-paused.reached:
	case err := <-done:
		t.Fatalf("the scan ended before it read the film: %v", err)
	}
	extracting := mediatool.Extracting(0)
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if extracting {
		t.Error("the worker is making an extraction while a film is scanned")
	}
}

// Whichever request the store gives up on, a scan gives the store's refusal and
// never the peak of the part of the film it was given.
func TestAStoreThatRefusesAnyRequestNeverGivesAPartScan(t *testing.T) {
	films, object := shortFilm(t, "film.mkv")
	whole, err := ScanPeak(context.Background(), films, object, 0)
	if err != nil || !whole.Measured() {
		t.Fatalf("the film scans as %+v: %v", whole, err)
	}
	for allowed := int64(0); ; allowed++ {
		refusing := &refusingStore{Store: films, allowed: allowed}
		peak, err := ScanPeak(context.Background(), refusing, object, 0)
		if refusing.asked.Load() <= allowed {
			if err != nil || peak != whole {
				t.Errorf("nothing refused, and the scan gave %+v: %v; want %+v", peak, err, whole)
			}
			break
		}
		if !errors.Is(err, store.ErrRefused) || peak != (media.Peak{}) {
			t.Errorf("refused after %d requests, the scan gave %+v: %v; want the refusal", allowed, peak, err)
		}
	}
}
