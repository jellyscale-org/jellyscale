// Package remotehint serves the opt-in, authenticated operator endpoint on api
// for remote filesystem watchers to submit folder hints, catch-up requests, and
// health heartbeats without database access or a viewer account.
package remotehint

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/collection"
)

const (
	// Prefix is the URL namespace on api reserved for remote watcher discovery
	// operations. It is outside the published viewer client contract.
	Prefix = "/api/operator/v1/discovery/"

	// VersionHeader carries the explicit protocol version on requests and responses.
	VersionHeader = "Jellyscale-Discovery-Version"

	// CapabilitiesHeader advertises optional backward-compatible features on
	// responses without bumping ProtocolVersion.
	CapabilitiesHeader = "Jellyscale-Discovery-Capabilities"

	// CapabilityOpenFiles indicates support for optional openFiles,
	// descendantOpen, and openOnly fields on POST .../hints.
	CapabilityOpenFiles = "open-files"

	// ProtocolVersion is the discovery hint protocol version served by this release.
	ProtocolVersion = 1

	// MaxReasonBytes bounds optional status/catch-up reason strings.
	MaxReasonBytes = 256

	// MaxOpenFilesPerHint bounds open-file basenames carried on one hint entry.
	MaxOpenFilesPerHint = 100

	// MaxDescendantFoldersPerHint bounds descendantOpen entries per hint.
	MaxDescendantFoldersPerHint = 50

	// MaxOpenFileNameBytes bounds one open-file basename.
	MaxOpenFileNameBytes = 255

	// MaxWatchCount bounds reported directory watch counts.
	MaxWatchCount = 10_000_000

	// DefaultMaxHintsBodyBytes bounds POST .../hints request bodies.
	DefaultMaxHintsBodyBytes = 64 << 10
	// DefaultMaxControlBodyBytes bounds POST .../catch-up and .../heartbeat bodies.
	DefaultMaxControlBodyBytes = 4 << 10
	// DefaultMaxHintsPerRequest bounds hints per batch.
	DefaultMaxHintsPerRequest = 100
	// DefaultMaxPendingHintsPerLocation bounds distinct pending folder rows in
	// scan_hints accepted per location across all api replicas.
	DefaultMaxPendingHintsPerLocation = 200
	// DefaultMaxPendingHintsGlobal bounds distinct pending folder rows in
	// scan_hints across all locations and api replicas.
	DefaultMaxPendingHintsGlobal = 1000
)

var (
	requestsTotalDesc = prometheus.NewDesc(
		"jellyscale_discovery_hint_requests_total",
		"Requests accepted or handled by the remote discovery hint endpoint on this api replica, by endpoint and result.",
		[]string{"endpoint", "result"}, nil,
	)
	hintsAcceptedDesc = prometheus.NewDesc(
		"jellyscale_discovery_hints_accepted_total",
		"Folder hints accepted by this api replica from remote watchers, by declared films location.",
		[]string{"location"}, nil,
	)
	refusalsTotalDesc = prometheus.NewDesc(
		"jellyscale_discovery_hint_refusals_total",
		"Requests refused by the remote discovery hint endpoint on this api replica, by refusal reason.",
		[]string{"reason"}, nil,
	)
)

// Refusal metric labels (bounded snake_case vocabulary).
const (
	refusalDisabled           = "disabled"
	refusalMethodNotAllowed   = "method_not_allowed"
	refusalUnknownEndpoint    = "unknown_endpoint"
	refusalUnauthorized       = "unauthorized"
	refusalUnsupportedVersion = "unsupported_version"
	refusalBodyTooLarge       = "body_too_large"
	refusalInvalidRequest     = "invalid_request"
	refusalUnknownLocation    = "unknown_location"
	refusalInvalidPath        = "invalid_path"
	refusalTooManyHints       = "too_many_hints"
	refusalRateLimited        = "rate_limited"
	refusalUnavailable        = "unavailable"
)

