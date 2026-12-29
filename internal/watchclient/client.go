// Package watchclient watches local POSIX directories with internal/watch and
// delivers coalesced discovery hints, catch-up requests, and periodic health
// heartbeats to Jellyscale's remote discovery hint endpoint without database
// access or reading media file contents.
package watchclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// Prefix is the operator discovery hint URL namespace served by api.
	Prefix = "/api/operator/v1/discovery/"

	// VersionHeader carries the explicit discovery hint protocol version.
	VersionHeader = "Jellyscale-Discovery-Version"

	// CapabilitiesHeader advertises optional backward-compatible server features.
	CapabilitiesHeader = "Jellyscale-Discovery-Capabilities"

	// CapabilityOpenFiles indicates server support for optional openFiles,
	// descendantOpen, and openOnly fields on POST .../hints.
	CapabilityOpenFiles = "open-files"

	// ProtocolVersion is the discovery hint protocol version spoken by this client.
	ProtocolVersion = 1

	// MaxHintsPerRequest bounds hints per POST .../hints request.
	MaxHintsPerRequest = 100

	// MaxHintsBodyBytes bounds serialized JSON bytes per POST .../hints request.
	MaxHintsBodyBytes = 64 << 10

	// MaxOpenFilesPerHint bounds open-file basenames carried on one hint entry.
	MaxOpenFilesPerHint = 100

	// MaxDescendantFoldersPerHint bounds descendantOpen entries per hint.
	MaxDescendantFoldersPerHint = 50

	// MaxOpenFileNameBytes bounds one open-file basename.
	MaxOpenFileNameBytes = 255

	// MaxReasonBytes bounds optional catch-up and heartbeat reason strings.
	MaxReasonBytes = 256

	// MaxFolderBytes bounds relative POSIX folder paths.
	MaxFolderBytes = 2000

	// MaxWatchCount bounds reported directory watch counts.
	MaxWatchCount = 10_000_000

	// DefaultRequestTimeout bounds each HTTP request to api.
	DefaultRequestTimeout = 10 * time.Second

	// maxResponseBytes bounds JSON error/status responses read from api.
	maxResponseBytes = 8 << 10

	// maxRetryAfter clamps server Retry-After delays to avoid sleeping forever.
	maxRetryAfter = time.Hour
)

// WireHint is one folder entry sent to POST /api/operator/v1/discovery/hints.
type WireHint struct {
	Folder         string              `json:"folder"`
	NeedsStability bool                `json:"needsStability"`
	OpenOnly       bool                `json:"openOnly,omitempty"`
	OpenFiles      *[]string           `json:"openFiles,omitempty"`
	DescendantOpen map[string][]string `json:"descendantOpen,omitempty"`
}

// HintsPayloadSize returns the exact serialized JSON size of a POST .../hints
// request body containing hints for location.
func HintsPayloadSize(location string, hints []WireHint) int {
	raw, err := json.Marshal(hintsPayload{Location: location, Hints: hints})
	if err != nil {
		return MaxHintsBodyBytes + 1
	}
	return len(raw)
}

func wireHintJSONSize(h WireHint) int {
	raw, err := json.Marshal(h)
	if err != nil {
		return MaxHintsBodyBytes + 1
	}
	return len(raw)
}

func hintsHeaderSize(location string) int {
	raw, err := json.Marshal(hintsPayload{Location: location, Hints: []WireHint{}})
	if err != nil {
		return 64
	}
	return len(raw)
}

// CatchUpResponse summarizes how api handled POST /api/operator/v1/discovery/catch-up.
type CatchUpResponse struct {
	Status          string `json:"status"`
	ScanQueued      bool   `json:"scanQueued"`
	MissedEvents    bool   `json:"missedEvents"`
	ProtocolVersion int    `json:"protocolVersion"`
}

// APIError describes a non-2xx HTTP response from the remote discovery endpoint.
// It never contains credentials or raw request/response bodies.
type APIError struct {
	Endpoint         string
	StatusCode       int
	Reason           string
	Action           string
	SupportedVersion int
	Index            *int
	RetryAfter       time.Duration
	Retryable        bool
}

