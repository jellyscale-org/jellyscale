package transcode

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	playback "jellyscale/internal/spec"
)

func testBox(kind string, body []byte) []byte {
	out := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], kind)
	copy(out[8:], body)
	return out
}

func testAudioInit(trackID, timescale, defDur, defSize, defFlags uint32) []byte {
	ftyp := testBox("ftyp", []byte("isom\x00\x00\x02\x00isom"))

	tkhd := make([]byte, 84)
	binary.BigEndian.PutUint32(tkhd[12:16], trackID)
	mdhd := make([]byte, 24)
	binary.BigEndian.PutUint32(mdhd[12:16], timescale)
	trak := testBox("trak", append(testBox("tkhd", tkhd), testBox("mdia", testBox("mdhd", mdhd))...))

	trex := make([]byte, 24)
	binary.BigEndian.PutUint32(trex[4:8], trackID)
	binary.BigEndian.PutUint32(trex[12:16], defDur)
	binary.BigEndian.PutUint32(trex[16:20], defSize)
	binary.BigEndian.PutUint32(trex[20:24], defFlags)
	mvex := testBox("mvex", testBox("trex", trex))

	moov := testBox("moov", append(trak, mvex...))
	return append(ftyp, moov...)
}

func testPerFrameFragment(seq, trackID uint32, dts uint64, dur, flags uint32, payload []byte, v1 bool) []byte {
	mfhd := make([]byte, 8)
	binary.BigEndian.PutUint32(mfhd[4:8], seq)

	tfhd := make([]byte, 12)
	binary.BigEndian.PutUint32(tfhd[0:4], 0x020008) // default-base-is-moof | default-sample-duration
	binary.BigEndian.PutUint32(tfhd[4:8], trackID)
	binary.BigEndian.PutUint32(tfhd[8:12], dur)

	var tfdt []byte
	if v1 {
		tfdt = make([]byte, 12)
		tfdt[0] = 1
		binary.BigEndian.PutUint64(tfdt[4:12], dts)
	} else {
		tfdt = make([]byte, 8)
		binary.BigEndian.PutUint32(tfdt[4:8], uint32(dts))
	}

	trun := make([]byte, 20)
	binary.BigEndian.PutUint32(trun[0:4], 0x000601) // data-offset | sample-size | sample-flags
	binary.BigEndian.PutUint32(trun[4:8], 1)
	binary.BigEndian.PutUint32(trun[8:12], 0)
	binary.BigEndian.PutUint32(trun[12:16], uint32(len(payload)))
	binary.BigEndian.PutUint32(trun[16:20], flags)

	traf := testBox("traf", slices.Concat(testBox("tfhd", tfhd), testBox("tfdt", tfdt), testBox("trun", trun)))
	moof := testBox("moof", append(testBox("mfhd", mfhd), traf...))
	mdat := testBox("mdat", payload)
	return append(moof, mdat...)
}

func countTopBoxes(data []byte, want string) int {
	count := 0
	for rest := data; ; {
		kind, _, after, ok := nextBox(rest)
		if !ok {
			return count
		}
		if kind == want {
			count++
		}
		rest = after
	}
}

func firstTFDT(t *testing.T, seg []byte) uint64 {
	t.Helper()
	moof := findBox(seg, "moof")
	traf := findBox(moof, "traf")
	tfdt := findBox(traf, "tfdt")
	if len(tfdt) < 8 {
		t.Fatal("missing tfdt")
	}
	if tfdt[0] == 1 {
		return binary.BigEndian.Uint64(tfdt[4:12])
	}
	return uint64(binary.BigEndian.Uint32(tfdt[4:8]))
}