// Limits bounds body sizes, batch sizes, and request/hint rates. Zero values
// use production defaults.
type Limits struct {
	MaxHintsBodyBytes          int64
	MaxControlBodyBytes        int64
	MaxHintsPerRequest         int
	MaxFolderBytes             int
	MaxPendingHintsPerLocation int
	MaxPendingHintsGlobal      int
	HintGlobalBurst            float64
	HintGlobalRate             float64 // hints/sec
	HintLocationBurst          float64
	HintLocationRate           float64 // hints/sec
	HeartbeatGlobalBurst       float64
	HeartbeatGlobalRate        float64 // req/sec
	HeartbeatLocationBurst     float64
	HeartbeatLocationRate      float64 // req/sec
	CatchUpGlobalBurst         float64
	CatchUpGlobalRate          float64 // req/sec
	CatchUpCooldown            time.Duration
	RequestTimeout             time.Duration
	LogWindow                  time.Duration
}

func (l Limits) withDefaults() Limits {
	if l.MaxHintsBodyBytes <= 0 {
		l.MaxHintsBodyBytes = DefaultMaxHintsBodyBytes
	}
	if l.MaxControlBodyBytes <= 0 {
		l.MaxControlBodyBytes = DefaultMaxControlBodyBytes
	}
	if l.MaxHintsPerRequest <= 0 {
		l.MaxHintsPerRequest = DefaultMaxHintsPerRequest
	}
	if l.MaxFolderBytes <= 0 {
		l.MaxFolderBytes = collection.MaxHintFolderBytes
	}
	if l.MaxPendingHintsPerLocation <= 0 {
		l.MaxPendingHintsPerLocation = DefaultMaxPendingHintsPerLocation
	}
	if l.MaxPendingHintsGlobal <= 0 {
		l.MaxPendingHintsGlobal = DefaultMaxPendingHintsGlobal
	}
	if l.HintGlobalBurst <= 0 {
		l.HintGlobalBurst = 600
	}
	if l.HintGlobalRate <= 0 {
		l.HintGlobalRate = 60
	}
	if l.HintLocationBurst <= 0 {
		l.HintLocationBurst = 200
	}
	if l.HintLocationRate <= 0 {
		l.HintLocationRate = 20
	}
	if l.HeartbeatGlobalBurst <= 0 {
		l.HeartbeatGlobalBurst = 20
	}
	if l.HeartbeatGlobalRate <= 0 {
		l.HeartbeatGlobalRate = 2
	}
	if l.HeartbeatLocationBurst <= 0 {
		l.HeartbeatLocationBurst = 4
	}
	if l.HeartbeatLocationRate <= 0 {
		l.HeartbeatLocationRate = 1.0 / 15.0
	}
	if l.CatchUpGlobalBurst <= 0 {
		l.CatchUpGlobalBurst = 5
	}
	if l.CatchUpGlobalRate <= 0 {
		l.CatchUpGlobalRate = 0.1
	}
	if l.CatchUpCooldown <= 0 {
		l.CatchUpCooldown = collection.DefaultRemoteCatchUpCooldown
	}
	if l.RequestTimeout <= 0 {
		l.RequestTimeout = 5 * time.Second
	}
	if l.LogWindow <= 0 {
		l.LogWindow = time.Minute
	}
	return l
}

// Config configures a remote watcher hint Handler.
type Config struct {
	Pool           *pgxpool.Pool
	Token          string // Empty leaves the endpoint disabled.
	Locations      []string
	ScanInterval   time.Duration
	ScheduledScans bool
	Limits         Limits
	Log            *slog.Logger
	Now            func() time.Time
}

// Handler serves /api/operator/v1/discovery/{hints,catch-up,heartbeat} and
// exposes Prometheus counters without echoing paths, titles, or credentials.
type Handler struct {
	pool           *pgxpool.Pool
	enabled        bool
	tokenHash      [32]byte
	locations      map[string]struct{}
	scanInterval   time.Duration
	scheduledScans bool
	limits         Limits
	log            *slog.Logger
	now            func() time.Time

	hintGlobal      *tokenBucket
	hintByLocation  map[string]*tokenBucket
	heartGlobal     *tokenBucket
	heartByLocation map[string]*tokenBucket
	catchUpGlobal   *tokenBucket

	mu            sync.Mutex
	requestsTotal map[reqKey]*atomic.Int64
	hintsAccepted map[string]*atomic.Int64
	refusalsTotal map[string]*atomic.Int64

	logMu       sync.Mutex
	logLastSent map[logKey]time.Time
	logPending  map[logKey]int64
}