func (e *APIError) Error() string {
	switch e.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Sprintf("discovery %s refused (HTTP %d, %s): check JELLYSCALE_DISCOVERY_HINT_TOKEN", e.Endpoint, e.StatusCode, orUnknown(e.Reason))
	case http.StatusNotFound:
		switch e.Reason {
		case "disabled":
			return fmt.Sprintf("discovery %s refused (HTTP 404, disabled): JELLYSCALE_DISCOVERY_HINT_TOKEN is not enabled on api", e.Endpoint)
		case "unknown-location":
			return fmt.Sprintf("discovery %s refused (HTTP 404, unknown-location): check --map location names against api configuration", e.Endpoint)
		default:
			return fmt.Sprintf("discovery %s refused (HTTP 404, %s)", e.Endpoint, orUnknown(e.Reason))
		}
	case http.StatusConflict:
		if e.SupportedVersion > 0 {
			return fmt.Sprintf("discovery %s refused (HTTP 409, version mismatch): server supports protocol version %d; update jellyscale", e.Endpoint, e.SupportedVersion)
		}
		return fmt.Sprintf("discovery %s refused (HTTP 409, %s): update jellyscale", e.Endpoint, orUnknown(e.Reason))
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
		if e.Index != nil {
			return fmt.Sprintf("discovery %s rejected request (HTTP %d, %s, index %d)", e.Endpoint, e.StatusCode, orUnknown(e.Reason), *e.Index)
		}
		return fmt.Sprintf("discovery %s rejected request (HTTP %d, %s)", e.Endpoint, e.StatusCode, orUnknown(e.Reason))
	case http.StatusTooManyRequests:
		if e.RetryAfter > 0 {
			return fmt.Sprintf("discovery %s rate-limited (HTTP 429, retry after %s)", e.Endpoint, e.RetryAfter.Round(time.Second))
		}
		return fmt.Sprintf("discovery %s rate-limited (HTTP 429)", e.Endpoint)
	default:
		return fmt.Sprintf("discovery %s failed (HTTP %d, %s)", e.Endpoint, e.StatusCode, orUnknown(e.Reason))
	}
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// ParseServerURL validates the Jellyscale api base URL. Plain http:// is refused
// unless allowInsecureHTTP is true.
func ParseServerURL(raw string, allowInsecureHTTP bool) (*url.URL, error) {
	if raw == "" || strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil, errors.New("server URL must be a valid https:// URL without spaces or control characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, errors.New("server URL could not be parsed")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if !allowInsecureHTTP {
			return nil, errors.New("refusing to send JELLYSCALE_DISCOVERY_HINT_TOKEN over plain http://; use https:// or pass --allow-insecure-http explicitly")
		}
	default:
		return nil, errors.New("server URL must start with https:// (or http:// with --allow-insecure-http)")
	}
	if u.Host == "" || u.Hostname() == "" {
		return nil, errors.New("server URL must include a host")
	}
	if u.User != nil {
		return nil, errors.New("server URL must not include userinfo")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("server URL must not include a query string or fragment")
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = strings.TrimRight(u.RawPath, "/")
	return u, nil
}

// ClientConfig configures a Client for the remote discovery hint API.
type ClientConfig struct {
	BaseURL           *url.URL
	Token             string
	AllowInsecureHTTP bool
	HTTPClient        *http.Client
	Timeout           time.Duration
	Now               func() time.Time
}

// Client sends authenticated requests to /api/operator/v1/discovery/*.
type Client struct {
	baseURL           *url.URL
	token             string
	http              *http.Client
	timeout           time.Duration
	now               func() time.Time
	supportsOpenFiles atomic.Bool
}

// SupportsOpenFiles reports whether the server advertised open-file marker
// support via Jellyscale-Discovery-Capabilities.
func (c *Client) SupportsOpenFiles() bool {
	return c.supportsOpenFiles.Load()
}

