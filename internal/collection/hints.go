package collection

import (
	"context"
	"encoding/json"
	"path"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	// HintFolder names one folder whose contents should be inspected.
	HintFolder = "folder"
	// HintReconcile asks for a full reconciliation when scheduled scans are enabled.
	HintReconcile = "reconcile"

	// DefaultHintSettle is how long a new hint waits to coalesce bursts before
	// targeted inspection runs.
	DefaultHintSettle = 2 * time.Second
	// maxHintSettle bounds coalescing at first_seen_at + 30s so continuous writes
	// cannot starve a folder indefinitely.
	maxHintSettle = 30 * time.Second
	// defaultMaxTargetedBatch is the largest dirty-folder batch drained in one
	// pass before promoting to a scheduled catch-up scan (when scheduled scans
	// are enabled).
	defaultMaxTargetedBatch = 100
)

var defaultStabilityBackoffs = []time.Duration{
	5 * time.Second,
	10 * time.Second,
	30 * time.Second,
}

// Hint is an untrusted, lossy signal that a folder in a location may have
// changed. Workers always inspect authoritative storage before writing.
type Hint struct {
	Location       string
	Folder         string
	Kind           string // HintFolder (default when empty) or HintReconcile.
	NeedsStability bool   // True for create-only events whose file may still be writing.
}

type observedFile struct {
	Size int64  `json:"size"`
	ETag string `json:"etag"`
}

type hintRow struct {
	location       string
	folder         string
	kind           string
	needsStability bool
	attempts       int
	observed       map[string]observedFile
	firstSeenAt    time.Time
	lastSeenAt     time.Time
}

// normalizeHintFolder cleans a hinted folder path relative to the location root,
// returning "" for the root and folding disc subfolders (BDMV/VIDEO_TS and
// anything below them) up to the disc folder itself.
func normalizeHintFolder(folder string) (string, bool) {
	if strings.ContainsRune(folder, 0) {
		return "", false
	}
	trimmed := strings.Trim(folder, "/")
	if trimmed == "" || trimmed == "." {
		return "", true
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." {
		return "", true
	}
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	parts := strings.Split(cleaned, "/")
	for i, part := range parts {
		if strings.EqualFold(part, "BDMV") || strings.EqualFold(part, "VIDEO_TS") {
			if i == 0 {
				return "", true
			}
			return path.Join(parts[:i]...), true
		}
	}
	return cleaned, true
}

// AddHint durably enqueues one discovery hint and sends a best-effort wakeup
// notification after commit.
func AddHint(ctx context.Context, pool *pgxpool.Pool, hint Hint) error {
	return AddHints(ctx, pool, []Hint{hint})
}

// AddHints durably enqueues and coalesces discovery hints in one transaction,
// then sends a best-effort wakeup notification after commit.
func AddHints(ctx context.Context, pool *pgxpool.Pool, hints []Hint) error {
	return addHints(ctx, pool, hints, DefaultHintSettle)
}