func TestAudioCoalescerAlignsAndCoalescesPerFrameFragments(t *testing.T) {
	const (
		trackID    = 1
		timescale  = 48000
		frameDur   = 1024
		videoStart = 7.049
	)
	layout := playback.Layout{
		Starts: []int64{0, 4 * ticksPerSecond, 9 * ticksPerSecond},
		End:    12 * ticksPerSecond,
	}
	originDTS := uint64(tsOffset)*timescale + uint64(math.Round(videoStart*timescale))

	var stream bytes.Buffer
	stream.Write(testAudioInit(trackID, timescale, frameDur, 0, 0x02000000))

	// Include 1 priming frame before originDTS, then continuous frames for 12 seconds.
	totalFrames := int(math.Ceil(12.0*timescale/frameDur)) + 1
	rawFrame := bytes.Repeat([]byte{0xAB}, 340)
	for i := range totalFrames {
		dts := originDTS + uint64(i-1)*frameDur
		frag := testPerFrameFragment(uint32(i+1), trackID, dts, frameDur, 0x02000000, rawFrame, i%2 == 0)
		stream.Write(frag)
	}
	rawBytes := stream.Len()

	var gotInit []byte
	segs := map[int][]byte{}
	var lastProgress float64
	c := newAudioCoalescer(
		layout,
		videoStart,
		0,
		func(data []byte) error { gotInit = data; return nil },
		func(n int, data []byte) error { segs[n] = data; return nil },
		func(sec float64) { lastProgress = sec },
	)
	tail, err := c.run(&stream)
	if err != nil {
		t.Fatal(err)
	}
	if len(gotInit) == 0 {
		t.Fatal("init segment was not emitted")
	}
	// Completed segments (0..N-2) are flushed during run; final segment is returned as tail.
	if len(segs) != layout.Count()-1 {
		t.Fatalf("got %d flushed segments, want %d", len(segs), layout.Count()-1)
	}
	if tail == nil || tail.seg != layout.Count()-1 {
		t.Fatalf("tail = %+v, want segment %d", tail, layout.Count()-1)
	}
	segs[tail.seg] = tail.bytes()
	if lastProgress < 11.9 {
		t.Errorf("lastProgress = %.3f, want >= 11.9", lastProgress)
	}

	coalescedBytes := len(gotInit)
	for n := range layout.Count() {
		seg := segs[n]
		coalescedBytes += len(seg)
		if moofs, mdats := countTopBoxes(seg, "moof"), countTopBoxes(seg, "mdat"); moofs != 1 || mdats != 1 {
			t.Errorf("seg %d has %d moof and %d mdat, want 1 and 1", n, moofs, mdats)
		}
		moof := findBox(seg, "moof")
		mfhd := findBox(moof, "mfhd")
		if gotSeq := binary.BigEndian.Uint32(mfhd[4:8]); gotSeq != uint32(n+1) {
			t.Errorf("seg %d sequence number = %d, want %d", n, gotSeq, n+1)
		}
		if _, err := segmentTicks(gotInit, seg); err != nil {
			t.Errorf("segmentTicks(seg %d) failed: %v", n, err)
		}
		// Verify trun data_offset points to payload right after moof + 8-byte mdat header.
		trun := findBox(findBox(moof, "traf"), "trun")
		gotOff := int(binary.BigEndian.Uint32(trun[8:12]))
		wantOff := len(moof) + 8 + 8 // moof box total + mdat header
		if gotOff != wantOff {
			t.Errorf("seg %d trun data_offset = %d, want %d", n, gotOff, wantOff)
		}
		dts := firstTFDT(t, seg)
		if n == 0 {
			if dts != originDTS-frameDur {
				t.Errorf("seg 0 tfdt = %d, want priming frame %d", dts, originDTS-frameDur)
			}
			continue
		}
		startTicks, _ := layout.Segment(n)
		boundary := originDTS + uint64(math.Ceil(float64(startTicks)*timescale/ticksPerSecond-1e-6))
		if dts < boundary || dts >= boundary+frameDur {
			t.Errorf("seg %d tfdt %d outside [%d, %d)", n, dts, boundary, boundary+frameDur)
		}
	}
	if coalescedBytes >= rawBytes {
		t.Errorf("coalescing did not shrink output: coalesced=%d raw=%d", coalescedBytes, rawBytes)
	}
}