// NewClient constructs a Client after validating URL scheme policy and token presence.
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.BaseURL == nil {
		return nil, errors.New("server URL is required")
	}
	parsed, err := ParseServerURL(cfg.BaseURL.String(), cfg.AllowInsecureHTTP)
	if err != nil {
		return nil, err
	}
	if cfg.Token == "" {
		return nil, errors.New("JELLYSCALE_DISCOVERY_HINT_TOKEN is required")
	}
	if strings.ContainsFunc(cfg.Token, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return nil, errors.New("JELLYSCALE_DISCOVERY_HINT_TOKEN must contain only visible ASCII characters without whitespace")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	var hc *http.Client
	if cfg.HTTPClient != nil {
		cp := *cfg.HTTPClient
		// Refuse redirects so Bearer credentials can never be forwarded to
		// another origin or downgraded from HTTPS to HTTP.
		cp.CheckRedirect = noRedirects
		hc = &cp
	} else {
		hc = &http.Client{
			Timeout:       timeout,
			CheckRedirect: noRedirects,
		}
	}
	return &Client{
		baseURL: parsed,
		token:   cfg.Token,
		http:    hc,
		timeout: timeout,
		now:     nowFn,
	}, nil
}

func noRedirects(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func (c *Client) endpointURL(endpoint string) string {
	u := *c.baseURL
	u.Path = c.baseURL.Path + Prefix + endpoint
	u.RawPath = ""
	if c.baseURL.RawPath != "" {
		u.RawPath = c.baseURL.RawPath + Prefix + endpoint
	}
	return u.String()
}

type hintsPayload struct {
	Location string     `json:"location"`
	Hints    []WireHint `json:"hints"`
}

type hintsSuccess struct {
	Accepted        int `json:"accepted"`
	ProtocolVersion int `json:"protocolVersion"`
}

type catchUpPayload struct {
	Location string `json:"location"`
	Reason   string `json:"reason"`
}

type heartbeatPayload struct {
	Location   string `json:"location"`
	Health     string `json:"health"`
	Reason     string `json:"reason"`
	WatchCount int    `json:"watchCount"`
}

type heartbeatResponse struct {
	Status          string `json:"status"`
	ProtocolVersion int    `json:"protocolVersion"`
}

type errorEnvelope struct {
	Reason           string `json:"reason"`
	Action           string `json:"action"`
	SupportedVersion int    `json:"supportedVersion"`
	Index            *int   `json:"index"`
}

// SendHints posts one batch of folder hints for location.
func (c *Client) SendHints(ctx context.Context, location string, hints []WireHint) (int, error) {
	if len(hints) == 0 {
		return 0, nil
	}
	var out hintsSuccess
	if err := c.postJSON(ctx, "hints", hintsPayload{Location: location, Hints: hints}, &out); err != nil {
		return 0, err
	}
	return out.Accepted, nil
}

// SendCatchUp requests a catch-up reconciliation scan for location.
func (c *Client) SendCatchUp(ctx context.Context, location, reason string) (CatchUpResponse, error) {
	var out CatchUpResponse
	if err := c.postJSON(ctx, "catch-up", catchUpPayload{
		Location: location,
		Reason:   sanitizeReason(reason),
	}, &out); err != nil {
		return CatchUpResponse{}, err
	}
	return out, nil
}

// SendHeartbeat reports the remote watcher's current health for location.
func (c *Client) SendHeartbeat(ctx context.Context, location, health, reason string, watchCount int) error {
	if watchCount < 0 {
		watchCount = 0
	}
	if watchCount > MaxWatchCount {
		watchCount = MaxWatchCount
	}
	var out heartbeatResponse
	if err := c.postJSON(ctx, "heartbeat", heartbeatPayload{
		Location:   location,
		Health:     health,
		Reason:     sanitizeReason(reason),
		WatchCount: watchCount,
	}, &out); err != nil {
		return err
	}
	if out.Status == "" {
		return errors.New("discovery heartbeat returned unexpected response body")
	}
	return nil
}

func (c *Client) postJSON(ctx context.Context, endpoint string, payload any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("encoding discovery %s request: %w", endpoint, err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, c.endpointURL(endpoint), bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("building discovery %s request: %w", endpoint, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set(VersionHeader, strconv.Itoa(ProtocolVersion))

	resp, err := c.http.Do(req)
	if err != nil {
		// Never expose URL query/user details or credentials; net/http errors
		// never include Authorization headers.
		return fmt.Errorf("discovery %s unreachable: %w", endpoint, err)
	}
	defer resp.Body.Close()
	c.recordCapabilities(resp.Header)

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		if out != nil {
			if len(bytes.TrimSpace(raw)) == 0 {
				return fmt.Errorf("discovery %s returned empty JSON body", endpoint)
			}
			if err := json.Unmarshal(raw, out); err != nil {
				return fmt.Errorf("discovery %s returned malformed JSON", endpoint)
			}
		}
		return nil
	}

	var env errorEnvelope
	_ = json.Unmarshal(raw, &env)
	retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), c.now())
	retryable := resp.StatusCode == http.StatusTooManyRequests ||
		resp.StatusCode == http.StatusInternalServerError ||
		resp.StatusCode == http.StatusBadGateway ||
		resp.StatusCode == http.StatusServiceUnavailable ||
		resp.StatusCode == http.StatusGatewayTimeout

	return &APIError{
		Endpoint:         endpoint,
		StatusCode:       resp.StatusCode,
		Reason:           sanitizeReason(env.Reason),
		Action:           sanitizeReason(env.Action),
		SupportedVersion: env.SupportedVersion,
		Index:            env.Index,
		RetryAfter:       retryAfter,
		Retryable:        retryable,
	}
}