func addHints(ctx context.Context, pool *pgxpool.Pool, hints []Hint, settleDelay time.Duration) error {
	if len(hints) == 0 {
		return nil
	}
	if settleDelay < 0 {
		settleDelay = 0
	}
	type hintKey struct{ location, folder string }
	merged := make(map[hintKey]Hint, len(hints))
	order := make([]hintKey, 0, len(hints))
	for _, h := range hints {
		if h.Location == "" {
			continue
		}
		kind := h.Kind
		if kind == "" {
			kind = HintFolder
		}
		if kind != HintFolder && kind != HintReconcile {
			continue
		}
		folder := ""
		if kind == HintFolder {
			var ok bool
			folder, ok = normalizeHintFolder(h.Folder)
			if !ok {
				continue
			}
		}
		key := hintKey{h.Location, folder}
		if prev, exists := merged[key]; exists {
			if kind == HintReconcile {
				prev.Kind = HintReconcile
				prev.NeedsStability = false
			} else if prev.Kind != HintReconcile {
				prev.NeedsStability = prev.NeedsStability && h.NeedsStability
			}
			merged[key] = prev
			continue
		}
		if kind == HintReconcile {
			h.NeedsStability = false
		}
		h.Folder = folder
		h.Kind = kind
		merged[key] = h
		order = append(order, key)
	}
	if len(order) == 0 {
		return nil
	}
	locations := make([]string, len(order))
	folders := make([]string, len(order))
	kinds := make([]string, len(order))
	stabilities := make([]bool, len(order))
	for i, key := range order {
		h := merged[key]
		locations[i] = h.Location
		folders[i] = h.Folder
		kinds[i] = h.Kind
		stabilities[i] = h.NeedsStability
	}
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO scan_hints (location, folder, kind, needs_stability, first_seen_at, last_seen_at, settle_after)
			SELECT loc, fld, knd, stab, clock_timestamp(), clock_timestamp(), clock_timestamp() + make_interval(secs => $5)
			FROM unnest($1::text[], $2::text[], $3::text[], $4::bool[]) AS incoming(loc, fld, knd, stab)
			ON CONFLICT (location, folder) DO UPDATE SET
				kind = CASE WHEN excluded.kind = 'reconcile' THEN 'reconcile' ELSE scan_hints.kind END,
				needs_stability = CASE
					WHEN excluded.kind = 'reconcile' OR scan_hints.kind = 'reconcile' THEN false
					ELSE scan_hints.needs_stability AND excluded.needs_stability
				END,
				attempts = CASE
					WHEN excluded.kind = 'reconcile' OR (scan_hints.needs_stability AND NOT excluded.needs_stability) THEN 0
					ELSE scan_hints.attempts
				END,
				observed = CASE
					WHEN excluded.kind = 'reconcile' OR (scan_hints.needs_stability AND NOT excluded.needs_stability) THEN NULL
					ELSE scan_hints.observed
				END,
				last_seen_at = GREATEST(scan_hints.last_seen_at, excluded.last_seen_at),
				settle_after = CASE
					WHEN excluded.kind = 'reconcile' THEN LEAST(scan_hints.settle_after, excluded.settle_after)
					WHEN scan_hints.kind = 'reconcile' THEN scan_hints.settle_after
					WHEN scan_hints.needs_stability AND NOT excluded.needs_stability THEN
						LEAST(excluded.settle_after, scan_hints.first_seen_at + make_interval(secs => $6))
					ELSE
						LEAST(GREATEST(scan_hints.settle_after, excluded.settle_after), scan_hints.first_seen_at + make_interval(secs => $6))
				END`,
			locations, folders, kinds, stabilities, settleDelay.Seconds(), maxHintSettle.Seconds())
		return err
	})
	if err != nil {
		return err
	}
	Notify(ctx, pool, HintNotify)
	return nil
}

// enqueueCatchUpScan queues one scheduled-mode catch-up scan without touching
// any existing waiting scan or its --gone confirmations.
func enqueueCatchUpScan(ctx context.Context, pool *pgxpool.Pool) (queued bool, err error) {
	tag, err := pool.Exec(ctx, `INSERT INTO scans (trigger) VALUES ($1)
		ON CONFLICT (state) WHERE state = 'waiting' DO NOTHING`, onSchedule)
	if err != nil {
		return false, err
	}
	queued = tag.RowsAffected() > 0
	if queued {
		Notify(ctx, pool, ScanNotify)
	}
	return queued, nil
}

// clearHandledHints removes only hints that were last seen strictly before the
// finished full scan started, so hints arriving mid-scan are never lost.
func clearHandledHints(ctx context.Context, tx pgx.Tx, scanID int64) error {
	_, err := tx.Exec(ctx, `DELETE FROM scan_hints
		WHERE last_seen_at < (SELECT started_at FROM scans WHERE id = $1)`, scanID)
	return err
}

func deleteHintIfUnchanged(ctx context.Context, pool *pgxpool.Pool, h hintRow) error {
	_, err := pool.Exec(ctx, `DELETE FROM scan_hints
		WHERE location = $1 AND folder = $2 AND last_seen_at <= $3`,
		h.location, h.folder, h.lastSeenAt)
	return err
}

func deleteHintTx(ctx context.Context, tx pgx.Tx, h hintRow) error {
	_, err := tx.Exec(ctx, `DELETE FROM scan_hints
		WHERE location = $1 AND folder = $2 AND last_seen_at <= $3`,
		h.location, h.folder, h.lastSeenAt)
	return err
}

// requeueHintUnstable records the latest observed file snapshot and backs off
// the hint unless a newer or non-stability hint superseded it meanwhile.
func requeueHintUnstable(ctx context.Context, pool *pgxpool.Pool, h hintRow, observed map[string]observedFile, backoff time.Duration) error {
	encoded, err := json.Marshal(observed)
	if err != nil {
		return err
	}
	_, err = pool.Exec(ctx, `UPDATE scan_hints
		SET observed = $4::jsonb, attempts = attempts + 1,
			settle_after = clock_timestamp() + make_interval(secs => $5)
		WHERE location = $1 AND folder = $2 AND last_seen_at <= $3 AND needs_stability`,
		h.location, h.folder, h.lastSeenAt, encoded, backoff.Seconds())
	return err
}

func claimDueHints(ctx context.Context, pool *pgxpool.Pool, limit int) (hints []hintRow, hasReconcile bool, overLimit bool, err error) {
	var running bool
	if err := pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM scans WHERE state = 'running')").Scan(&running); err != nil {
		return nil, false, false, err
	}
	if running {
		return nil, false, false, nil
	}
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM scan_hints WHERE kind = 'reconcile' AND settle_after <= clock_timestamp())`).Scan(&hasReconcile); err != nil {
		return nil, false, false, err
	}
	if hasReconcile {
		return nil, true, false, nil
	}
	rows, err := pool.Query(ctx, `SELECT location, folder, kind, needs_stability, attempts, observed, first_seen_at, last_seen_at
		FROM scan_hints
		WHERE kind = 'folder' AND settle_after <= clock_timestamp()
		ORDER BY settle_after, first_seen_at, location, folder
		LIMIT $1`, limit+1)
	if err != nil {
		return nil, false, false, err
	}
	defer rows.Close()
	for rows.Next() {
		var h hintRow
		var raw []byte
		if err := rows.Scan(&h.location, &h.folder, &h.kind, &h.needsStability, &h.attempts, &raw, &h.firstSeenAt, &h.lastSeenAt); err != nil {
			return nil, false, false, err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &h.observed); err != nil {
				h.observed = nil
			}
		}
		hints = append(hints, h)
	}
	if err := rows.Err(); err != nil {
		return nil, false, false, err
	}
	if len(hints) > limit {
		overLimit = true
		hints = hints[:limit]
	}
	return hints, false, overLimit, nil
}
