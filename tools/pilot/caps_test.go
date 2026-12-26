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
	"testing"
	"time"
)

func TestCapsOptionsValidation(t *testing.T) {
	base := capsOptions{
		Target:    "http://127.0.0.1:8420",
		TokenFile: filepath.Join(t.TempDir(), "tv.token"),
		Out:       t.TempDir(),
		Titles:    []string{"Aldervane"},
	}
	base.defaults()
	if err := base.validate(); err != nil {
		t.Fatalf("valid options refused: %v", err)
	}

	dropBad := base
	dropBad.DropAfter = 5 * time.Second
	dropBad.DropKbps = 0
	if err := dropBad.validate(); err == nil {
		t.Errorf("expected error when --drop-after is set without positive --drop-kbps")
	}

	multiBad := base
	multiBad.MultiCaps = []int64{0, 4_000_000}
	if err := multiBad.validate(); err == nil {
		t.Errorf("expected error when --multi-caps exceeds provided token files")
	}

	profileBad := base
	profileBad.DeviceProfile = "tablet"
	if err := profileBad.validate(); err == nil {
		t.Errorf("expected error for unknown --device-profile")
	}
}

func TestParseCapsList(t *testing.T) {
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
	if _, err := parseCapsList("8Mbps"); err == nil {
		t.Errorf("expected error on non-integer bitrate")
	}
}

