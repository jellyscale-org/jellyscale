package remotehint

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

const testToken = "0123456789abcdef0123456789abcdef0123456789abcdef"

func metricCounterVal(t *testing.T, col prometheus.Collector, name string, want map[string]string) float64 {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(col)
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather failed: %v", err)
	}
	for _, fam := range fams {
		if fam.GetName() != name {
			continue
		}
		for _, m := range fam.GetMetric() {
			match := true
			for k, v := range want {
				found := false
				for _, lp := range m.GetLabel() {
					if lp.GetName() == k && lp.GetValue() == v {
						found = true
						break
					}
				}
				if !found {
					match = false
					break
				}
			}
			if match {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func gatherAllText(t *testing.T, col prometheus.Collector) []*dto.MetricFamily {
	t.Helper()
	reg := prometheus.NewPedanticRegistry()
	reg.MustRegister(col)
	fams, err := reg.Gather()
	if err != nil {
		t.Fatalf("Gather failed: %v", err)
	}
	return fams
}

func doReq(h http.Handler, method, path, auth, version, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if version != "" {
		req.Header.Set(VersionHeader, version)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestValidateFolderPath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"", true},
		{"Cobalt Lantern (2024)", true},
		{"Films/Cobalt Lantern (2024)", true},
		{"Shows/Harbor Glass (2022)/Season 01", true},
		{"Films/Mr. Example (2024) {tmdb-1234}", true},
		{"Films/Café (2024)", true},
		{"/abs/path", false},
		{"Films/trailing/", false},
		{"Films//double", false},
		{".", false},
		{"./Films", false},
		{"Films/./Movie", false},
		{"Films/.", false},
		{"..", false},
		{"../outside", false},
		{"Films/../outside", false},
		{"Films/..", false},
		{`Films\backslash`, false},
		{"Films/null\x00byte", false},
		{"Films/tab\tchar", false},
		{"Films/newline\nchar", false},
		{"Films/del\x7fchar", false},
		{"Films/\xc2\x85c1ctrl", false},
		{"Films/\xffbadutf8", false},
		{strings.Repeat("a", 2001), false},
	}
	for _, tc := range cases {
		if got := ValidateFolderPath(tc.path, 2000); got != tc.want {
			t.Errorf("ValidateFolderPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestDisabledAuthVersionAndValidation(t *testing.T) {
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	disabled := New(Config{Token: "", Locations: []string{"films"}, Log: logger})
	rec := doReq(disabled, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", `{"location":"films","hints":[{"folder":"Secret Title (2024)"}]}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled status = %d, want 404", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `"disabled"`) {
		t.Fatalf("disabled body = %s, want disabled reason", rec.Body.String())
	}
	if got := metricCounterVal(t, disabled, "jellyscale_discovery_hint_refusals_total", map[string]string{"reason": "disabled"}); got != 1 {
		t.Fatalf("disabled refusal metric = %v, want 1", got)
	}

	now := time.Unix(1_700_000_000, 0)
	h := New(Config{
		Token:     testToken,
		Locations: []string{"films"},
		Log:       logger,
		Now:       func() time.Time { return now },
		Limits: Limits{
			MaxHintsBodyBytes:  512,
			MaxHintsPerRequest: 2,
			HintGlobalBurst:    2,
			HintGlobalRate:     0.1,
			HintLocationBurst:  2,
			HintLocationRate:   0.1,
			LogWindow:          time.Minute,
		},
	})

	// Wrong method.
	rec = doReq(h, http.MethodGet, Prefix+"hints", "Bearer "+testToken, "1", "application/json", "")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status = %d, want 405", rec.Code)
	}

	// Unknown endpoint (including non-canonical double slash).
	for _, p := range []string{Prefix + "other", Prefix + "hints/", Prefix + "/hints"} {
		rec = doReq(h, http.MethodPost, p, "Bearer "+testToken, "1", "application/json", `{}`)
		if rec.Code != http.StatusNotFound {
			t.Errorf("POST %s status = %d, want 404", p, rec.Code)
		}
	}

	// Missing / wrong / malformed / duplicate Authorization headers.
	wrongToken := "wrong-token-value-must-never-appear-in-logs-123456"
	for _, auth := range []string{"", "Basic abc", "Bearer ", "Bearer " + wrongToken, "Bearer  " + testToken, "Bearer " + testToken[:len(testToken)-1]} {
		rec = doReq(h, http.MethodPost, Prefix+"hints", auth, "1", "application/json", `{"location":"films","hints":[{"folder":"Secret Folder"}]}`)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("auth=%q status = %d, want 401", auth, rec.Code)
		}
	}
	dupReq := httptest.NewRequest(http.MethodPost, Prefix+"hints", strings.NewReader(`{}`))
	dupReq.Header.Add("Authorization", "Bearer "+testToken)
	dupReq.Header.Add("Authorization", "Bearer "+testToken)
	dupReq.Header.Set(VersionHeader, "1")
	dupReq.Header.Set("Content-Type", "application/json")
	dupRec := httptest.NewRecorder()
	h.ServeHTTP(dupRec, dupReq)
	if dupRec.Code != http.StatusUnauthorized {
		t.Errorf("duplicate Authorization header status = %d, want 401", dupRec.Code)
	}

	// Protocol version missing, malformed, and mismatched.
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "", "application/json", `{}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"unsupported-version"`) {
		t.Fatalf("missing version = %d %s, want 400 unsupported-version", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "v1", "application/json", `{}`)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"unsupported-version"`) {
		t.Fatalf("malformed version = %d %s, want 400 unsupported-version", rec.Code, rec.Body.String())
	}
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "2", "application/json", `{}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"supportedVersion":1`) {
		t.Fatalf("version 2 = %d %s, want 409 with supportedVersion 1", rec.Code, rec.Body.String())
	}

	// Content-Type check.
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "text/plain", `{}`)
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain status = %d, want 415", rec.Code)
	}

	// Unknown JSON field & trailing data.
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", `{"location":"films","hints":[{"folder":"A"}],"extra":1}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown field status = %d, want 400", rec.Code)
	}
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", `{"location":"films","hints":[{"folder":"A"}]} {}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("trailing json status = %d, want 400", rec.Code)
	}

	// Oversized body.
	big := `{"location":"films","hints":[{"folder":"` + strings.Repeat("x", 600) + `"}]}`
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", big)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", rec.Code)
	}

	// Unknown location.
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", `{"location":"made","hints":[{"folder":"A"}]}`)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"unknown-location"`) {
		t.Fatalf("unknown location status = %d %s, want 404 unknown-location", rec.Code, rec.Body.String())
	}

	// Too many hints.
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", `{"location":"films","hints":[{"folder":"A"},{"folder":"B"},{"folder":"C"}]}`)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), `"too-many-hints"`) {
		t.Fatalf("too many hints = %d %s, want 413 too-many-hints", rec.Code, rec.Body.String())
	}

	// Traversal path in batch rejects whole request without echoing path.
	secretPath := "../private-escape-path/Secret Film (2024)"
	body, _ := json.Marshal(map[string]any{
		"location": "films",
		"hints": []map[string]any{
			{"folder": "Valid Folder (2024)"},
			{"folder": secretPath},
		},
	})
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", string(body))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"invalid-path"`) {
		t.Fatalf("traversal path = %d %s, want 400 invalid-path", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "private-escape") || strings.Contains(rec.Body.String(), "Secret Film") {
		t.Fatalf("response echoed invalid path: %s", rec.Body.String())
	}

	// Invalid heartbeat payloads.
	for _, hb := range []string{
		`{"location":"films","health":"unknown","watchCount":1}`,
		`{"location":"films","health":"healthy","watchCount":-1}`,
		`{"location":"films","health":"healthy","watchCount":10000001}`,
		`{"location":"films","health":"degraded","reason":"bad\nline","watchCount":0}`,
		`{"location":"films","health":"degraded","reason":"` + strings.Repeat("r", 257) + `","watchCount":0}`,
	} {
		rec = doReq(h, http.MethodPost, Prefix+"heartbeat", "Bearer "+testToken, "1", "application/json", hb)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("invalid heartbeat %s status = %d, want 400", hb, rec.Code)
		}
	}

	// Hint rate limiter: burst 2 allows first batch of 2 (then fails 503 because pool is nil),
	// immediately refuses next batch with 429 and Retry-After.
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", `{"location":"films","hints":[{"folder":"A"},{"folder":"B"}]}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("first valid-rate request with nil pool = %d, want 503", rec.Code)
	}
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", `{"location":"films","hints":[{"folder":"C"}]}`)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("over-rate hints = %d, want 429", rec.Code)
	}
	if rec.Header().Get("Retry-After") == "" {
		t.Fatal("429 response missing Retry-After header")
	}

	// Refusal logs must NEVER echo folder paths, titles, or credentials.
	logs := logBuf.String()
	for _, forbidden := range []string{testToken, wrongToken, "Secret Title", "Secret Folder", "private-escape", "Secret Film"} {
		if strings.Contains(logs, forbidden) {
			t.Errorf("logs leaked %q:\n%s", forbidden, logs)
		}
	}

	// Check metrics contain zero paths, titles, or credentials.
	for _, fam := range gatherAllText(t, h) {
		for _, m := range fam.GetMetric() {
			for _, lp := range m.GetLabel() {
				val := lp.GetValue()
				for _, forbidden := range []string{testToken, wrongToken, "Secret", "private-escape"} {
					if strings.Contains(val, forbidden) {
						t.Errorf("metric %s label %s leaked %q", fam.GetName(), lp.GetName(), forbidden)
					}
				}
			}
		}
	}

	// Verify suppressed log count folds bursty unauthorized calls.
	now = now.Add(2 * time.Minute)
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+wrongToken, "1", "application/json", `{}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("post-window unauthorized status = %d, want 401", rec.Code)
	}
	if !strings.Contains(logBuf.String(), `"suppressed_count"`) {
		t.Fatalf("expected coalesced suppressed_count in logs:\n%s", logBuf.String())
	}
}

func TestHintsRejectNullAndMissingFolder(t *testing.T) {
	h := New(Config{
		Token:     testToken,
		Locations: []string{"films"},
		Limits: Limits{
			HintGlobalBurst:   10,
			HintGlobalRate:    1,
			HintLocationBurst: 10,
			HintLocationRate:  1,
		},
	})
	for _, payload := range []string{
		`{"location":"films","hints":[null]}`,
		`{"location":"films","hints":[{}]}`,
		`{"location":"films","hints":[{"folder":null}]}`,
	} {
		rec := doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", payload)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `"invalid-request"`) {
			t.Errorf("payload %s = %d %s, want 400 invalid-request", payload, rec.Code, rec.Body.String())
		}
	}
	// Explicit empty string targets the location root (passes validation and hits nil pool 503).
	rec := doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", `{"location":"films","hints":[{"folder":""}]}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("explicit root folder status = %d, want 503 (passed validation)", rec.Code)
	}
}