func (c *Client) recordCapabilities(h http.Header) {
	raw := h.Get(CapabilitiesHeader)
	if raw == "" {
		return
	}
	for _, item := range strings.Split(raw, ",") {
		if strings.TrimSpace(item) == CapabilityOpenFiles {
			c.supportsOpenFiles.Store(true)
			return
		}
	}
}

func parseRetryAfter(raw string, now time.Time) time.Duration {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		if secs < 1 {
			return time.Second
		}
		d := time.Duration(secs) * time.Second
		if d > maxRetryAfter {
			return maxRetryAfter
		}
		return d
	}
	if t, err := http.ParseTime(raw); err == nil {
		d := t.Sub(now)
		if d < time.Second {
			return time.Second
		}
		if d > maxRetryAfter {
			return maxRetryAfter
		}
		return d
	}
	return 0
}

// ValidateFolderPath verifies that a relative POSIX folder hint matches the
// server's strict containment rules. Empty string represents the location root.
func ValidateFolderPath(p string) bool {
	if p == "" {
		return true
	}
	if len(p) > MaxFolderBytes || !utf8.ValidString(p) {
		return false
	}
	if strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.Contains(p, `\`) {
		return false
	}
	if strings.ContainsFunc(p, unicode.IsControl) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return fs.ValidPath(p)
}

// sanitizeReason ensures valid UTF-8, strips control characters, and truncates
// cleanly on a rune boundary to MaxReasonBytes.
func sanitizeReason(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(s), MaxReasonBytes))
	for _, r := range s {
		if unicode.IsControl(r) {
			b.WriteByte(' ')
			continue
		}
		if !utf8.ValidRune(r) {
			continue
		}
		size := utf8.RuneLen(r)
		if b.Len()+size > MaxReasonBytes {
			break
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// IsRetryable reports whether err should be retried with backoff.
func IsRetryable(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.Retryable
	}
	return true
}

// rateLimitedLogger emits at most one warning/error per key per window so
// repeated identical failures never exhaust logs.
type rateLimitedLogger struct {
	log    *slog.Logger
	window time.Duration
	now    func() time.Time

	mu     sync.Mutex
	last   map[string]time.Time
	missed map[string]int64
}

func newRateLimitedLogger(log *slog.Logger, window time.Duration, now func() time.Time) *rateLimitedLogger {
	if log == nil {
		log = slog.Default()
	}
	if window <= 0 {
		window = time.Minute
	}
	if now == nil {
		now = time.Now
	}
	return &rateLimitedLogger{
		log:    log,
		window: window,
		now:    now,
		last:   make(map[string]time.Time),
		missed: make(map[string]int64),
	}
}

func (l *rateLimitedLogger) logf(level slog.Level, key, msg string, attrs ...any) {
	now := l.now()
	l.mu.Lock()
	if prev, ok := l.last[key]; ok && now.Sub(prev) < l.window {
		l.missed[key]++
		l.mu.Unlock()
		return
	}
	suppressed := l.missed[key]
	l.missed[key] = 0
	l.last[key] = now
	l.mu.Unlock()
	if suppressed > 0 {
		attrs = append(attrs, "suppressed_count", suppressed)
	}
	l.log.Log(context.Background(), level, msg, attrs...)
}
