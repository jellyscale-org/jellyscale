// Prometheus /metrics scraping and optional shell resource snapshots for
// `tools/pilot benchmark`. Zero external dependencies: parses the Prometheus
// text exposition format directly for the metrics Jellyscale exports.
package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

// promSample is one parsed Prometheus metric line.
type promSample struct {
	Name   string
	Labels map[string]string
	Value  float64
}

// resourceSnapshot holds parsed metrics from all configured endpoints at one instant.
type resourceSnapshot struct {
	CapturedAt string            `json:"capturedAt"`
	Endpoints  []endpointMetrics `json:"endpoints,omitempty"`
	CommandOut string            `json:"commandOutput,omitempty"`
	CommandErr string            `json:"commandError,omitempty"`
}

type endpointMetrics struct {
	Label                string           `json:"label"`
	Error                string           `json:"error,omitempty"`
	CPUSeconds           float64          `json:"cpuSeconds"`
	MemoryBytes          int64            `json:"memoryBytes"`
	TranscodeCores       float64          `json:"transcodeCores"`
	CoresBusy            float64          `json:"coresBusy"`
	MemBusyBytes         int64            `json:"transcodeMemoryBusyBytes"`
	MemBudgetBytes       int64            `json:"transcodeMemoryBudgetBytes"`
	StoreBytes           int64            `json:"storeBytes"`
	QueueDepth           int64            `json:"queueDepth"`
	ActiveJobs           int64            `json:"activeJobs"`
	ActiveReencodeJobs   int64            `json:"activeReencodeJobs"`
	JobsStartedTotal     int64            `json:"jobsStartedTotal"`
	ReapedTotal          int64            `json:"reapedTotal"`
	SegmentStalls        int64            `json:"segmentStallsTotal"`
	PlayRefusals         int64            `json:"playRefusalsTotal"`
	SegmentRefusals      int64            `json:"segmentRefusalsTotal"`
	SubtitlePrepared     int64            `json:"subtitlePreparedTotal"`
	SubtitleWarming      int64            `json:"subtitleWarmingTotal"`
	SubtitleCold         int64            `json:"subtitleColdTotal"`
	GPUProfiles          []string         `json:"gpuProfiles,omitempty"`
	VAAPIEncodeJobs      int64            `json:"vaapiEncodeJobsTotal"`
	VAAPIDecodeJobs      int64            `json:"vaapiDecodeJobsTotal"`
	CPUEncodeJobs        int64            `json:"cpuEncodeJobsTotal"`
	HasHardwareCounters  bool             `json:"hasHardwareCounters,omitempty"`
	HardwareRunning      map[string]int64 `json:"hardwareRunning,omitempty"`
	Draining             bool             `json:"draining,omitempty"`
	ProcessStartTimeSecs float64          `json:"processStartTimeSeconds,omitempty"`
}

// resourceDelta summarizes before/during/after resource snapshots.
type resourceDelta struct {
	Endpoints               []string          `json:"endpoints"`
	CPUSecondsDelta         float64           `json:"cpuSecondsDelta"`
	MemoryPeakBytes         int64             `json:"memoryPeakBytes"`
	TranscodeMemPeak        int64             `json:"transcodeMemoryPeakBytes"`
	ActiveJobsBefore        int64             `json:"activeJobsBefore"`
	ActiveReencodeBefore    int64             `json:"activeReencodeBefore"`
	ActiveJobsDuring        int64             `json:"activeJobsDuring"`
	QueueDepthPeak          int64             `json:"queueDepthPeak"`
	JobsStartedDelta        int64             `json:"jobsStartedDelta"`
	ReapedDelta             int64             `json:"reapedDelta"`
	SegmentStallsDelta      int64             `json:"segmentStallsDelta"`
	RefusalsDelta           int64             `json:"refusalsDelta"`
	SubtitlePreparedDelta   int64             `json:"subtitlePreparedDelta"`
	SubtitleWarmingDelta    int64             `json:"subtitleWarmingDelta"`
	SubtitleColdDelta       int64             `json:"subtitleColdDelta"`
	StoreBytesBefore        int64             `json:"storeBytesBefore"`
	StoreBytesAfter         int64             `json:"storeBytesAfter"`
	GPUProfiles             []string          `json:"gpuProfiles,omitempty"`
	VAAPIEncodeDelta        int64             `json:"vaapiEncodeDelta"`
	VAAPIDecodeDelta        int64             `json:"vaapiDecodeDelta"`
	CPUEncodeDelta          int64             `json:"cpuEncodeDelta"`
	HardwareMetricsVerified bool              `json:"hardwareMetricsVerified"`
	DrainingObserved        bool              `json:"drainingObserved,omitempty"`
	RestartObserved         bool              `json:"restartObserved,omitempty"`
	ScrapeErrors            []string          `json:"scrapeErrors,omitempty"`
	Before                  *resourceSnapshot `json:"before,omitempty"`
	During                  *resourceSnapshot `json:"during,omitempty"`
	After                   *resourceSnapshot `json:"after,omitempty"`
}

