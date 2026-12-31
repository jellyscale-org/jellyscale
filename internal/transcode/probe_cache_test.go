package transcode

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
)

func TestProbeCacheHitInvalidationAndLRU(t *testing.T) {
	c := &probeCache{maxSize: 2}
	k1 := probeKey{source: "src-1", etag: "etag-a", confined: true}
	k1NewETag := probeKey{source: "src-1", etag: "etag-b", confined: true}
	k1Unconfined := probeKey{source: "src-1", etag: "etag-a", confined: false}
	k2 := probeKey{source: "src-2", etag: "etag-a", confined: true}
	k3 := probeKey{source: "src-3", etag: "etag-a", confined: true}

	// Empty keys never cache.
	emptyCalls := 0
	for range 2 {
		_, _, err := c.timing(probeKey{source: "src-1"}, func() (float64, float64, error) {
			emptyCalls++
			return 1, 1.0 / 24, nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if emptyCalls != 2 {
		t.Fatalf("empty etag calls = %d, want 2", emptyCalls)
	}

	// Errors are never cached.
	errBoom := errors.New("boom")
	if _, _, err := c.timing(k1, func() (float64, float64, error) { return 0, 0, errBoom }); !errors.Is(err, errBoom) {
		t.Fatalf("timing err = %v, want %v", err, errBoom)
	}

	// Timing hit on same key.
	timingCalls := 0
	for range 3 {
		base, fd, err := c.timing(k1, func() (float64, float64, error) {
			timingCalls++
			return 1.5, 1.0 / 24, nil
		})
		if err != nil || base != 1.5 || fd != 1.0/24 {
			t.Fatalf("timing got (%v, %v, %v)", base, fd, err)
		}
	}
	if timingCalls != 1 {
		t.Fatalf("timing calls = %d, want 1", timingCalls)
	}

	// Changed etag or confined flag misses and never returns stale data.
	base, fd, err := c.timing(k1NewETag, func() (float64, float64, error) {
		return 2.0, 1.0 / 30, nil
	})
	if err != nil || base != 2.0 || fd != 1.0/30 {
		t.Fatalf("new etag timing got (%v, %v, %v)", base, fd, err)
	}
	if base, fd, err = c.timing(k1Unconfined, func() (float64, float64, error) {
		return 3.0, 1.0 / 25, nil
	}); err != nil || base != 3.0 || fd != 1.0/25 {
		t.Fatalf("unconfined timing got (%v, %v, %v)", base, fd, err)
	}

	// Start and audioGrid hits and keying.
	startCalls := 0
	for range 2 {
		first, anyPkt, err := c.start(k1, func() (float64, bool, error) {
			startCalls++
			return 0.04, true, nil
		})
		if err != nil || first != 0.04 || !anyPkt {
			t.Fatalf("start got (%v, %v, %v)", first, anyPkt, err)
		}
	}
	if startCalls != 1 {
		t.Fatalf("start calls = %d, want 1", startCalls)
	}
	gk1 := audioGridKey{index: 1, codec: "aac", channels: 2, bitrate: 128_000}
	gk2 := audioGridKey{index: 1, codec: "aac", channels: 2, bitrate: 192_000}
	gridCalls := 0
	for range 2 {
		g, err := c.audioGrid(k1, gk1, func() (int64, error) { gridCalls++; return 1024, nil })
		if err != nil || g != 1024 {
			t.Fatalf("audioGrid got (%v, %v)", g, err)
		}
	}
	if gridCalls != 1 {
		t.Fatalf("audioGrid calls = %d, want 1", gridCalls)
	}
	if g, err := c.audioGrid(k1, gk2, func() (int64, error) { return 2048, nil }); err != nil || g != 2048 {
		t.Fatalf("audioGrid different bitrate got (%v, %v)", g, err)
	}

	// Bounded LRU eviction (maxSize=2): reset and verify k2 is evicted, k1 kept.
	c = &probeCache{maxSize: 2}
	_, _, _ = c.timing(k1, func() (float64, float64, error) { return 1, 1, nil })
	_, _, _ = c.timing(k2, func() (float64, float64, error) { return 2, 2, nil })
	// Touch k1 so k2 becomes least-recently used.
	_, _, _ = c.timing(k1, func() (float64, float64, error) { t.Fatal("k1 should have hit"); return 0, 0, nil })
	_, _, _ = c.timing(k3, func() (float64, float64, error) { return 3, 3, nil })
	if len(c.entries) != 2 {
		t.Fatalf("cache len = %d, want 2", len(c.entries))
	}
	_, _, _ = c.timing(k1, func() (float64, float64, error) { t.Fatal("k1 should remain cached"); return 0, 0, nil })
	reloaded := false
	_, _, _ = c.timing(k2, func() (float64, float64, error) { reloaded = true; return 20, 20, nil })
	if !reloaded {
		t.Fatal("expected k2 to be evicted and reloaded")
	}
}

func TestProbeCacheConcurrentRace(t *testing.T) {
	c := &probeCache{maxSize: 8}
	var wg sync.WaitGroup
	var loads atomic.Int64
	for g := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 50 {
				key := probeKey{source: fmt.Sprintf("src-%d", (g+i)%12), etag: fmt.Sprintf("etag-%d", i%3), confined: true}
				_, _, err := c.timing(key, func() (float64, float64, error) {
					loads.Add(1)
					return float64(i), 1.0 / 24, nil
				})
				if err != nil {
					t.Error(err)
				}
				_, _, err = c.start(key, func() (float64, bool, error) {
					loads.Add(1)
					return 0.0, false, nil
				})
				if err != nil {
					t.Error(err)
				}
				_, err = c.audioGrid(key, audioGridKey{index: 1, codec: "aac", channels: 2, bitrate: 128_000}, func() (int64, error) {
					loads.Add(1)
					return 0, nil
				})
				if err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if loads.Load() == 0 {
		t.Fatal("expected at least one cache load")
	}
}

func TestCommandWithCacheSkipsRedundantProbes(t *testing.T) {
	log := probes{start: "0.000000", fps: "24/1", first: "16.000000", later: "16.041667", grid: "0"}.shim(t)
	spec := playback.Spec{
		Item: "item-1", Source: "src-1", ETag: "etag-1",
		Width: 1280, Height: 720, VideoBitrate: 4_000_000, Level: 41,
		AudioIndex: 1, AudioBitrate: 128_000,
	}
	cache := &probeCache{}
	dir := t.TempDir()

	// Chunk restart at segment 4: cold cache runs all probes.
	k1 := probeKey{source: "src-1", etag: "etag-1", confined: true}
	if _, err := commandWithCache(context.Background(), "/media/film.mkv", spec, 4, dir, "", nil, x264, gpuDecode{}, cache, k1); err != nil {
		t.Fatal(err)
	}
	first := asked(t, log)
	if !slices.Contains(first, "ffprobe timing") || !slices.Contains(first, "ffprobe start") || !slices.Contains(first, "ffmpeg grid") {
		t.Fatalf("cold restart probes = %v, want timing, start, frame, and grid", first)
	}

	// Chunk restart at segment 4 (or later) with same (source, etag): only per-seek frame probe runs.
	if _, err := commandWithCache(context.Background(), "/media/film.mkv", spec, 4, dir, "", nil, x264, gpuDecode{}, cache, k1); err != nil {
		t.Fatal(err)
	}
	second := asked(t, log)[len(first):]
	if len(second) != 1 || second[0] == "ffprobe timing" || second[0] == "ffprobe start" || second[0] == "ffmpeg grid" {
		t.Fatalf("warm restart probes = %v, want only per-seek ffprobe frame", second)
	}

	// Changed etag: cache misses and re-runs timing, start, frame, and grid.
	k2 := probeKey{source: "src-1", etag: "etag-2", confined: true}
	if _, err := commandWithCache(context.Background(), "/media/film.mkv", spec, 4, dir, "", nil, x264, gpuDecode{}, cache, k2); err != nil {
		t.Fatal(err)
	}
	third := asked(t, log)[len(first)+len(second):]
	if !slices.Contains(third, "ffprobe timing") || !slices.Contains(third, "ffprobe start") || !slices.Contains(third, "ffmpeg grid") {
		t.Fatalf("new etag restart probes = %v, want timing, start, frame, and grid", third)
	}
}

func TestCommandWithSourceSkipsPersistedTimingAndStartProbes(t *testing.T) {
	log := probes{start: "0.000000", fps: "24/1", first: "16.000000", later: "16.041667", grid: "0"}.shim(t)
	spec := playback.Spec{
		Item: "item-1", Source: "src-1", ETag: "etag-1",
		Width: 1280, Height: 720, VideoBitrate: 4_000_000, Level: 41,
		AudioIndex: 1, AudioBitrate: 128_000,
	}
	dir := t.TempDir()
	zero := int64(0)
	src := &media.Source{
		ID:         "src-1",
		ETag:       "etag-1",
		Container:  "mkv",
		StartTicks: &zero,
		Streams: []media.MediaStream{
			{Type: "Video", Index: 0, RFrameRate: "24/1", StartTicks: &zero},
			{Type: "Audio", Index: 1, SampleRate: 48000, StartTicks: &zero},
		},
	}

	// Cold probeCache with full persisted source facts: neither timing nor start runs ffprobe.
	if _, err := commandWithSource(context.Background(), "/media/film.mkv", spec, 4, dir, "", nil, x264, gpuDecode{}, &probeCache{}, probeKey{source: "src-1", etag: "etag-1", confined: true}, src); err != nil {
		t.Fatal(err)
	}
	calls := asked(t, log)
	if slices.Contains(calls, "ffprobe timing") || slices.Contains(calls, "ffprobe start") {
		t.Fatalf("persisted source should skip timing and start ffprobe calls, got %v", calls)
	}
	if !slices.Contains(calls, "ffmpeg grid") {
		t.Fatalf("expected ffmpeg grid call, got %v", calls)
	}

	// Pre-upgrade source missing StartTicks and invalid RFrameRate falls back cleanly.
	legacy := &media.Source{
		ID:        "src-1",
		ETag:      "etag-1",
		Container: "mkv",
		Streams: []media.MediaStream{
			{Type: "Video", Index: 0, RFrameRate: "0/0"},
		},
	}
	if _, err := commandWithSource(context.Background(), "/media/film.mkv", spec, 4, dir, "", nil, x264, gpuDecode{}, &probeCache{}, probeKey{source: "src-1", etag: "etag-1", confined: true}, legacy); err != nil {
		t.Fatal(err)
	}
	fallback := asked(t, log)[len(calls):]
	if !slices.Contains(fallback, "ffprobe timing") || !slices.Contains(fallback, "ffprobe start") {
		t.Fatalf("legacy source must fall back to timing and start probes, got %v", fallback)
	}

	// Copy restart with persisted timing skips ffprobe timing.
	copySpec := playback.Spec{Item: "item-1", Source: "src-1", ETag: "etag-1", Copy: true, AudioIndex: 1, AudioCopy: "aac"}
	if _, err := fragmentCommand(context.Background(), "/media/film.mkv", copySpec, "h264", 8.0, 6.0, dir, nil, -1, src, nil, probeKey{}); err != nil {
		t.Fatal(err)
	}
	if copyCalls := asked(t, log)[len(calls)+len(fallback):]; len(copyCalls) != 0 {
		t.Fatalf("fragmentCommand with persisted timing ran probes %v", copyCalls)
	}
}

func TestParseFrameDurationRejectsNonFiniteAndNonPositive(t *testing.T) {
	for _, raw := range []string{"", "24", "0/0", "0/1", "24/0", "-24/1", "NaN/1", "Inf/1", "1/NaN", "1/Inf", "1e-308/1e308"} {
		if got, ok := parseFrameDuration(raw); ok || got != 0 {
			t.Errorf("parseFrameDuration(%q) = (%v, %v), want (0, false)", raw, got, ok)
		}
	}
	if got, ok := parseFrameDuration("24000/1001"); !ok || got <= 0.041 || got >= 0.042 {
		t.Errorf("parseFrameDuration(24000/1001) = (%v, %v), want (~0.0417, true)", got, ok)
	}
}

func TestAudioCommandWithSourceReusesPersistedFacts(t *testing.T) {
	log := probes{start: "0.000000", fps: "24/1", first: "16.000000", later: "16.041667", grid: "0"}.shim(t)
	layout := playback.Layout{Starts: []int64{0, 40_000_000, 80_000_000}, End: 120_000_000}
	spec := playback.Spec{
		Item: "item-1", Source: "src-1", ETag: "etag-1",
		AudioOnly: true, AudioIndex: 1, AudioCopy: "aac", AudioBitrate: 128_000,
	}
	zero := int64(0)
	tsSrc := &media.Source{
		ID:         "src-1",
		ETag:       "etag-1",
		Container:  "ts",
		StartTicks: &zero,
		Streams: []media.MediaStream{
			{Type: "Video", Index: 0, RFrameRate: "24/1", StartTicks: &zero},
			{Type: "Audio", Index: 1, SampleRate: 48000, StartTicks: &zero},
		},
	}

	cmd, err := audioCommandWithSource(context.Background(), "/media/film.ts", spec, layout, 0, 1, tsSrc)
	if err != nil {
		t.Fatal(err)
	}
	if calls := asked(t, log); len(calls) != 0 {
		t.Fatalf("audioCommandWithSource with persisted facts ran probes %v", calls)
	}
	if !slices.Contains(cmd.Args, "aac_adtstoasc") && !func() bool {
		for _, arg := range cmd.Args {
			if len(arg) >= len("aac_adtstoasc") && arg[len(arg)-len("aac_adtstoasc"):] == "aac_adtstoasc" {
				return true
			}
		}
		return false
	}() {
		t.Fatalf("MPEG-TS AAC copy must include aac_adtstoasc bsf, got %v", cmd.Args)
	}

	// Misaligned persisted audio still fails closed with ErrAudioCopyMisaligned.
	late := int64(5_000_000) // 0.5s
	misaligned := &media.Source{
		ID:         "src-1",
		ETag:       "etag-1",
		Container:  "mkv",
		StartTicks: &zero,
		Streams: []media.MediaStream{
			{Type: "Audio", Index: 1, SampleRate: 48000, StartTicks: &late},
		},
	}
	if _, err := audioCommandWithSource(context.Background(), "/media/film.mkv", spec, layout, 0, 0, misaligned); !errors.Is(err, ErrAudioCopyMisaligned) {
		t.Fatalf("misaligned copied audio err = %v, want ErrAudioCopyMisaligned", err)
	}

	// Pre-upgrade reading lacking container startTicks still falls back to sourceTiming on start > 0.
	noBase := &media.Source{
		ID:        "src-1",
		ETag:      "etag-1",
		Container: "mkv",
		Streams: []media.MediaStream{
			{Type: "Audio", Index: 1, SampleRate: 48000, StartTicks: &zero},
		},
	}
	if _, err := audioCommandWithSource(context.Background(), "/media/film.mkv", spec, layout, 0, 1, noBase); err != nil {
		t.Fatal(err)
	}
	if calls := asked(t, log); !slices.Contains(calls, "ffprobe timing") {
		t.Fatalf("expected fallback ffprobe timing when source.StartTicks is nil, got %v", calls)
	}
}

func TestClaimDecisionFlagsSharedPair(t *testing.T) {
	nodes := []capNode{threeCoreNode("a"), threeCoreNode("b")}
	viewer := toneMapped4K("film")
	viewer.ID = 1

	// Neither 3-core node holds 3.2 cores alone -> shared=true.
	w := &Worker{ID: "a"}
	mine := newLedger(nodes, nil, func(j capJob) bool { return j.Worker == "a" })
	take, shared := w.claimDecision(mine, nodes, []capJob{viewer}, viewer)
	if !take || !shared {
		t.Fatalf("shared pair claim: take=%v shared=%v, want true, true", take, shared)
	}

	// A 4-core node holds 3.2 cores alone -> shared=false.
	bigNodes := []capNode{
		{ID: "big", Cores: 4, Start: 4, Memory: 4 * playback.GiB, Scratch: 4 * playback.GiB},
		threeCoreNode("b"),
	}
	bigW := &Worker{ID: "big"}
	bigMine := newLedger(bigNodes, nil, func(j capJob) bool { return j.Worker == "big" })
	take, shared = bigW.claimDecision(bigMine, bigNodes, []capJob{viewer}, viewer)
	if !take || shared {
		t.Fatalf("alone claim: take=%v shared=%v, want true, false", take, shared)
	}

	// Helper job claimed on partner -> shared=false (it is not a primary viewer job).
	helper := viewer
	helper.ID = 2
	helper.Helper = true
	helper.Share = true
	parent := viewer
	parent.Worker = "a"
	take, shared = (&Worker{ID: "b"}).claimDecision(newLedger(nodes, []capJob{parent}, func(j capJob) bool { return j.Worker == "b" }), nodes, []capJob{parent, helper}, helper)
	if !take || shared {
		t.Fatalf("helper claim: take=%v shared=%v, want true, false", take, shared)
	}
}