type reqKey struct{ endpoint, result string }
type logKey struct{ endpoint, reason string }

// New builds a Handler for the remote discovery hint namespace. Only the
// SHA-256 digest of Token is retained in memory.
func New(cfg Config) *Handler {
	limits := cfg.Limits.withDefaults()
	logger := cfg.Log
	if logger == nil {
		logger = slog.Default()
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	locs := make(map[string]struct{}, len(cfg.Locations))
	hintByLoc := make(map[string]*tokenBucket, len(cfg.Locations))
	heartByLoc := make(map[string]*tokenBucket, len(cfg.Locations))
	hintsAcc := make(map[string]*atomic.Int64, len(cfg.Locations))
	for _, name := range cfg.Locations {
		if name == "" {
			continue
		}
		locs[name] = struct{}{}
		hintByLoc[name] = newTokenBucket(limits.HintLocationBurst, limits.HintLocationRate, nowFn)
		heartByLoc[name] = newTokenBucket(limits.HeartbeatLocationBurst, limits.HeartbeatLocationRate, nowFn)
		hintsAcc[name] = &atomic.Int64{}
	}
	h := &Handler{
		pool:            cfg.Pool,
		enabled:         cfg.Token != "",
		locations:       locs,
		scanInterval:    cfg.ScanInterval,
		scheduledScans:  cfg.ScheduledScans,
		limits:          limits,
		log:             logger,
		now:             nowFn,
		hintGlobal:      newTokenBucket(limits.HintGlobalBurst, limits.HintGlobalRate, nowFn),
		hintByLocation:  hintByLoc,
		heartGlobal:     newTokenBucket(limits.HeartbeatGlobalBurst, limits.HeartbeatGlobalRate, nowFn),
		heartByLocation: heartByLoc,
		catchUpGlobal:   newTokenBucket(limits.CatchUpGlobalBurst, limits.CatchUpGlobalRate, nowFn),
		requestsTotal:   make(map[reqKey]*atomic.Int64),
		hintsAccepted:   hintsAcc,
		refusalsTotal:   make(map[string]*atomic.Int64),
		logLastSent:     make(map[logKey]time.Time),
		logPending:      make(map[logKey]int64),
	}
	if h.enabled {
		h.tokenHash = sha256.Sum256([]byte(cfg.Token))
	}
	return h
}

// Describe implements prometheus.Collector.
func (h *Handler) Describe(ch chan<- *prometheus.Desc) {
	ch <- requestsTotalDesc
	ch <- hintsAcceptedDesc
	ch <- refusalsTotalDesc
}

// Collect implements prometheus.Collector.
func (h *Handler) Collect(ch chan<- prometheus.Metric) {
	h.mu.Lock()
	reqs := make([]struct {
		key reqKey
		val int64
	}, 0, len(h.requestsTotal))
	for k, c := range h.requestsTotal {
		reqs = append(reqs, struct {
			key reqKey
			val int64
		}{k, c.Load()})
	}
	accs := make([]struct {
		loc string
		val int64
	}, 0, len(h.hintsAccepted))
	for loc, c := range h.hintsAccepted {
		if v := c.Load(); v > 0 {
			accs = append(accs, struct {
				loc string
				val int64
			}{loc, v})
		}
	}
	refs := make([]struct {
		reason string
		val    int64
	}, 0, len(h.refusalsTotal))
	for r, c := range h.refusalsTotal {
		refs = append(refs, struct {
			reason string
			val    int64
		}{r, c.Load()})
	}
	h.mu.Unlock()

	for _, item := range reqs {
		ch <- prometheus.MustNewConstMetric(requestsTotalDesc, prometheus.CounterValue, float64(item.val), item.key.endpoint, item.key.result)
	}
	for _, item := range accs {
		ch <- prometheus.MustNewConstMetric(hintsAcceptedDesc, prometheus.CounterValue, float64(item.val), item.loc)
	}
	for _, item := range refs {
		ch <- prometheus.MustNewConstMetric(refusalsTotalDesc, prometheus.CounterValue, float64(item.val), item.reason)
	}
}

func (h *Handler) countRequest(endpoint, result string) {
	k := reqKey{endpoint: endpoint, result: result}
	h.mu.Lock()
	c := h.requestsTotal[k]
	if c == nil {
		c = &atomic.Int64{}
		h.requestsTotal[k] = c
	}
	h.mu.Unlock()
	c.Add(1)
}

func (h *Handler) countHintsAccepted(location string, n int) {
	h.mu.Lock()
	c := h.hintsAccepted[location]
	h.mu.Unlock()
	if c != nil {
		c.Add(int64(n))
	}
}

func (h *Handler) refuse(w http.ResponseWriter, status int, endpoint, metricReason, bodyReason, action string, extra map[string]any) {
	h.mu.Lock()
	c := h.refusalsTotal[metricReason]
	if c == nil {
		c = &atomic.Int64{}
		h.refusalsTotal[metricReason] = c
	}
	h.mu.Unlock()
	c.Add(1)

	h.logRefusal(endpoint, metricReason)

	payload := map[string]any{
		"service": "jellyscale",
		"reason":  bodyReason,
		"action":  action,
	}
	for k, v := range extra {
		payload[k] = v
	}
	writeJSON(w, status, payload)
}

// logRefusal emits at most one log line per (endpoint, reason) per LogWindow,
// folding bursts into suppressed_count so floods never exhaust logs. No path,
// title, request body content, or credential is ever logged.
func (h *Handler) logRefusal(endpoint, reason string) {
	now := h.now()
	k := logKey{endpoint: endpoint, reason: reason}
	h.logMu.Lock()
	last, seen := h.logLastSent[k]
	if seen && now.Sub(last) < h.limits.LogWindow {
		h.logPending[k]++
		h.logMu.Unlock()
		return
	}
	suppressed := h.logPending[k]
	h.logPending[k] = 0
	h.logLastSent[k] = now
	h.logMu.Unlock()

	if suppressed > 0 {
		h.log.Warn("remote discovery hint request refused", "endpoint", endpoint, "reason", reason, "suppressed_count", suppressed)
		return
	}
	h.log.Warn("remote discovery hint request refused", "endpoint", endpoint, "reason", reason)
}

// ServeHTTP handles /api/operator/v1/discovery/{hints,catch-up,heartbeat}.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Vary", "Authorization")
	w.Header().Set(VersionHeader, strconv.Itoa(ProtocolVersion))
	w.Header().Set(CapabilitiesHeader, CapabilityOpenFiles)

	endpoint := routeEndpoint(r.URL.Path)
	if !h.enabled {
		h.refuse(w, http.StatusNotFound, endpoint, refusalDisabled, "disabled", "ask-operator", nil)
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		h.refuse(w, http.StatusMethodNotAllowed, endpoint, refusalMethodNotAllowed, "method-not-allowed", "fix-request", nil)
		return
	}
	if endpoint == "unknown" {
		h.refuse(w, http.StatusNotFound, endpoint, refusalUnknownEndpoint, "not-offered", "update-watcher", nil)
		return
	}
	if !h.authorize(r) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="jellyscale-discovery"`)
		h.refuse(w, http.StatusUnauthorized, endpoint, refusalUnauthorized, "unauthorized", "check-credentials", nil)
		return
	}
	if !h.checkVersion(w, r, endpoint) {
		return
	}
	if !checkJSONContentType(r) {
		h.refuse(w, http.StatusUnsupportedMediaType, endpoint, refusalInvalidRequest, "invalid-request", "fix-request", nil)
		return
	}

	switch endpoint {
	case "hints":
		h.serveHints(w, r)
	case "catch-up":
		h.serveCatchUp(w, r)
	case "heartbeat":
		h.serveHeartbeat(w, r)
	}
}

func routeEndpoint(rawPath string) string {
	switch rawPath {
	case Prefix + "hints":
		return "hints"
	case Prefix + "catch-up":
		return "catch-up"
	case Prefix + "heartbeat":
		return "heartbeat"
	default:
		return "unknown"
	}
}

func (h *Handler) authorize(r *http.Request) bool {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return false
	}
	raw := values[0]
	if len(raw) <= 7 || !strings.EqualFold(raw[:6], "Bearer") || raw[6] != ' ' {
		return false
	}
	presented := raw[7:]
	if presented == "" {
		return false
	}
	// Hash both sides to fixed 32-byte digests so ConstantTimeCompare never
	// reveals token length through early return.
	gotSum := sha256.Sum256([]byte(presented))
	return subtle.ConstantTimeCompare(gotSum[:], h.tokenHash[:]) == 1
}

func (h *Handler) checkVersion(w http.ResponseWriter, r *http.Request, endpoint string) bool {
	values := r.Header.Values(VersionHeader)
	if len(values) != 1 {
		h.refuse(w, http.StatusBadRequest, endpoint, refusalUnsupportedVersion, "unsupported-version", "update-watcher",
			map[string]any{"supportedVersion": ProtocolVersion})
		return false
	}
	raw := values[0]
	if raw == "" || strings.ContainsFunc(raw, func(ch rune) bool { return ch < '0' || ch > '9' }) {
		h.refuse(w, http.StatusBadRequest, endpoint, refusalUnsupportedVersion, "unsupported-version", "update-watcher",
			map[string]any{"supportedVersion": ProtocolVersion})
		return false
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v != ProtocolVersion {
		h.refuse(w, http.StatusConflict, endpoint, refusalUnsupportedVersion, "unsupported-version", "update-watcher",
			map[string]any{"supportedVersion": ProtocolVersion})
		return false
	}
	return true
}

func checkJSONContentType(r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	return err == nil && mediaType == "application/json"
}

func (h *Handler) decodeStrict(w http.ResponseWriter, r *http.Request, endpoint string, maxBytes int64, dst any) bool {
	limited := http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(limited)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			h.refuse(w, http.StatusRequestEntityTooLarge, endpoint, refusalBodyTooLarge, "body-too-large", "reduce-batch", nil)
			return false
		}
		h.refuse(w, http.StatusBadRequest, endpoint, refusalInvalidRequest, "invalid-request", "fix-request", nil)
		return false
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			h.refuse(w, http.StatusRequestEntityTooLarge, endpoint, refusalBodyTooLarge, "body-too-large", "reduce-batch", nil)
			return false
		}
		h.refuse(w, http.StatusBadRequest, endpoint, refusalInvalidRequest, "invalid-request", "fix-request", nil)
		return false
	}
	return true
}

func (h *Handler) hasLocation(name string) bool {
	_, ok := h.locations[name]
	return ok
}

type hintsRequest struct {
	Location string       `json:"location"`
	Hints    []*hintEntry `json:"hints"`
}

type hintEntry struct {
	Folder         *string             `json:"folder"`
	NeedsStability bool                `json:"needsStability"`
	OpenOnly       bool                `json:"openOnly,omitempty"`
	OpenFiles      *[]string           `json:"openFiles,omitempty"`
	DescendantOpen map[string][]string `json:"descendantOpen,omitempty"`
}

func validateOpenBasenames(names []string) bool {
	if len(names) > MaxOpenFilesPerHint {
		return false
	}
	for _, name := range names {
		if name == "" || len(name) > MaxOpenFileNameBytes || !utf8.ValidString(name) {
			return false
		}
		if name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			return false
		}
		if strings.ContainsFunc(name, unicode.IsControl) {
			return false
		}
	}
	return true
}

func (h *Handler) serveHints(w http.ResponseWriter, r *http.Request) {
	var req hintsRequest
	if !h.decodeStrict(w, r, "hints", h.limits.MaxHintsBodyBytes, &req) {
		return
	}
	if !h.hasLocation(req.Location) {
		h.refuse(w, http.StatusNotFound, "hints", refusalUnknownLocation, "unknown-location", "check-configuration", nil)
		return
	}
	if len(req.Hints) == 0 {
		h.refuse(w, http.StatusBadRequest, "hints", refusalInvalidRequest, "invalid-request", "fix-request", nil)
		return
	}
	if len(req.Hints) > h.limits.MaxHintsPerRequest {
		h.refuse(w, http.StatusRequestEntityTooLarge, "hints", refusalTooManyHints, "too-many-hints", "reduce-batch",
			map[string]any{"maxHints": h.limits.MaxHintsPerRequest})
		return
	}
	var batch []collection.Hint
	var openOnly []struct {
		folder string
		files  []string
	}
	for i, entry := range req.Hints {
		if entry == nil || entry.Folder == nil {
			h.refuse(w, http.StatusBadRequest, "hints", refusalInvalidRequest, "invalid-request", "fix-request",
				map[string]any{"index": i})
			return
		}
		folder := *entry.Folder
		if !ValidateFolderPath(folder, h.limits.MaxFolderBytes) {
			h.refuse(w, http.StatusBadRequest, "hints", refusalInvalidPath, "invalid-path", "fix-request",
				map[string]any{"index": i})
			return
		}
		if entry.OpenFiles != nil && !validateOpenBasenames(*entry.OpenFiles) {
			h.refuse(w, http.StatusBadRequest, "hints", refusalInvalidRequest, "invalid-request", "fix-request",
				map[string]any{"index": i})
			return
		}
		if len(entry.DescendantOpen) > MaxDescendantFoldersPerHint {
			h.refuse(w, http.StatusBadRequest, "hints", refusalInvalidRequest, "invalid-request", "fix-request",
				map[string]any{"index": i})
			return
		}
		totalDesc := 0
		for sub, files := range entry.DescendantOpen {
			if !ValidateFolderPath(sub, h.limits.MaxFolderBytes) || !validateOpenBasenames(files) {
				h.refuse(w, http.StatusBadRequest, "hints", refusalInvalidPath, "invalid-path", "fix-request",
					map[string]any{"index": i})
				return
			}
			totalDesc += len(files)
			if totalDesc > MaxOpenFilesPerHint {
				h.refuse(w, http.StatusBadRequest, "hints", refusalInvalidRequest, "invalid-request", "fix-request",
					map[string]any{"index": i})
				return
			}
		}
		if entry.OpenOnly {
			if entry.OpenFiles == nil {
				h.refuse(w, http.StatusBadRequest, "hints", refusalInvalidRequest, "invalid-request", "fix-request",
					map[string]any{"index": i})
				return
			}
			openOnly = append(openOnly, struct {
				folder string
				files  []string
			}{folder: folder, files: *entry.OpenFiles})
			continue
		}
		var openFiles []string
		if entry.OpenFiles != nil {
			// Preserve non-nil empty slice so closing the last open file clears
			// persisted open markers.
			openFiles = *entry.OpenFiles
			if openFiles == nil {
				openFiles = []string{}
			}
		}
		batch = append(batch, collection.Hint{
			Location:       req.Location,
			Folder:         folder,
			Kind:           collection.HintFolder,
			NeedsStability: entry.NeedsStability,
			External:       true,
			OpenFiles:      openFiles,
			DescendantOpen: entry.DescendantOpen,
		})
	}

	cost := float64(len(req.Hints))
	if ok, retryAfter := allowBoth(h.hintGlobal, h.hintByLocation[req.Location], cost); !ok {
		setRetryAfter(w, retryAfter)
		h.refuse(w, http.StatusTooManyRequests, "hints", refusalRateLimited, "rate-limited", "retry-later", nil)
		return
	}

	if h.pool == nil {
		h.countRequest("hints", "error")
		h.refuse(w, http.StatusServiceUnavailable, "hints", refusalUnavailable, "unavailable", "retry-later", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.limits.RequestTimeout)
	defer cancel()
	if len(batch) > 0 {
		if err := collection.AddHintsBounded(ctx, h.pool, batch, h.limits.MaxPendingHintsPerLocation, h.limits.MaxPendingHintsGlobal); err != nil {
			var queueFull *collection.HintQueueFullError
			if errors.As(err, &queueFull) {
				setRetryAfter(w, queueFull.RetryAfter)
				h.refuse(w, http.StatusTooManyRequests, "hints", refusalRateLimited, "rate-limited", "retry-later", nil)
				return
			}
			h.countRequest("hints", "error")
			h.refuse(w, http.StatusServiceUnavailable, "hints", refusalUnavailable, "unavailable", "retry-later", nil)
			return
		}
	}
	for _, upd := range openOnly {
		if err := collection.MarkOpenFiles(ctx, h.pool, req.Location, upd.folder, upd.files); err != nil {
			h.countRequest("hints", "error")
			h.refuse(w, http.StatusServiceUnavailable, "hints", refusalUnavailable, "unavailable", "retry-later", nil)
			return
		}
	}
	h.countRequest("hints", "accepted")
	if len(batch) > 0 {
		h.countHintsAccepted(req.Location, len(batch))
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"service":         "jellyscale",
		"accepted":        len(req.Hints),
		"protocolVersion": ProtocolVersion,
	})
}

type catchUpRequest struct {
	Location string `json:"location"`
	Reason   string `json:"reason"`
}

func (h *Handler) serveCatchUp(w http.ResponseWriter, r *http.Request) {
	var req catchUpRequest
	if !h.decodeStrict(w, r, "catch-up", h.limits.MaxControlBodyBytes, &req) {
		return
	}
	if !h.hasLocation(req.Location) {
		h.refuse(w, http.StatusNotFound, "catch-up", refusalUnknownLocation, "unknown-location", "check-configuration", nil)
		return
	}
	if !validateReason(req.Reason) {
		h.refuse(w, http.StatusBadRequest, "catch-up", refusalInvalidRequest, "invalid-request", "fix-request", nil)
		return
	}
	if ok, retryAfter := h.catchUpGlobal.allow(1); !ok {
		setRetryAfter(w, retryAfter)
		h.refuse(w, http.StatusTooManyRequests, "catch-up", refusalRateLimited, "rate-limited", "retry-later", nil)
		return
	}
	if h.pool == nil {
		h.countRequest("catch-up", "error")
		h.refuse(w, http.StatusServiceUnavailable, "catch-up", refusalUnavailable, "unavailable", "retry-later", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.limits.RequestTimeout)
	defer cancel()
	outcome, err := collection.RequestRemoteCatchUp(ctx, h.pool, req.Location, req.Reason, h.scanInterval, h.scheduledScans, h.limits.CatchUpCooldown)
	if err != nil {
		var rateLimited *collection.CatchUpRateLimitedError
		if errors.As(err, &rateLimited) {
			setRetryAfter(w, rateLimited.RetryAfter)
			h.refuse(w, http.StatusTooManyRequests, "catch-up", refusalRateLimited, "rate-limited", "retry-later", nil)
			return
		}
		h.countRequest("catch-up", "error")
		h.refuse(w, http.StatusServiceUnavailable, "catch-up", refusalUnavailable, "unavailable", "retry-later", nil)
		return
	}
	metricResult := "accepted"
	switch outcome.Status {
	case "coalesced":
		metricResult = "coalesced"
	case "missed-events-recorded":
		metricResult = "missed_events"
	}
	h.countRequest("catch-up", metricResult)
	writeJSON(w, http.StatusAccepted, map[string]any{
		"service":         "jellyscale",
		"status":          outcome.Status,
		"scanQueued":      outcome.ScanQueued,
		"missedEvents":    outcome.MissedEvents,
		"protocolVersion": ProtocolVersion,
	})
}

type heartbeatRequest struct {
	Location   string `json:"location"`
	Health     string `json:"health"`
	Reason     string `json:"reason"`
	WatchCount int    `json:"watchCount"`
}

func (h *Handler) serveHeartbeat(w http.ResponseWriter, r *http.Request) {
	var req heartbeatRequest
	if !h.decodeStrict(w, r, "heartbeat", h.limits.MaxControlBodyBytes, &req) {
		return
	}
	if !h.hasLocation(req.Location) {
		h.refuse(w, http.StatusNotFound, "heartbeat", refusalUnknownLocation, "unknown-location", "check-configuration", nil)
		return
	}
	if !validRemoteHealth(req.Health) || !validateReason(req.Reason) || req.WatchCount < 0 || req.WatchCount > MaxWatchCount {
		h.refuse(w, http.StatusBadRequest, "heartbeat", refusalInvalidRequest, "invalid-request", "fix-request", nil)
		return
	}
	if ok, retryAfter := allowBoth(h.heartGlobal, h.heartByLocation[req.Location], 1); !ok {
		setRetryAfter(w, retryAfter)
		h.refuse(w, http.StatusTooManyRequests, "heartbeat", refusalRateLimited, "rate-limited", "retry-later", nil)
		return
	}
	if h.pool == nil {
		h.countRequest("heartbeat", "error")
		h.refuse(w, http.StatusServiceUnavailable, "heartbeat", refusalUnavailable, "unavailable", "retry-later", nil)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.limits.RequestTimeout)
	defer cancel()
	if err := collection.SaveRemoteWatchStatus(ctx, h.pool, req.Location, req.Health, req.Reason, req.WatchCount); err != nil {
		h.countRequest("heartbeat", "error")
		h.refuse(w, http.StatusServiceUnavailable, "heartbeat", refusalUnavailable, "unavailable", "retry-later", nil)
		return
	}
	h.countRequest("heartbeat", "accepted")
	writeJSON(w, http.StatusOK, map[string]any{
		"service":         "jellyscale",
		"status":          "recorded",
		"protocolVersion": ProtocolVersion,
	})
}

func validRemoteHealth(health string) bool {
	switch health {
	case "healthy", "degraded", "partial", "unsupported":
		return true
	default:
		return false
	}
}

func validateReason(reason string) bool {
	if len(reason) > MaxReasonBytes || !utf8.ValidString(reason) {
		return false
	}
	return !strings.ContainsFunc(reason, unicode.IsControl)
}

// ValidateFolderPath strictly verifies that a remote folder hint is a
// normalized relative POSIX path contained within its declared location. The
// empty string represents the location root.
func ValidateFolderPath(p string, maxBytes int) bool {
	if maxBytes <= 0 {
		maxBytes = collection.MaxHintFolderBytes
	}
	if p == "" {
		return true
	}
	if len(p) > maxBytes || !utf8.ValidString(p) {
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

func setRetryAfter(w http.ResponseWriter, d time.Duration) {
	secs := int(math.Ceil(d.Seconds()))
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

type tokenBucket struct {
	mu     sync.Mutex
	burst  float64
	rate   float64
	tokens float64
	last   time.Time
	now    func() time.Time
}

func newTokenBucket(burst, rate float64, now func() time.Time) *tokenBucket {
	return &tokenBucket{
		burst:  burst,
		rate:   rate,
		tokens: burst,
		last:   now(),
		now:    now,
	}
}

func (b *tokenBucket) refillLocked(now time.Time) {
	if elapsed := now.Sub(b.last).Seconds(); elapsed > 0 {
		b.tokens = min(b.burst, b.tokens+elapsed*b.rate)
		b.last = now
	}
}

func (b *tokenBucket) waitLocked(cost float64) time.Duration {
	deficit := cost - b.tokens
	wait := time.Duration(math.Ceil((deficit / b.rate) * float64(time.Second)))
	if wait < time.Second {
		wait = time.Second
	}
	return wait
}

func (b *tokenBucket) allow(cost float64) (bool, time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.refillLocked(b.now())
	if b.tokens >= cost {
		b.tokens -= cost
		return true, 0
	}
	return false, b.waitLocked(cost)
}

// allowBoth checks global and per-location buckets atomically (always locking
// global before local) so a denied per-location request never debits the global
// bucket and starves healthy locations.
func allowBoth(global, local *tokenBucket, cost float64) (bool, time.Duration) {
	global.mu.Lock()
	defer global.mu.Unlock()
	local.mu.Lock()
	defer local.mu.Unlock()
	now := global.now()
	global.refillLocked(now)
	local.refillLocked(now)
	if local.tokens < cost {
		return false, local.waitLocked(cost)
	}
	if global.tokens < cost {
		return false, global.waitLocked(cost)
	}
	global.tokens -= cost
	local.tokens -= cost
	return true, 0
}