// parsePrometheusText parses Prometheus text exposition lines into samples.
func parsePrometheusText(body string) []promSample {
	var samples []promSample
	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sample, ok := parsePromLine(line)
		if ok {
			samples = append(samples, sample)
		}
	}
	return samples
}

func parsePromLine(line string) (promSample, bool) {
	var namePart, rest string
	if brace := strings.IndexByte(line, '{'); brace >= 0 {
		closeBrace := findClosingBrace(line, brace)
		if closeBrace < 0 {
			return promSample{}, false
		}
		namePart = strings.TrimSpace(line[:brace])
		labelText := line[brace+1 : closeBrace]
		rest = strings.TrimSpace(line[closeBrace+1:])
		fields := strings.Fields(rest)
		if len(fields) == 0 || namePart == "" {
			return promSample{}, false
		}
		val, err := strconv.ParseFloat(fields[0], 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
			return promSample{}, false
		}
		return promSample{
			Name:   namePart,
			Labels: parsePromLabels(labelText),
			Value:  val,
		}, true
	}
	fields := strings.Fields(line)
	if len(fields) < 2 {
		return promSample{}, false
	}
	val, err := strconv.ParseFloat(fields[1], 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
		return promSample{}, false
	}
	return promSample{Name: fields[0], Value: val}, true
}