func TestAudioCoalescerRejectsMalformedStreams(t *testing.T) {
	layout := playback.EncodedLayout(8 * ticksPerSecond)
	cases := []struct {
		name string
		data []byte
	}{
		{"empty", nil},
		{"fragment before moov", testPerFrameFragment(1, 1, 100, 1024, 0, []byte{1}, true)},
		{"dangling moof", append(testAudioInit(1, 48000, 1024, 0, 0), testBox("moof", nil)...)},
		{"second moof before mdat", slices.Concat(testAudioInit(1, 48000, 1024, 0, 0), testBox("moof", nil), testBox("moof", nil))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newAudioCoalescer(layout, 0, 0, nil, nil, nil)
			if _, err := c.run(bytes.NewReader(tc.data)); err == nil {
				t.Fatal("expected error, got nil")
			}
		})
	}

	// Oversized trun sample_count (0xffffffff) must fail cleanly without panicking/OOM.
	tfhd := make([]byte, 12)
	binary.BigEndian.PutUint32(tfhd[0:4], 0x020008)
	binary.BigEndian.PutUint32(tfhd[4:8], 1)
	binary.BigEndian.PutUint32(tfhd[8:12], 1024)
	tfdt := make([]byte, 12)
	tfdt[0] = 1
	trun := make([]byte, 16)
	binary.BigEndian.PutUint32(trun[0:4], 0x000201) // data-offset | sample-size
	binary.BigEndian.PutUint32(trun[4:8], 0xffffffff)
	traf := testBox("traf", slices.Concat(testBox("tfhd", tfhd), testBox("tfdt", tfdt), testBox("trun", trun)))
	moof := testBox("moof", traf)
	mdat := testBox("mdat", []byte{1, 2, 3, 4})
	badCount := slices.Concat(testAudioInit(1, 48000, 1024, 0, 0), moof, mdat)
	c := newAudioCoalescer(layout, 0, 0, nil, nil, nil)
	if _, err := c.run(bytes.NewReader(badCount)); err == nil {
		t.Fatal("expected error for oversized trun sample_count, got nil")
	}

	// Short trun with data_offset flag (len == 8) must fail cleanly instead of underflowing uint64.
	shortTrun := make([]byte, 8)
	binary.BigEndian.PutUint32(shortTrun[0:4], 0x000201)
	binary.BigEndian.PutUint32(shortTrun[4:8], 0xffffffff)
	shortTraf := testBox("traf", slices.Concat(testBox("tfhd", tfhd), testBox("tfdt", tfdt), testBox("trun", shortTrun)))
	badShort := slices.Concat(testAudioInit(1, 48000, 1024, 0, 0), testBox("moof", shortTraf), mdat)
	c2 := newAudioCoalescer(layout, 0, 0, nil, nil, nil)
	if _, err := c2.run(bytes.NewReader(badShort)); err == nil {
		t.Fatal("expected error for short trun with data_offset flag, got nil")
	}
}

func TestAudioCommandArgs(t *testing.T) {
	layout := playback.EncodedLayout(24 * ticksPerSecond)
	spec := playback.Spec{
		Source:              "s1",
		ETag:                "e1",
		AudioIndex:          1,
		AudioBitrate:        128_000,
		AudioEncode:         "aac",
		AudioEncodeChannels: 2,
		AudioOnly:           true,
	}
	cmd, err := AudioCommand(context.Background(), "film.mkv", spec, layout, 7.049, 0)
	if err != nil {
		t.Fatal(err)
	}
	args := cmd.Args
	if slices.Contains(args, "-progress") {
		t.Errorf("AudioCommand must not pass -progress on pipe:1: %v", args)
	}
	if got := after(args, "-readrate", 0); got != audioReadRate {
		t.Errorf("-readrate = %q, want %q", got, audioReadRate)
	}
	if got := after(args, "-readrate_initial_burst", 0); got != audioReadRateInitialBurst {
		t.Errorf("-readrate_initial_burst = %q, want %q", got, audioReadRateInitialBurst)
	}
	if got := after(args, "-f", 0); got != "mp4" {
		t.Errorf("-f = %q, want mp4", got)
	}
	if got := after(args, "-movflags", 0); got != "+empty_moov+default_base_moof+frag_discont+frag_every_frame+delay_moov" {
		t.Errorf("-movflags = %q", got)
	}
	if af := after(args, "-af", 0); !strings.Contains(af, "first_pts=338352") || !strings.Contains(af, "apad=whole_dur=24.000000") {
		t.Errorf("-af = %q, want first_pts=338352 and apad=whole_dur=24.000000", af)
	}
	if args[len(args)-1] != "pipe:1" {
		t.Errorf("last arg = %q, want pipe:1", args[len(args)-1])
	}

	// Non-audio spec is refused.
	muxed := spec
	muxed.AudioOnly = false
	if _, err := AudioCommand(context.Background(), "film.mkv", muxed, layout, 0, 0); err == nil {
		t.Fatal("expected error for non-audio-only spec")
	}
}

