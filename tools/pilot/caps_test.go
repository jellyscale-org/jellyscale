package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestCapsOptionsValidation(t *testing.T) {
	dir := t.TempDir()
	tok1 := filepath.Join(dir, "tv1.token")
	tok2 := filepath.Join(dir, "tv2.token")
	base := capsOptions{
		Target:    "http://127.0.0.1:8420",
		TokenFile: tok1,
		Out:       t.TempDir(),
		Titles:    []capTitle{{Label: "title-1", Name: "Sample"}},
	}
	base.defaults()
	if err := base.validate(); err != nil {
		t.Fatalf("valid options refused: %v", err)
	}

	cases := []struct {
		name   string
		mutate func(*capsOptions)
	}{
		{"drop-without-kbps", func(o *capsOptions) { o.DropAfter = 5 * time.Second; o.DropKbps = 0 }},
		{"recover-gte-drop-hold", func(o *capsOptions) {
			o.DropAfter = 5 * time.Second
			o.DropKbps = 1000
			o.DropHold = 20 * time.Second
			o.DropRecover = 20 * time.Second
		}},
		{"hold-gte-timeout", func(o *capsOptions) { o.Hold = 30 * time.Second; o.Timeout = 30 * time.Second }},
		{"drop-hold-gte-timeout", func(o *capsOptions) {
			o.DropAfter = 5 * time.Second
			o.DropKbps = 1000
			o.DropHold = 120 * time.Second
		}},
		{"multi-missing-tokens", func(o *capsOptions) { o.MultiCaps = []int64{0, 4_000_000} }},
		{"duplicate-token-file", func(o *capsOptions) {
			o.MultiCaps = []int64{0, 4_000_000}
			o.ExtraTokenFiles = []string{tok1}
		}},
		{"one-bps-cap", func(o *capsOptions) { o.Caps = []int64{1} }},
		{"bad-profile", func(o *capsOptions) { o.DeviceProfile = "tablet" }},
		{"skip-sweep-alone", func(o *capsOptions) { o.SkipSweep = true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opt := base
			opt.ExtraTokenFiles = nil
			opt.MultiCaps = nil
			opt.Caps = []int64{0, 4_000_000}
			tc.mutate(&opt)
			if err := opt.validate(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}

	okMulti := base
	okMulti.MultiCaps = []int64{0, 4_000_000}
	okMulti.ExtraTokenFiles = []string{tok2}
	if err := okMulti.validate(); err != nil {
		t.Fatalf("valid multi options refused: %v", err)
	}
}

func TestParseCapsListAndTitles(t *testing.T) {
	got, err := parseCapsList("0, 8000000,4000000,2000000")
	if err != nil {
		t.Fatalf("parseCapsList failed: %v", err)
	}
	if len(got) != 4 || got[0] != 0 || got[1] != 8_000_000 || got[3] != 2_000_000 {
		t.Fatalf("got %v, want [0 8000000 4000000 2000000]", got)
	}
	if _, err := parseCapsList("-100"); err == nil {
		t.Errorf("expected error on negative bitrate")
	}
	if _, err := parseCapsList("1"); err == nil {
		t.Errorf("expected error on 1 bps cap")
	}
	if _, err := parseCapsList("8Mbps"); err == nil {
		t.Errorf("expected error on non-integer bitrate")
	}

	titles, err := parseCapTitles("direct-1080p=SampleA,SampleB")
	if err != nil {
		t.Fatalf("parseCapTitles failed: %v", err)
	}
	if titles[0].Label != "direct-1080p" || titles[0].Name != "SampleA" || titles[1].Label != "title-2" || titles[1].Name != "SampleB" {
		t.Fatalf("unexpected titles: %+v", titles)
	}
	if _, err := parseCapTitles("dup=A,dup=B"); err == nil {
		t.Errorf("expected error on duplicate title label")
	}
}

func TestCapProxyThrottleResetsDirectFileAndCountsOnly2xxSegments(t *testing.T) {
	payload := make([]byte, 32*1024)
	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/playbacks"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"pb-1"}`))
		case strings.HasSuffix(r.URL.Path, "/missing.m4s"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("not found"))
		case strings.HasSuffix(r.URL.Path, "/init.mp4"):
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(make([]byte, 1024))
		case strings.HasSuffix(r.URL.Path, "/long.mp4"):
			w.Header().Set("Content-Type", "video/mp4")
			w.WriteHeader(http.StatusOK)
			if fl, ok := w.(http.Flusher); ok {
				_, _ = w.Write(make([]byte, 1024))
				fl.Flush()
			}
			<-release
		default:
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(payload)
		}
	}))
	defer func() {
		close(release)
		upstream.Close()
	}()

	cp, err := newCapProxy(upstream.URL, "<html></html>")
	if err != nil {
		t.Fatal(err)
	}
	defer cp.Close()

	// Inject a deterministic wait recorder so this test fails if pacer.wait()
	// becomes a no-op or skips pacing bytes under a cap.
	var mu sync.Mutex
	var waits []time.Duration
	cp.pacer.waitFn = func(ctx context.Context, d time.Duration, _ <-chan struct{}) error {
		mu.Lock()
		waits = append(waits, d)
		mu.Unlock()
		return ctx.Err()
	}

	// Play timing.
	resp, err := http.Post(cp.server.URL+"/api/v1/playbacks", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	// 404 and init.mp4 must NOT be counted as media bytes/requests or firstSegmentMs.
	for _, p := range []string{"/api/stream/v1/playbacks/tok/missing.m4s", "/api/stream/v1/playbacks/tok/init.mp4"} {
		r, err := http.Get(cp.server.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(r.Body)
		_ = r.Body.Close()
	}
	if cp.mediaBytes.Load() != 0 || cp.mediaRequests.Load() != 0 || cp.firstSegmentMs.Load() != -1 {
		t.Fatalf("non-2xx/init counted: bytes=%d reqs=%d firstSeg=%d",
			cp.mediaBytes.Load(), cp.mediaRequests.Load(), cp.firstSegmentMs.Load())
	}

	// Initial 2xx segment.
	resp, err = http.Get(cp.server.URL + "/api/stream/v1/playbacks/tok/seg0.m4s")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	// Open a long in-flight direct-file response and verify /__pilot/throttle
	// resets its TCP connection immediately. Wait until the client reads the
	// first chunk so headers and initial bytes are definitively on the wire
	// before throttling (preventing keep-alive GET retry or phase skew).
	longClient := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	longCtx, cancelLong := context.WithCancel(context.Background())
	defer cancelLong()
	inFlightErr := make(chan error, 1)
	go func() {
		r, err := http.NewRequestWithContext(longCtx, http.MethodGet, cp.server.URL+"/api/stream/v1/playbacks/tok/long.mp4", nil)
		if err != nil {
			inFlightErr <- err
			return
		}
		resp, err := longClient.Do(r)
		if err != nil {
			inFlightErr <- err
			return
		}
		defer resp.Body.Close()
		first := make([]byte, 1024)
		_, err = io.ReadFull(resp.Body, first)
		if err != nil {
			inFlightErr <- err
			return
		}
		once.Do(func() { close(started) })
		_, err = io.ReadAll(resp.Body)
		inFlightErr <- err
	}()
	<-started

	req, _ := http.NewRequest(http.MethodPost, cp.server.URL+"/__pilot/throttle?kbps=1000", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("throttle request failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	if err := <-inFlightErr; err == nil {
		t.Errorf("expected in-flight direct-file connection to be reset on throttle")
	}

	// Throttled segment must invoke pacer.wait with positive delay.
	resp, err = http.Get(cp.server.URL + "/api/stream/v1/playbacks/tok/seg1.m4s")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	mu.Lock()
	waitCount := len(waits)
	mu.Unlock()
	if waitCount == 0 {
		t.Fatalf("expected bytePacer.wait to be called for throttled segment bytes")
	}

	// Unthrottle and fetch recovery segment.
	req, _ = http.NewRequest(http.MethodPost, cp.server.URL+"/__pilot/unthrottle", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("unthrottle request failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	resp, err = http.Get(cp.server.URL + "/api/stream/v1/playbacks/tok/seg2.m4s")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	want := int64(len(payload))
	if cp.bytesInitial.Load() < want || cp.bytesThrottled.Load() != want || cp.bytesRecovered.Load() != want {
		t.Errorf("phase bytes initial=%d throttled=%d recovered=%d",
			cp.bytesInitial.Load(), cp.bytesThrottled.Load(), cp.bytesRecovered.Load())
	}
	// The abandoned/reset long.mp4 response must still be counted alongside the 3 completed segments.
	if cp.mediaRequests.Load() != 4 {
		t.Errorf("mediaRequests = %d, want 4 (including the reset in-flight 2xx response)", cp.mediaRequests.Load())
	}
	if cp.firstSegmentMs.Load() < 0 || cp.playResponseMs.Load() < 0 {
		t.Errorf("expected playResponseMs and firstSegmentMs to be recorded")
	}
}

func TestBytePacerCancelAndUnthrottleWakeDeterministically(t *testing.T) {
	// 1. Cancel while wait is definitely blocked.
	var pacer bytePacer
	entered := make(chan struct{})
	pacer.setKbps(8) // 1000 bytes/sec
	if err := pacer.wait(context.Background(), 100_000); err != nil {
		t.Fatalf("priming wait failed: %v", err)
	}
	pacer.waitFn = func(ctx context.Context, _ time.Duration, _ <-chan struct{}) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- pacer.wait(ctx, 1)
	}()
	<-entered
	cancel()
	if err := <-errCh; err != context.Canceled {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// 2. Unthrottle MUST close the changed channel handed to a waiting caller;
	// fails immediately if close(p.changed) is removed.
	var pacer2 bytePacer
	entered2 := make(chan struct{})
	var gotChanged <-chan struct{}
	pacer2.setKbps(8)
	if err := pacer2.wait(context.Background(), 100_000); err != nil {
		t.Fatalf("priming wait failed: %v", err)
	}
	pacer2.waitFn = func(_ context.Context, _ time.Duration, changed <-chan struct{}) error {
		gotChanged = changed
		close(entered2)
		return nil
	}
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- pacer2.wait(context.Background(), 1)
	}()
	<-entered2
	<-doneCh
	pacer2.setKbps(0)
	select {
	case <-gotChanged:
	default:
		t.Fatalf("setKbps(0) did not close the changed channel to wake waiters")
	}
}

func TestCapsMediaDigestUsesFilmNames(t *testing.T) {
	dir := t.TempDir()
	nested := filepath.Join(dir, "Sample Film (2026)")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(nested, "Sample Film (2026).mp4"), []byte("video-a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Other Film (2026).mkv"), []byte("video-b"), 0o644); err != nil {
		t.Fatal(err)
	}
	digest, err := capsMediaDigest(dir, []capTitle{
		{Label: "a", Name: "Sample Film"},
		{Label: "b", Name: "Other Film"},
	})
	if err != nil {
		t.Fatalf("capsMediaDigest failed: %v", err)
	}
	if digest == "" {
		t.Fatalf("expected non-empty digest")
	}
}

func TestMultiViewerStateFromPlaybackLogs(t *testing.T) {
	cold := parseLogText(`{"msg":"a playback needs a new conversion","playback":"pb-1"}` + "\n")
	if got := multiViewerState(cold, []string{"pb-1"}); got != "cold" {
		t.Errorf("got %q, want cold", got)
	}
	warmMade := parseLogText(`{"msg":"a playback reuses a delivery already made","playback":"pb-1"}` + "\n")
	if got := multiViewerState(warmMade, []string{"pb-1"}); got != "warm" {
		t.Errorf("got %q, want warm", got)
	}
	warmProg := parseLogText(`{"msg":"a playback reuses a conversion in progress","playback":"pb-1"}` + "\n")
	if got := multiViewerState(warmProg, []string{"pb-1"}); got != "warm" {
		t.Errorf("got %q, want warm", got)
	}
	unrelated := parseLogText(`{"msg":"a playback needs a new conversion","playback":"pb-other"}` + "\n")
	if got := multiViewerState(unrelated, []string{"pb-1"}); got != "unknown" {
		t.Errorf("got %q, want unknown when target playback logged no conversion", got)
	}
}

func TestDirSizeBytesRootErrorAndMissingFileHandling(t *testing.T) {
	if _, err := dirSizeBytes(filepath.Join(t.TempDir(), "does-not-exist")); err == nil {
		t.Fatalf("expected error for missing root directory")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.bin"), make([]byte, 12), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := dirSizeBytes(dir); err != nil || got != 12 {
		t.Fatalf("dirSizeBytes = %d, %v; want 12, nil", got, err)
	}
}

func TestSummarizeCapLogsScopedAndPerFileCursor(t *testing.T) {
	dir := t.TempDir()
	logA := filepath.Join(dir, "a.log")
	logB := filepath.Join(dir, "b.log")
	if err := os.WriteFile(logA, []byte(
		`{"msg":"a conversion job was queued","job":1,"spec":"spec-old","output_version":"v1","playback":"pb-old"}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logB, []byte(
		`{"msg":"a Play was refused","title":"t-old","reason":"machines-busy","cause":"old refusal"}`+"\n",
	), 0o644); err != nil {
		t.Fatal(err)
	}
	set := capsOptions{Logs: []string{"worker-a=" + logA, "worker-b=" + logB}}
	before, err := takeServerSnapshot(context.Background(), set)
	if err != nil {
		t.Fatal(err)
	}
	// Append one job for pb-target in logA and one unrelated job in logB.
	fA, _ := os.OpenFile(logA, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = fA.WriteString(
		`{"msg":"a conversion job was queued","job":2,"spec":"spec-target","output_version":"v1","playback":"pb-target"}` + "\n" +
			`{"msg":"transcode started","job":2,"spec":"spec-target","copy":false,"helper":false,"output_version":"v1"}` + "\n" +
			`{"msg":"transcode is slower than real time, so playback will stall","job":2}` + "\n",
	)
	_ = fA.Close()
	fB, _ := os.OpenFile(logB, os.O_APPEND|os.O_WRONLY, 0o644)
	_, _ = fB.WriteString(
		`{"msg":"a conversion job was queued","job":3,"spec":"spec-other","output_version":"v1","playback":"pb-other"}` + "\n" +
			`{"msg":"transcode started","job":3,"spec":"spec-other","copy":true,"helper":false,"output_version":"v1"}` + "\n",
	)
	_ = fB.Close()

	got, _, err := diffServerSnapshots(context.Background(), set, before, []string{"pb-target"}, map[string]bool{"t-target": true})
	if err != nil {
		t.Fatal(err)
	}
	if got.JobsQueued == nil || *got.JobsQueued != 1 {
		t.Fatalf("jobsQueued = %v, want 1", got.JobsQueued)
	}
	if got.JobsReencode == nil || *got.JobsReencode != 1 || got.JobsCopy == nil || *got.JobsCopy != 0 {
		t.Errorf("reencode/copy = %v/%v, want 1/0", got.JobsReencode, got.JobsCopy)
	}
	if got.RefusalsLogged == nil || *got.RefusalsLogged != 0 {
		t.Errorf("refusalsLogged = %v, want 0 (old refusal must not leak)", got.RefusalsLogged)
	}
	if got.BehindWarnings == nil || *got.BehindWarnings != 1 {
		t.Errorf("behindWarnings = %v, want 1", got.BehindWarnings)
	}
}

func TestUnreadableConfiguredSourcesFailAndUnconfiguredAreNil(t *testing.T) {
	ctx := context.Background()
	if _, err := takeServerSnapshot(ctx, capsOptions{Logs: []string{filepath.Join(t.TempDir(), "missing.log")}}); err == nil {
		t.Errorf("expected error for missing --log")
	}
	if _, err := takeServerSnapshot(ctx, capsOptions{MadeDir: filepath.Join(t.TempDir(), "missing-made")}); err == nil {
		t.Errorf("expected error for missing --made-dir")
	}
	if _, err := takeServerSnapshot(ctx, capsOptions{StorageProxyURL: "http://127.0.0.1:1/__counts__"}); err == nil {
		t.Errorf("expected error for unreachable --storage-proxy-url")
	}
	empty, err := takeServerSnapshot(ctx, capsOptions{})
	if err != nil {
		t.Fatalf("empty snapshot failed: %v", err)
	}
	diff, _, err := diffServerSnapshots(ctx, capsOptions{}, empty, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if diff.JobsQueued != nil || diff.UniqueSpecs != nil || diff.MadeBytesDelta != nil || diff.StorageDelta != nil || diff.WorkerCPUSec != nil {
		t.Errorf("unconfigured sources must stay nil, got %+v", diff)
	}
}

func TestSanitizeActionAndErrorVocab(t *testing.T) {
	previous := actionVocabulary
	actionVocabulary = map[string]bool{"choose-another": true}
	t.Cleanup(func() { actionVocabulary = previous })
	if got := sanitizeAction("choose-another"); got != "choose-another" {
		t.Errorf("published action rejected: %q", got)
	}
	if got := sanitizeAction("Secret Movie Title http://leak"); got != "unknown" {
		t.Errorf("unpublished action admitted: %q", got)
	}
	if got := sanitizeCapError("timeout"); got != "timeout" {
		t.Errorf("known error rejected: %q", got)
	}
	if got := sanitizeCapError("https://secret/link"); got != "unknown" {
		t.Errorf("unknown error admitted: %q", got)
	}
}

func TestCapsReportMarkdownDropTableAndOmitsEmptyViewerServer(t *testing.T) {
	dir := t.TempDir()
	ff := int64(1234)
	rec := int64(97)
	bufDrop := 4.1
	minBuf := 0.1
	eff := 1280.0
	rep := capsReport{
		TargetNetwork: "loopback",
		Host:          "linux-amd64",
		StartedAt:     "2026-12-26T00:00:00Z",
		Evidence:      evidenceLabel,
		DeviceProfile: "phone",
		WorkerCPU:     "4.00",
		Trials: []capTrialResult{
			{
				Kind:          "cap",
				Title:         "title-1",
				MaxBitrateBps: 4_000_000,
				Status:        "ok",
				Delivered:     capDeliverySummary{Delivery: "hls", HowAs: "converted", PictureCodec: "h264", PictureWidth: 640, PictureHeight: 360, PictureRange: "sdr"},
				FirstFrameMs:  &ff,
				PlayedFilmS:   24.5,
				MediaBytes:    4_000_000,
				EffectiveKbps: &eff,
			},
			{
				Kind:                      "bandwidth-drop",
				Title:                     "title-1",
				DropKbps:                  2000,
				Status:                    "ok",
				Delivered:                 capDeliverySummary{Delivery: "hls", HowAs: "converted"},
				BufferAheadAtDropS:        &bufDrop,
				MinBufferAheadS:           &minBuf,
				StallsDuringDrop:          1,
				StallDuringDropMs:         1200,
				RecoveryAfterUnthrottleMs: &rec,
				BytesInitial:              10_000_000,
				BytesThrottled:            3_000_000,
				BytesRecovered:            8_000_000,
			},
		},
		MultiViewer: []capMultiRun{
			{
				Title:   "title-1",
				State:   "cold",
				CapsBps: []int64{0, 4_000_000},
				Viewers: []capTrialResult{{Kind: "multi-viewer", Title: "title-1", Status: "ok"}},
			},
		},
	}
	if err := rep.write(dir); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "caps-results.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"jobsQueued":0`) {
		t.Errorf("unmeasured jobsQueued must be omitted, not 0:\n%s", raw)
	}
	var decoded capsReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	md, err := os.ReadFile(filepath.Join(dir, "caps-summary.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Bandwidth drops", "Buf@Drop", "Recovery (ms)", "state: cold", "4000000"} {
		if !strings.Contains(string(md), want) {
			t.Errorf("summary markdown missing %q:\n%s", want, md)
		}
	}
}