func TestCapProxyThrottleAndPhaseCounts(t *testing.T) {
	payload := make([]byte, 32*1024)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/playbacks"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"pb-1"}`))
		case strings.Contains(r.URL.Path, "/api/stream/"):
			w.Header().Set("Content-Type", "video/mp4")
			_, _ = w.Write(payload)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer upstream.Close()

	cp, err := newCapProxy(upstream.URL, "<html></html>")
	if err != nil {
		t.Fatal(err)
	}
	defer cp.Close()

	// Play response timing.
	resp, err := http.Post(cp.server.URL+"/api/v1/playbacks", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()

	// Initial unthrottled segment.
	resp, err = http.Get(cp.server.URL + "/api/stream/v1/playbacks/tok/seg0.mp4")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	// Switch to throttled phase.
	req, _ := http.NewRequest(http.MethodPost, cp.server.URL+"/__pilot/throttle?kbps=10000", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("throttle request failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	resp, err = http.Get(cp.server.URL + "/api/stream/v1/playbacks/tok/seg1.mp4")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	// Unthrottle and fetch recovery segment.
	req, _ = http.NewRequest(http.MethodPost, cp.server.URL+"/__pilot/unthrottle", nil)
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("unthrottle request failed: resp=%v err=%v", resp, err)
	}
	_ = resp.Body.Close()

	resp, err = http.Get(cp.server.URL + "/api/stream/v1/playbacks/tok/seg2.mp4")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	want := int64(len(payload))
	if cp.bytesInitial.Load() != want || cp.bytesThrottled.Load() != want || cp.bytesRecovered.Load() != want {
		t.Errorf("phase bytes initial=%d throttled=%d recovered=%d, want %d each",
			cp.bytesInitial.Load(), cp.bytesThrottled.Load(), cp.bytesRecovered.Load(), want)
	}
	if cp.mediaBytes.Load() != 3*want || cp.mediaRequests.Load() != 3 {
		t.Errorf("totals bytes=%d reqs=%d, want %d and 3", cp.mediaBytes.Load(), cp.mediaRequests.Load(), 3*want)
	}
	if cp.playResponseMs.Load() < 0 || cp.firstSegmentMs.Load() < 0 {
		t.Errorf("expected playResponseMs and firstSegmentMs to be recorded")
	}
}

func TestBytePacerCancelsCleanly(t *testing.T) {
	var pacer bytePacer
	pacer.setKbps(8) // 1000 bytes/sec
	if err := pacer.wait(context.Background(), 100); err != nil {
		t.Fatalf("first wait failed: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := pacer.wait(ctx, 10000); err == nil {
		t.Errorf("expected cancelled context to abort wait immediately")
	}
}

func TestSummarizeCapLogs(t *testing.T) {
	text := strings.Join([]string{
		`{"msg":"a conversion job was queued","job":1,"spec":"spec-a","output_version":"v1","playback":"pb-1"}`,
		`{"msg":"transcode started","job":1,"spec":"spec-a","copy":true,"helper":false,"output_version":"v1"}`,
		`{"msg":"a conversion job was queued","job":2,"spec":"spec-b","output_version":"v1","playback":"pb-2"}`,
		`{"msg":"transcode started","job":2,"spec":"spec-b","copy":false,"helper":false,"output_version":"v1"}`,
		`{"msg":"transcode started","job":2,"spec":"spec-b","copy":false,"helper":true,"output_version":"v1"}`,
		`{"msg":"a playback joined a conversion job","job":2,"playback":"pb-3"}`,
		`{"msg":"transcode is slower than real time, so playback will stall","job":2}`,
		`{"msg":"a Play was refused","reason":"data-cap-not-met","cause":"cap below minimum"}`,
	}, "\n")
	records := parseLogText(text)
	// Offset 1 skips the first queued line to prove `from` is honored.
	got := summarizeCapLogs(records, 1)
	if got.JobsQueued != 1 || got.JobsJoined != 1 || got.JobsStarted != 2 {
		t.Fatalf("counts = queued:%d joined:%d started:%d, want 1/1/2", got.JobsQueued, got.JobsJoined, got.JobsStarted)
	}
	if got.JobsCopy != 1 || got.JobsReencode != 1 {
		t.Errorf("copy=%d reencode=%d, want 1/1 (helper ignored)", got.JobsCopy, got.JobsReencode)
	}
	if got.UniqueSpecs != 2 {
		t.Errorf("uniqueSpecs=%d, want 2", got.UniqueSpecs)
	}
	if got.BehindWarnings != 1 || got.RefusalsLogged != 1 {
		t.Errorf("behind=%d refusals=%d, want 1/1", got.BehindWarnings, got.RefusalsLogged)
	}
	if len(got.RefusalCauses) != 1 || got.RefusalCauses[0] != "cap below minimum" {
		t.Errorf("refusalCauses=%v, want [cap below minimum]", got.RefusalCauses)
	}
}

func TestStorageCountsDeltaAndDirSize(t *testing.T) {
	before := map[string]storageTally{"PUT": {Requests: 2, Up: 100}}
	after := map[string]storageTally{"PUT": {Requests: 5, Up: 350}, "GET": {Requests: 1, Down: 50}}
	delta := storageCountsDelta(before, after)
	if delta["PUT"].Requests != 3 || delta["PUT"].Up != 250 || delta["GET"].Down != 50 {
		t.Fatalf("unexpected delta: %+v", delta)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.bin"), make([]byte, 128), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "b.bin"), make([]byte, 256), 0o644); err != nil {
		t.Fatal(err)
	}
	size, err := dirSizeBytes(dir)
	if err != nil || size != 384 {
		t.Fatalf("dirSizeBytes = %d, %v; want 384, nil", size, err)
	}
}

func TestCapsReportMarkdownAndJSON(t *testing.T) {
	dir := t.TempDir()
	ff := int64(1234)
	minBps := int64(1006800)
	cpu := 12.5
	rep := capsReport{
		TargetNetwork:     "loopback",
		StartedAt:         "2026-12-26T00:00:00Z",
		Evidence:          evidenceLabel,
		DeviceProfile:     "phone",
		WorkerCPU:         "4.00",
		MinimumMaxBitrate: &minBps,
		Trials: []capTrialResult{
			{
				Kind:          "cap",
				Title:         "Aldervane",
				MaxBitrateBps: 4_000_000,
				Status:        "ok",
				Delivered:     capDeliverySummary{Delivery: "hls", HowAs: "re-encoded", PictureCodec: "h264", PictureWidth: 640, PictureHeight: 360, PictureRange: "sdr", SoundCodec: "aac", SoundChannels: 2},
				FirstFrameMs:  &ff,
				PlayedFilmS:   24.5,
				MediaBytes:    4_000_000,
				EffectiveKbps: 1280,
				Server:        capServerMetrics{WorkerCPUSec: &cpu, JobsQueued: 1, JobsReencode: 1, UniqueSpecs: 1},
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
	var decoded capsReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("invalid json: %v", err)
	}
	md, err := os.ReadFile(filepath.Join(dir, "caps-summary.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(md), "4000000") || !strings.Contains(string(md), "h264 640x360 sdr") {
		t.Errorf("summary markdown missing expected fields:\n%s", md)
	}
}