func TestAudioClaimOrderingAndNetworkBound(t *testing.T) {
	muxed := capJob{ID: 1, Spec: "m", Cost: 1.4}
	audio := capJob{ID: 2, Spec: "a", Cost: 0.05, Audio: true}
	helper := capJob{ID: 3, Spec: "h", Cost: 1.4, Helper: true}
	prep := capJob{ID: 4, Spec: "p", Cost: 1.4, Helper: true, Prepare: true}

	if !claimsBefore(muxed, audio) {
		t.Error("muxed viewer job must claim before audio job")
	}
	if claimsBefore(audio, muxed) {
		t.Error("audio job must not claim before muxed viewer job")
	}
	if !claimsBefore(audio, helper) {
		t.Error("audio job must claim before helper job")
	}
	if !claimsBefore(helper, prep) {
		t.Error("helper job must claim before prepare job")
	}

	node := capNode{ID: "w1", Cores: 4, Start: 4, Memory: 4 * playback.GiB, Scratch: 4 * playback.GiB}
	running := make([]capJob, audioBound)
	for i := range running {
		running[i] = capJob{ID: int64(i + 1), Worker: "w1", Spec: "a", Cost: 0.05, Memory: playback.LightMemory, Scratch: playback.MiB, Audio: true}
	}
	l := newLedger([]capNode{node}, running, func(capJob) bool { return true })
	cand := capJob{ID: 99, Spec: "a2", Cost: 0.05, Memory: playback.LightMemory, Scratch: playback.MiB, Audio: true}
	if l.fits("w1", cand) {
		t.Fatalf("expected worker holding %d audio jobs to reject another", audioBound)
	}
	reason, text, _ := l.why(cand)
	if reason != playback.NoWorkerWithFreeCores || !strings.Contains(text, "audio jobs") {
		t.Fatalf("why() = (%q, %q), want NoWorkerWithFreeCores mentioning audio jobs", reason, text)
	}
	// Video jobs still fit when audio bound is saturated.
	if !l.fits("w1", capJob{ID: 100, Spec: "v", Cost: 1.4, Memory: 850 * playback.MiB, Scratch: 100 * playback.MiB}) {
		t.Fatal("saturated audio bound must not block a fitting video job")
	}
}