func findClosingBrace(s string, open int) int {
	inQuote := false
	escaped := false
	for i := open + 1; i < len(s); i++ {
		c := s[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inQuote {
			escaped = true
			continue
		}
		if c == '"' {
			inQuote = !inQuote
			continue
		}
		if c == '}' && !inQuote {
			return i
		}
	}
	return -1
}

func parsePromLabels(text string) map[string]string {
	labels := make(map[string]string)
	i := 0
	for i < len(text) {
		for i < len(text) && (text[i] == ' ' || text[i] == ',' || text[i] == '\t') {
			i++
		}
		eq := strings.IndexByte(text[i:], '=')
		if eq < 0 {
			break
		}
		key := strings.TrimSpace(text[i : i+eq])
		i += eq + 1
		if i >= len(text) || text[i] != '"' {
			break
		}
		i++
		var val strings.Builder
		escaped := false
		for i < len(text) {
			c := text[i]
			i++
			if escaped {
				val.WriteByte(c)
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				break
			}
			val.WriteByte(c)
		}
		if key != "" {
			labels[key] = val.String()
		}
	}
	return labels
}

// summarizeEndpointMetrics extracts the benchmark-relevant metrics from samples.
func summarizeEndpointMetrics(label string, samples []promSample) endpointMetrics {
	m := endpointMetrics{
		Label:           label,
		HardwareRunning: map[string]int64{},
	}
	profileSet := map[string]bool{}
	for _, s := range samples {
		switch s.Name {
		case "process_cpu_seconds_total":
			m.CPUSeconds += s.Value
		case "process_resident_memory_bytes":
			m.MemoryBytes = max(m.MemoryBytes, int64(s.Value))
		case "process_start_time_seconds":
			m.ProcessStartTimeSecs = s.Value
		case "jellyscale_transcode_cores":
			m.TranscodeCores = s.Value
		case "jellyscale_transcode_cores_busy":
			m.CoresBusy = s.Value
		case "jellyscale_transcode_memory_busy_bytes":
			m.MemBusyBytes = int64(s.Value)
		case "jellyscale_transcode_memory_budget_bytes":
			m.MemBudgetBytes = int64(s.Value)
		case "jellyscale_transcode_store_bytes":
			m.StoreBytes = max(m.StoreBytes, int64(s.Value))
		case "jellyscale_transcode_queue_depth":
			m.QueueDepth = max(m.QueueDepth, int64(s.Value))
		case "jellyscale_transcode_jobs_started_total":
			m.JobsStartedTotal += int64(s.Value)
		case "jellyscale_transcode_reaped_total":
			m.ReapedTotal += int64(s.Value)
		case "jellyscale_transcode_jobs_running":
			m.ActiveJobs += int64(s.Value)
			if s.Labels["kind"] == "reencode" {
				m.ActiveReencodeJobs += int64(s.Value)
			}
		case "jellyscale_segment_stalls_total":
			m.SegmentStalls += int64(s.Value)
		case "jellyscale_play_refusals_total":
			m.PlayRefusals += int64(s.Value)
		case "jellyscale_segment_requests_refused_total":
			m.SegmentRefusals += int64(s.Value)
		case "jellyscale_subtitle_delivery_total":
			switch s.Labels["readiness"] {
			case "prepared":
				m.SubtitlePrepared += int64(s.Value)
			case "warming":
				m.SubtitleWarming += int64(s.Value)
			case "cold":
				m.SubtitleCold += int64(s.Value)
			}
		case "jellyscale_worker_draining":
			if s.Value >= 1 {
				m.Draining = true
			}
		case "jellyscale_worker_gpu_decode_profile":
			if s.Value >= 1 {
				if profile := s.Labels["profile"]; profile != "" {
					profileSet[profile] = true
				}
			}
		case "jellyscale_transcode_jobs_hardware_total":
			if s.Labels["encode"] == "vaapi" {
				m.VAAPIEncodeJobs += int64(s.Value)
				m.HasHardwareCounters = true
			}
			if s.Labels["decode"] == "vaapi" {
				m.VAAPIDecodeJobs += int64(s.Value)
			}
			if s.Labels["encode"] == "cpu" && s.Labels["kind"] == "reencode" {
				m.CPUEncodeJobs += int64(s.Value)
				m.HasHardwareCounters = true
			}
		case "jellyscale_transcode_jobs_running_by_hardware":
			if s.Value > 0 {
				key := s.Labels["kind"] + "/" + s.Labels["decode"] + "/" + s.Labels["encode"]
				m.HardwareRunning[key] += int64(s.Value)
			}
		}
	}
	for p := range profileSet {
		m.GPUProfiles = append(m.GPUProfiles, p)
	}
	sort.Strings(m.GPUProfiles)
	if len(m.HardwareRunning) == 0 {
		m.HardwareRunning = nil
	}
	return m
}

func captureResourceSnapshot(ctx context.Context, httpClient *http.Client, urls []string, resourceCmd string) *resourceSnapshot {
	if len(urls) == 0 && strings.TrimSpace(resourceCmd) == "" {
		return nil
	}
	snap := &resourceSnapshot{
		CapturedAt: time.Now().UTC().Format(time.RFC3339),
	}
	for i, rawURL := range urls {
		label := fmt.Sprintf("endpoint-%d", i+1)
		em := endpointMetrics{Label: label}
		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
		if err != nil {
			cancel()
			em.Error = plainRequestError(err).Error()
			snap.Endpoints = append(snap.Endpoints, em)
			continue
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			cancel()
			em.Error = plainRequestError(err).Error()
			snap.Endpoints = append(snap.Endpoints, em)
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		cancel()
		if readErr != nil {
			em.Error = plainRequestError(readErr).Error()
			snap.Endpoints = append(snap.Endpoints, em)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			em.Error = fmt.Sprintf("status %d", resp.StatusCode)
			snap.Endpoints = append(snap.Endpoints, em)
			continue
		}
		em = summarizeEndpointMetrics(label, parsePrometheusText(string(body)))
		snap.Endpoints = append(snap.Endpoints, em)
	}
	if strings.TrimSpace(resourceCmd) != "" {
		cmdCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		out, err := exec.CommandContext(cmdCtx, "sh", "-c", resourceCmd).Output()
		cancel()
		if err != nil {
			snap.CommandErr = err.Error()
		}
		trimmed := strings.TrimSpace(string(out))
		if len(trimmed) > 4096 {
			trimmed = trimmed[:4096]
		}
		snap.CommandOut = trimmed
	}
	return snap
}

func computeResourceDelta(before, during, after *resourceSnapshot) *resourceDelta {
	if before == nil && during == nil && after == nil {
		return nil
	}
	d := &resourceDelta{Before: before, During: during, After: after}
	profileSet := map[string]bool{}
	seenLabels := map[string]bool{}
	addSnap := func(phase string, s *resourceSnapshot) {
		if s == nil {
			return
		}
		for _, ep := range s.Endpoints {
			if !seenLabels[ep.Label] {
				seenLabels[ep.Label] = true
				d.Endpoints = append(d.Endpoints, ep.Label)
			}
			if ep.Error != "" {
				d.ScrapeErrors = append(d.ScrapeErrors, fmt.Sprintf("%s/%s: %s", phase, ep.Label, ep.Error))
			}
			if ep.Draining {
				d.DrainingObserved = true
			}
			d.MemoryPeakBytes = max(d.MemoryPeakBytes, ep.MemoryBytes)
			d.TranscodeMemPeak = max(d.TranscodeMemPeak, ep.MemBusyBytes)
			d.QueueDepthPeak = max(d.QueueDepthPeak, ep.QueueDepth)
			for _, p := range ep.GPUProfiles {
				profileSet[p] = true
			}
		}
	}
	addSnap("before", before)
	addSnap("during", during)
	addSnap("after", after)
	if before != nil {
		for _, ep := range before.Endpoints {
			if ep.Error == "" {
				d.ActiveJobsBefore += ep.ActiveJobs
				d.ActiveReencodeBefore += ep.ActiveReencodeJobs
			}
		}
	}
	if during != nil {
		for _, ep := range during.Endpoints {
			if ep.Error == "" {
				d.ActiveJobsDuring += ep.ActiveJobs
			}
		}
	}
	if before != nil && after != nil {
		beforeByLabel := map[string]endpointMetrics{}
		for _, ep := range before.Endpoints {
			beforeByLabel[ep.Label] = ep
			d.StoreBytesBefore = max(d.StoreBytesBefore, ep.StoreBytes)
		}
		for _, ep := range after.Endpoints {
			d.StoreBytesAfter = max(d.StoreBytesAfter, ep.StoreBytes)
			prev, ok := beforeByLabel[ep.Label]
			if !ok || prev.Error != "" || ep.Error != "" {
				continue
			}
			if ep.ProcessStartTimeSecs > 0 && prev.ProcessStartTimeSecs > 0 && ep.ProcessStartTimeSecs != prev.ProcessStartTimeSecs {
				d.RestartObserved = true
			} else if ep.CPUSeconds < prev.CPUSeconds {
				d.RestartObserved = true
			}
			if ep.CPUSeconds >= prev.CPUSeconds {
				d.CPUSecondsDelta += ep.CPUSeconds - prev.CPUSeconds
			}
			if ep.JobsStartedTotal >= prev.JobsStartedTotal {
				d.JobsStartedDelta += ep.JobsStartedTotal - prev.JobsStartedTotal
			}
			if ep.ReapedTotal >= prev.ReapedTotal {
				d.ReapedDelta += ep.ReapedTotal - prev.ReapedTotal
			}
			if ep.SegmentStalls >= prev.SegmentStalls {
				d.SegmentStallsDelta += ep.SegmentStalls - prev.SegmentStalls
			}
			if ep.PlayRefusals >= prev.PlayRefusals {
				d.RefusalsDelta += ep.PlayRefusals - prev.PlayRefusals
			}
			if ep.SegmentRefusals >= prev.SegmentRefusals {
				d.RefusalsDelta += ep.SegmentRefusals - prev.SegmentRefusals
			}
			if ep.SubtitlePrepared >= prev.SubtitlePrepared {
				d.SubtitlePreparedDelta += ep.SubtitlePrepared - prev.SubtitlePrepared
			}
			if ep.SubtitleWarming >= prev.SubtitleWarming {
				d.SubtitleWarmingDelta += ep.SubtitleWarming - prev.SubtitleWarming
			}
			if ep.SubtitleCold >= prev.SubtitleCold {
				d.SubtitleColdDelta += ep.SubtitleCold - prev.SubtitleCold
			}
			if prev.HasHardwareCounters && ep.HasHardwareCounters {
				d.HardwareMetricsVerified = true
			}
			if ep.VAAPIEncodeJobs >= prev.VAAPIEncodeJobs {
				d.VAAPIEncodeDelta += ep.VAAPIEncodeJobs - prev.VAAPIEncodeJobs
			}
			if ep.VAAPIDecodeJobs >= prev.VAAPIDecodeJobs {
				d.VAAPIDecodeDelta += ep.VAAPIDecodeJobs - prev.VAAPIDecodeJobs
			}
			if ep.CPUEncodeJobs >= prev.CPUEncodeJobs {
				d.CPUEncodeDelta += ep.CPUEncodeJobs - prev.CPUEncodeJobs
			}
		}
	}
	for p := range profileSet {
		d.GPUProfiles = append(d.GPUProfiles, p)
	}
	sort.Strings(d.GPUProfiles)
	sort.Strings(d.Endpoints)
	return d
}

// hasQualifiedGPU reports whether a snapshot shows active or prior VAAPI
// hardware *encode* activity (or operator explicitly declared encode capability).
// Decode-only profiles (jellyscale_worker_gpu_decode_profile) are NOT treated
// as GPU encode qualification, though they are returned for diagnostic reporting.
func hasQualifiedGPU(snap *resourceSnapshot, operatorDeclared bool) (bool, []string) {
	if snap == nil {
		return false, nil
	}
	profiles := map[string]bool{}
	encodeSeen := false
	for _, ep := range snap.Endpoints {
		if ep.Error != "" {
			continue
		}
		for _, p := range ep.GPUProfiles {
			profiles[p] = true
		}
		if ep.VAAPIEncodeJobs > 0 {
			encodeSeen = true
		}
		for key, val := range ep.HardwareRunning {
			if strings.HasSuffix(key, "/vaapi") && val > 0 {
				encodeSeen = true
			}
		}
	}
	var out []string
	for p := range profiles {
		out = append(out, p)
	}
	sort.Strings(out)
	return encodeSeen || operatorDeclared, out
}