func TestRateLimiterIsolatesHealthyLocation(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	h := New(Config{
		Token:     testToken,
		Locations: []string{"noisy", "healthy"},
		Now:       func() time.Time { return now },
		Limits: Limits{
			HintGlobalBurst:   2,
			HintGlobalRate:    0.01,
			HintLocationBurst: 1,
			HintLocationRate:  0.01,
		},
	})
	// Exhaust noisy location's per-location bucket (1 token out of 2 global).
	rec := doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", `{"location":"noisy","hints":[{"folder":"A"}]}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("first noisy request = %d, want 503 (allowed past limiter)", rec.Code)
	}
	// Repeated denied requests for noisy MUST NOT debit the remaining global token.
	for range 5 {
		rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", `{"location":"noisy","hints":[{"folder":"B"}]}`)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("rate-limited noisy request = %d, want 429", rec.Code)
		}
	}
	// Healthy location must still succeed using its own bucket and the untouched global token.
	rec = doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", `{"location":"healthy","hints":[{"folder":"C"}]}`)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("healthy location was starved by noisy location denials: status %d, want 503 (allowed past limiter)", rec.Code)
	}
}

func TestOpenFilesValidationAndCapabilityHeader(t *testing.T) {
	h := New(Config{
		Token:     testToken,
		Locations: []string{"films"},
	})
	for _, payload := range []string{
		`{"location":"films","hints":[{"folder":"A","openOnly":true}]}`,
		`{"location":"films","hints":[{"folder":"A","openFiles":["../escape.mkv"]}]}`,
		`{"location":"films","hints":[{"folder":"A","openFiles":["sub/file.mkv"]}]}`,
		`{"location":"films","hints":[{"folder":"A","openFiles":["bad\nname.mkv"]}]}`,
		`{"location":"films","hints":[{"folder":"A","descendantOpen":{"../bad":["file.mkv"]}}]}`,
	} {
		rec := doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", payload)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("payload %s = %d %s, want 400", payload, rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get(CapabilitiesHeader); got != CapabilityOpenFiles {
			t.Errorf("missing %s header: got %q, want %q", CapabilitiesHeader, got, CapabilityOpenFiles)
		}
	}
	// Valid openOnly and empty openFiles pass validation (hitting nil pool 503).
	for _, payload := range []string{
		`{"location":"films","hints":[{"folder":"A","openOnly":true,"openFiles":["copy.mkv"]}]}`,
		`{"location":"films","hints":[{"folder":"A","openFiles":[]}]}`,
	} {
		rec := doReq(h, http.MethodPost, Prefix+"hints", "Bearer "+testToken, "1", "application/json", payload)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("valid payload %s = %d %s, want 503 (passed validation)", payload, rec.Code, rec.Body.String())
		}
	}
}