func TestAudioExcludedFromCapacityLearningAndStartHold(t *testing.T) {
	// A running or paused audio job must not void capacity learning for slow video beside it.
	now := time.Unix(1_700_000_000, 0)
	est := newCapacityEstimator(16, sourceAssumed, 10*time.Second, now)
	est.AllowDownTo(4)
	classEst := newCapacityEstimator(16, sourceAssumed, 10*time.Second, now)
	classEst.AllowDownTo(4)
	w := &Worker{
		ID:     "w1",
		Cores:  16,
		Kernel: &fakeKernel{cpus: 16, demand: 16},
		capacity: capacityLearning{
			estimator:  est,
			estimators: map[string]*capacityEstimator{"live-sdr-hd": classEst},
		},
	}
	videoSpec := playback.Spec{SourceCodec: "h264", Width: 1920, Height: 1080, SourceHeight: 1080}
	audioSpec := playback.Spec{Source: "s", ETag: "e", AudioIndex: 1, AudioBitrate: 128_000, AudioOnly: true}
	vp := w.track(claimed{ID: 1, Spec: videoSpec})
	ap := w.track(claimed{ID: 2, Spec: audioSpec})
	vp.firstAt = now.Add(-30 * time.Second)
	ap.firstAt = now.Add(-30 * time.Second)
	ap.pausedAt = now.Add(-5 * time.Second) // Paused audio job must not turn the sample into observePaused.
	for i := range samplesToLower {
		at := now.Add(time.Duration(i*3) * time.Second)
		vp.now = func() time.Time { return at }
		vp.began = at.Add(-10 * time.Second)
		vp.samples = []sample{{film: 0, active: 0}, {film: 6, active: 10}} // 0.6x speed
		ap.now = func() time.Time { return at }
		ap.began = at.Add(-10 * time.Second)
		ap.samples = []sample{{film: 0, active: 0}, {film: 20, active: 10}}
		s, ok := w.sample(at)
		if !ok {
			t.Fatalf("sample %d unexpectedly empty", i)
		}
		var sawAudio bool
		for _, j := range s.Jobs {
			if j.Audio {
				sawAudio = true
			}
		}
		if !sawAudio {
			t.Fatalf("sample %d did not mark audio job with Audio=true", i)
		}
		if void := w.capacity.estimator.Observe(s); void != "" {
			t.Fatalf("sample %d voided by running paused audio job: %q", i, void)
		}
		w.observeClass(s)
	}
	if est.Figure() >= 16 {
		t.Fatalf("slow video beside paused audio did not lower figure: got %v, want < 16", est.Figure())
	}
	if classEst.Figure() >= 16 {
		t.Fatalf("slow video beside paused audio did not lower class figure: got %v, want < 16", classEst.Figure())
	}

	// Running audio job must not make an unproven-start worker "loaded" for the 4.0-core hold.
	node := capNode{
		ID:      "w1",
		Cores:   16,
		Start:   16,
		Memory:  16 * playback.GiB,
		Scratch: 16 * playback.GiB,
		Classes: map[string]float64{unconfirmedKey: 4.0},
	}
	audio := capJob{ID: 1, Worker: "w1", Spec: "a", Cost: 0.05, Memory: playback.LightMemory, Scratch: playback.MiB, Audio: true}
	l := newLedger([]capNode{node}, []capJob{audio}, func(capJob) bool { return true })
	l.cautious = true
	for _, cost := range []float64{4.0, 4.2, 4.4} {
		video := capJob{ID: 2, Spec: "v", Cost: cost, Memory: playback.GiB, Scratch: playback.GiB}
		if !l.fits("w1", video) {
			t.Errorf("audio job triggered unproven-start hold for %.1f-core video job", cost)
		}
	}

	// Metrics label distinguishes audio from copy and reencode.
	if got := jobMetricKind(liveJob{audio: true}); got != "audio" {
		t.Errorf("jobMetricKind(audio) = %q, want audio", got)
	}
	if got := jobMetricKind(liveJob{copied: true}); got != "copy" {
		t.Errorf("jobMetricKind(copy) = %q, want copy", got)
	}
	if got := jobMetricKind(liveJob{}); got != "reencode" {
		t.Errorf("jobMetricKind(reencode) = %q, want reencode", got)
	}
}

func TestAudioRestartPlanFractionalVideoStart(t *testing.T) {
	// 1/24 s prints as 0.041667 in ffprobe (2000.016 samples at 48 kHz).
	const videoStart = 0.041667
	originSamples := int64(math.Round(videoStart * audioRate)) // 2000
	for _, tc := range []struct {
		name      string
		frame     int64
		seekShift int64
	}{
		{"aac", 1024, 0},
		{"ac3", 1536, 256},
		{"eac3", 1536, 256},
	} {
		for _, seg := range []int{1, 2, 5, 7} {
			cut := videoStart + float64(seg*playback.SegmentSeconds)
			_, _, first := audioRestartPlan(videoStart, videoStart, tc.frame, tc.seekShift, cut)
			// Find the exact first packet on the segment-0 grid whose pts >= boundary - seekShift.
			boundary := originSamples + int64(seg*playback.SegmentSeconds)*audioRate
			wantFirst := originSamples - tc.seekShift
			for wantFirst < boundary {
				wantFirst += tc.frame
			}
			if first != wantFirst {
				t.Errorf("%s seg=%d first=%d, want %d (diff=%d samples)", tc.name, seg, first, wantFirst, first-wantFirst)
			}
		}
	}
}
