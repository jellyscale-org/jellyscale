package collection

import (
	"cmp"
	"context"
	"encoding/json"
	"io/fs"
	"log/slog"
	"path"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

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
	DefaultHintSettle = 1500 * time.Millisecond
	// DefaultMinStabilityInterval is the minimum real time between two
	// observations of a create-only file before treating it as stable.
	DefaultMinStabilityInterval = 1500 * time.Millisecond
	// maxHintSettle bounds coalescing at first_seen_at + 30s so continuous
	// incoming events cannot starve a folder indefinitely.
	maxHintSettle = 30 * time.Second
	// hintCapLock serializes bounded hint-queue capacity checks across replicas.
	hintCapLock int64 = 730303
	// MaxHintFolderBytes keeps scan_hints primary-key rows well below
	// Postgres's btree index entry limit (~2704 bytes).
	MaxHintFolderBytes = 2000
	maxHintFolderBytes = MaxHintFolderBytes
	// defaultMaxTargetedBatch is the largest dirty-folder batch drained in one
	// pass before promoting to a scheduled catch-up scan (when scheduled scans
	// are enabled).
	defaultMaxTargetedBatch = 100
)

// HintQueueFullError reports that adding new folder hints would exceed the
// durable pending scan_hints queue cap (per location or globally).
type HintQueueFullError struct {
	Scope      string // "location" or "global"
	RetryAfter time.Duration
}

func (e *HintQueueFullError) Error() string {
	return "scan_hints pending queue limit reached (" + e.Scope + ")"
}

var defaultStabilityBackoffs = []time.Duration{
	1500 * time.Millisecond,
	5 * time.Second,
	15 * time.Second,
	30 * time.Second,
}

var defaultExternalRetryBackoffs = []time.Duration{
	2 * time.Second,
	5 * time.Second,
	10 * time.Second,
	20 * time.Second,
}

// Hint is an untrusted, lossy signal that a folder in a location may have
// changed. Workers always inspect authoritative storage before writing.
type Hint struct {
	Location       string
	Folder         string
	Kind           string              // HintFolder (default when empty) or HintReconcile.
	NeedsStability bool                // True for create-only events whose file may still be writing.
	External       bool                // True for hints from a remote watcher (enables bounded visibility retries).
	OpenFiles      []string            // Non-nil authoritative list of open 1-link basenames directly in Folder; nil preserves existing open flags.
	DescendantOpen map[string][]string // Optional map of descendant raw folder -> open 1-link basenames (used when Folder lists recursively).
}

type observedFile struct {
	Size     int64     `json:"size"`
	ETag     string    `json:"etag"`
	SeenAt   time.Time `json:"seen_at"`
	Attempts int       `json:"attempts,omitempty"`
	Pending  bool      `json:"pending,omitempty"`
	Open     bool      `json:"open,omitempty"`
}

// openFileExpiry bounds how long a persisted open-file marker suppresses
// targeted inspection if a watcher dies before reporting close.
const openFileExpiry = 10 * time.Minute

type hintRow struct {
	location       string
	folder         string
	kind           string
	needsStability bool
	external       bool
	attempts       int
	observed       map[string]observedFile
	firstSeenAt    time.Time
	lastSeenAt     time.Time
}

// normalizeHintFolder cleans a hinted folder path relative to the location root,
// returning "" for the root, folding disc subfolders (BDMV/VIDEO_TS and below)
// up to the disc folder, and folding extras subfolders below the first level up
// to their parent title folder so targeted inspection classifies them the same
// way a full scan does.
func normalizeHintFolder(folder string) (string, bool) {
	if !utf8.ValidString(folder) || strings.ContainsRune(folder, 0) {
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
	if !fs.ValidPath(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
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
	// Match listing.go: an extras folder at the location root (i == 0) is not
	// treated as an extras subfolder.
	for i := 1; i < len(parts); i++ {
		if isExtrasFolder(parts[i]) {
			return path.Join(parts[:i]...), true
		}
	}
	return cleaned, true
}

// cleanRawHintFolder validates and cleans a relative folder path without
// folding disc or extras subfolders, so open-file markers stay keyed by their
// real storage paths.
func cleanRawHintFolder(folder string) (string, bool) {
	if !utf8.ValidString(folder) || strings.ContainsRune(folder, 0) {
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
	if !fs.ValidPath(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", false
	}
	return cleaned, true
}

// openMarkerFolders returns normFolder, all of its non-empty ancestor folders,
// and rawFolder if it differs, so open-file updates reach any existing parent
// hint row whose recursive listing covers rawFolder without inserting rows.
func openMarkerFolders(normFolder, rawFolder string) []string {
	if normFolder == "" && rawFolder == "" {
		return []string{""}
	}
	var folders []string
	for cur := normFolder; cur != "" && cur != "."; {
		folders = append(folders, cur)
		parent := path.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if rawFolder != "" && !slices.Contains(folders, rawFolder) {
		folders = append(folders, rawFolder)
	}
	return folders
}

// updateOpenMarkersTx replaces open-file markers on existing scan_hints rows
// matching folders ONLY for entries whose direct parent directory equals
// rawFolder, leaving open markers from sibling/parent/child directories and
// non-open entries intact.
func updateOpenMarkersTx(ctx context.Context, tx pgx.Tx, location string, folders []string, rawFolder string, openFiles []string, dbNow time.Time, bumpLastSeen bool) error {
	openMap := make(map[string]observedFile, len(openFiles))
	for _, name := range openFiles {
		if name == "" {
			continue
		}
		openMap[path.Join(rawFolder, name)] = observedFile{Open: true, SeenAt: dbNow}
	}
	encoded, err := json.Marshal(openMap)
	if err != nil {
		return err
	}
	if bumpLastSeen {
		_, err = tx.Exec(ctx, `UPDATE scan_hints
			SET observed = COALESCE((
				SELECT jsonb_object_agg(k, v)
				FROM jsonb_each(COALESCE(observed, '{}'::jsonb)) AS e(k, v)
				WHERE COALESCE((v->>'open')::boolean, false) = false
					OR (CASE WHEN strpos(k, '/') = 0 THEN '' ELSE regexp_replace(k, '/[^/]*$', '') END) <> $4
			), '{}'::jsonb) || $5::jsonb,
			last_seen_at = GREATEST(last_seen_at, $6)
			WHERE location = $1 AND folder = ANY($2) AND kind = $3`,
			location, folders, HintFolder, rawFolder, encoded, dbNow)
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE scan_hints
		SET observed = COALESCE((
			SELECT jsonb_object_agg(k, v)
			FROM jsonb_each(COALESCE(observed, '{}'::jsonb)) AS e(k, v)
			WHERE COALESCE((v->>'open')::boolean, false) = false
				OR (CASE WHEN strpos(k, '/') = 0 THEN '' ELSE regexp_replace(k, '/[^/]*$', '') END) <> $4
		), '{}'::jsonb) || $5::jsonb
		WHERE location = $1 AND folder = ANY($2) AND kind = $3`,
		location, folders, HintFolder, rawFolder, encoded)
	return err
}

// MarkOpenFiles updates open-file markers on existing folder hints (the folder
// itself and its non-empty ancestors) without creating a new hint row
// (preserving zero hints for solo open copies), and bumps last_seen_at so an
// in-flight targeted inspection supersedes cleanly instead of committing a
// newly opened file.
func MarkOpenFiles(ctx context.Context, pool *pgxpool.Pool, location, folder string, openFiles []string) error {
	if pool == nil || location == "" || !utf8.ValidString(location) || len(location) > maxHintFolderBytes {
		return nil
	}
	rawFolder, ok := cleanRawHintFolder(folder)
	if !ok || len(rawFolder) > maxHintFolderBytes {
		return nil
	}
	normFolder, ok := normalizeHintFolder(folder)
	if !ok || len(normFolder) > maxHintFolderBytes {
		return nil
	}
	folders := openMarkerFolders(normFolder, rawFolder)
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var dbNow time.Time
		if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&dbNow); err != nil {
			return err
		}
		return updateOpenMarkersTx(ctx, tx, location, folders, rawFolder, openFiles, dbNow, true)
	})
}

// AddHint durably enqueues one discovery hint and sends a best-effort wakeup
// notification after commit.
func AddHint(ctx context.Context, pool *pgxpool.Pool, hint Hint) error {
	return AddHints(ctx, pool, []Hint{hint})
}

// AddHints durably enqueues and coalesces valid discovery hints in one
// transaction, dropping invalid entries with a warning log, then sends a
// best-effort wakeup notification after commit.
func AddHints(ctx context.Context, pool *pgxpool.Pool, hints []Hint) error {
	return addHints(ctx, pool, hints, DefaultHintSettle, 0, 0)
}

// AddHintsBounded durably enqueues and coalesces discovery hints while
// enforcing durable per-location and global caps on distinct pending folder
// rows inside the same transaction. Coalescing updates to existing rows do not
// count against the cap. Zero disables the respective cap.
func AddHintsBounded(ctx context.Context, pool *pgxpool.Pool, hints []Hint, maxPerLocation, maxGlobal int) error {
	return addHints(ctx, pool, hints, DefaultHintSettle, maxPerLocation, maxGlobal)
}

func addHints(ctx context.Context, pool *pgxpool.Pool, hints []Hint, settleDelay time.Duration, maxPerLocation, maxGlobal int) error {
	if len(hints) == 0 {
		return nil
	}
	if settleDelay < 0 {
		settleDelay = 0
	}
	type hintKey struct{ location, folder, kind string }
	merged := make(map[hintKey]Hint, len(hints))
	openScopes := make(map[hintKey]map[string][]string, len(hints))
	keys := make([]hintKey, 0, len(hints))
	recordOpen := func(key hintKey, raw string, files []string) {
		if openScopes[key] == nil {
			openScopes[key] = make(map[string][]string)
		}
		openScopes[key][raw] = files
	}
	for _, h := range hints {
		if h.Location == "" || !utf8.ValidString(h.Location) || len(h.Location) > maxHintFolderBytes {
			slog.Warn("dropping discovery hint with invalid location", "location", h.Location, "folder", h.Folder)
			continue
		}
		kind := h.Kind
		if kind == "" {
			kind = HintFolder
		}
		if kind != HintFolder && kind != HintReconcile {
			slog.Warn("dropping discovery hint with unknown kind", "location", h.Location, "folder", h.Folder, "kind", kind)
			continue
		}
		folder := ""
		rawFolder := ""
		if kind == HintFolder {
			var ok bool
			rawFolder, ok = cleanRawHintFolder(h.Folder)
			if !ok {
				slog.Warn("dropping discovery hint with invalid folder", "location", h.Location, "folder", h.Folder)
				continue
			}
			folder, ok = normalizeHintFolder(h.Folder)
			if !ok {
				slog.Warn("dropping discovery hint with invalid folder", "location", h.Location, "folder", h.Folder)
				continue
			}
			if len(folder) > maxHintFolderBytes || len(rawFolder) > maxHintFolderBytes {
				slog.Warn("dropping discovery hint whose folder path exceeds index key limit", "location", h.Location, "folder_bytes", max(len(folder), len(rawFolder)))
				continue
			}
		}
		key := hintKey{h.Location, folder, kind}
		if kind == HintFolder {
			if h.OpenFiles != nil {
				recordOpen(key, rawFolder, h.OpenFiles)
			}
			for sub, files := range h.DescendantOpen {
				if cleanSub, ok := cleanRawHintFolder(sub); ok && len(cleanSub) <= maxHintFolderBytes {
					recordOpen(key, cleanSub, files)
				}
			}
		}
		if prev, exists := merged[key]; exists {
			if kind == HintFolder {
				prev.NeedsStability = prev.NeedsStability || h.NeedsStability
				prev.External = prev.External || h.External
			}
			merged[key] = prev
			continue
		}
		if kind == HintReconcile {
			h.NeedsStability = false
			h.External = false
		}
		h.Folder = folder
		h.Kind = kind
		merged[key] = h
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil
	}
	// Deterministic ordering avoids deadlocks under concurrent batch upserts.
	slices.SortFunc(keys, func(a, b hintKey) int {
		return cmp.Or(cmp.Compare(a.location, b.location), cmp.Compare(a.folder, b.folder), cmp.Compare(a.kind, b.kind))
	})
	locations := make([]string, len(keys))
	folders := make([]string, len(keys))
	kinds := make([]string, len(keys))
	stabilities := make([]bool, len(keys))
	externals := make([]bool, len(keys))
	for i, key := range keys {
		h := merged[key]
		locations[i] = h.Location
		folders[i] = h.Folder
		kinds[i] = h.Kind
		stabilities[i] = h.NeedsStability
		externals[i] = h.External
	}
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if maxPerLocation > 0 || maxGlobal > 0 {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", hintCapLock); err != nil {
				return err
			}
			// Only folder rows that do not already exist grow the queue.
			var folderLocs, folderFlds []string
			for _, key := range keys {
				if key.kind == HintFolder {
					folderLocs = append(folderLocs, key.location)
					folderFlds = append(folderFlds, key.folder)
				}
			}
			if len(folderLocs) > 0 {
				existing := make(map[hintKey]struct{}, len(folderLocs))
				rows, err := tx.Query(ctx, `SELECT s.location, s.folder
					FROM scan_hints s
					JOIN unnest($1::text[], $2::text[]) AS inc(loc, fld)
						ON s.location = inc.loc AND s.folder = inc.fld AND s.kind = $3`,
					folderLocs, folderFlds, HintFolder)
				if err != nil {
					return err
				}
				for rows.Next() {
					var loc, fld string
					if err := rows.Scan(&loc, &fld); err != nil {
						rows.Close()
						return err
					}
					existing[hintKey{loc, fld, HintFolder}] = struct{}{}
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
				newByLoc := map[string]int{}
				newTotal := 0
				for _, key := range keys {
					if key.kind != HintFolder {
						continue
					}
					if _, exists := existing[key]; exists {
						continue
					}
					newByLoc[key.location]++
					newTotal++
				}
				if newTotal > 0 {
					if maxPerLocation > 0 {
						checkLocs := make([]string, 0, len(newByLoc))
						for loc := range newByLoc {
							checkLocs = append(checkLocs, loc)
						}
						slices.Sort(checkLocs)
						for _, loc := range checkLocs {
							var current int
							if err := tx.QueryRow(ctx, `SELECT count(*) FROM scan_hints WHERE kind = $1 AND location = $2`, HintFolder, loc).Scan(&current); err != nil {
								return err
							}
							if current+newByLoc[loc] > maxPerLocation {
								return &HintQueueFullError{Scope: "location", RetryAfter: 5 * time.Second}
							}
						}
					}
					if maxGlobal > 0 {
						var currentTotal int
						if err := tx.QueryRow(ctx, `SELECT count(*) FROM scan_hints WHERE kind = $1`, HintFolder).Scan(&currentTotal); err != nil {
							return err
						}
						if currentTotal+newTotal > maxGlobal {
							return &HintQueueFullError{Scope: "global", RetryAfter: 5 * time.Second}
						}
					}
				}
			}
		}
		// Preserve needs_stability and external with OR so a sibling close
		// event never clears stability checking or remote retry eligibility.
		// Keep observed so per-file pending checks also survive, cap
		// settle_after at first_seen_at + maxHintSettle on close events, reset
		// attempts when a fresh external hint arrives for a row that already
		// spent retries (outside pending stability checks), and do not reset
		// attempts for non-external error backoff.
		_, err := tx.Exec(ctx, `INSERT INTO scan_hints (location, folder, kind, needs_stability, external, first_seen_at, last_seen_at, settle_after)
			SELECT loc, fld, knd, stab, ext, clock_timestamp(), clock_timestamp(), clock_timestamp() + make_interval(secs => $6)
			FROM unnest($1::text[], $2::text[], $3::text[], $4::bool[], $5::bool[]) AS incoming(loc, fld, knd, stab, ext)
			ON CONFLICT (location, folder, kind) DO UPDATE SET
				needs_stability = CASE
					WHEN scan_hints.kind = 'reconcile' THEN false
					ELSE scan_hints.needs_stability OR excluded.needs_stability
				END,
				external = CASE
					WHEN scan_hints.kind = 'reconcile' THEN false
					ELSE scan_hints.external OR excluded.external
				END,
				attempts = CASE
					WHEN scan_hints.kind = 'folder' AND scan_hints.needs_stability AND NOT excluded.needs_stability AND jsonb_path_exists(scan_hints.observed, '$.*.pending ? (@ == true)') THEN 0
					WHEN scan_hints.kind = 'folder' AND excluded.external AND scan_hints.attempts > 0 AND NOT jsonb_path_exists(COALESCE(scan_hints.observed, '{}'::jsonb), '$.*.pending ? (@ == true)') THEN 0
					ELSE scan_hints.attempts
				END,
				last_seen_at = GREATEST(scan_hints.last_seen_at, excluded.last_seen_at),
				settle_after = CASE
					WHEN scan_hints.kind = 'reconcile' THEN LEAST(scan_hints.settle_after, excluded.settle_after)
					WHEN scan_hints.needs_stability AND NOT excluded.needs_stability AND jsonb_path_exists(scan_hints.observed, '$.*.pending ? (@ == true)') THEN
						LEAST(excluded.settle_after, scan_hints.first_seen_at + make_interval(secs => $7))
					WHEN scan_hints.attempts > 0 THEN GREATEST(scan_hints.settle_after, LEAST(excluded.settle_after, scan_hints.first_seen_at + make_interval(secs => $7)))
					ELSE LEAST(GREATEST(scan_hints.settle_after, excluded.settle_after), scan_hints.first_seen_at + make_interval(secs => $7))
				END`,
			locations, folders, kinds, stabilities, externals, settleDelay.Seconds(), maxHintSettle.Seconds())
		if err != nil {
			return err
		}
		var dbNow time.Time
		needNow := false
		for _, key := range keys {
			if len(openScopes[key]) > 0 {
				needNow = true
				break
			}
		}
		if needNow {
			if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&dbNow); err != nil {
				return err
			}
		}
		for _, key := range keys {
			scopes := openScopes[key]
			if len(scopes) == 0 {
				continue
			}
			rawFolders := make([]string, 0, len(scopes))
			for raw := range scopes {
				rawFolders = append(rawFolders, raw)
			}
			slices.Sort(rawFolders)
			for _, raw := range rawFolders {
				if err := updateOpenMarkersTx(ctx, tx, key.location, openMarkerFolders(key.folder, raw), raw, scopes[raw], dbNow, false); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	Notify(ctx, pool, HintNotify)
	return nil
}

// clearHandledHints removes only hints that were last seen strictly before the
// finished full scan started, AND only for locations that answered and folders
// the scan actually read without error.
func clearHandledHints(ctx context.Context, tx pgx.Tx, scanID int64, found *listing) error {
	var answered []string
	for loc, ok := range found.answered {
		if ok {
			answered = append(answered, loc)
		}
	}
	if len(answered) == 0 {
		return nil
	}
	unreadFolders := map[string][]string{}
	for _, f := range found.unreadFiles {
		unreadFolders[f.Location] = append(unreadFolders[f.Location], folderOf(f.Key))
	}
	rows, err := tx.Query(ctx, `SELECT location, folder, kind FROM scan_hints
		WHERE last_seen_at < (SELECT started_at FROM scans WHERE id = $1)
			AND location = ANY($2::text[])`, scanID, answered)
	if err != nil {
		return err
	}
	type candidate struct{ location, folder, kind string }
	var toDelete []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.location, &c.folder, &c.kind); err != nil {
			rows.Close()
			return err
		}
		if c.kind == HintReconcile {
			// A finished full scan of an answering location satisfies its
			// reconcile hint even if individual files or subfolders inside it
			// (such as ext4 lost+found or mode-000 entries) were unreadable;
			// otherwise a permanent unreadable entry loops catch-up scans every
			// minute.
			toDelete = append(toDelete, c)
			continue
		}
		blocked := false
		for _, skip := range found.unreadable[c.location] {
			if c.folder == skip || (c.folder != "" && (within(c.folder, skip) || within(skip, c.folder))) || skip == "" {
				blocked = true
				break
			}
		}
		if !blocked {
			for _, uf := range unreadFolders[c.location] {
				if c.folder == uf || (c.folder != "" && (within(c.folder, uf) || within(uf, c.folder))) {
					blocked = true
					break
				}
			}
		}
		if !blocked {
			toDelete = append(toDelete, c)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(toDelete) == 0 {
		return nil
	}
	locs := make([]string, len(toDelete))
	flds := make([]string, len(toDelete))
	knds := make([]string, len(toDelete))
	for i, c := range toDelete {
		locs[i], flds[i], knds[i] = c.location, c.folder, c.kind
	}
	_, err = tx.Exec(ctx, `DELETE FROM scan_hints s
		USING unnest($2::text[], $3::text[], $4::text[]) AS del(loc, fld, knd)
		WHERE s.location = del.loc AND s.folder = del.fld AND s.kind = del.knd
			AND s.last_seen_at < (SELECT started_at FROM scans WHERE id = $1)`,
		scanID, locs, flds, knds)
	return err
}

func deleteHintIfUnchanged(ctx context.Context, pool *pgxpool.Pool, h hintRow, worker string) error {
	_, err := pool.Exec(ctx, `DELETE FROM scan_hints
		WHERE location = $1 AND folder = $2 AND kind = $3 AND last_seen_at <= $4
			AND (worker IS NULL OR worker = $5)`,
		h.location, h.folder, h.kind, h.lastSeenAt, worker)
	return err
}

func deleteHintTx(ctx context.Context, tx pgx.Tx, h hintRow) error {
	_, err := tx.Exec(ctx, `DELETE FROM scan_hints
		WHERE location = $1 AND folder = $2 AND kind = $3`,
		h.location, h.folder, h.kind)
	return err
}

// releaseHintLease drops this worker's lease so another loop or worker can
// immediately retry the hint once the scan finishes or disagreement clears.
func releaseHintLease(ctx context.Context, pool *pgxpool.Pool, h hintRow, worker string) {
	_, err := pool.Exec(ctx, `UPDATE scan_hints SET worker = NULL, lease_expires_at = NULL
		WHERE location = $1 AND folder = $2 AND kind = $3 AND worker = $4`,
		h.location, h.folder, h.kind, worker)
	if err != nil && ctx.Err() == nil {
		slog.Warn("releasing scan hint lease failed", "location", h.location, "folder", h.folder, "error", err)
	}
}

// requeueHintPending persists per-file pending stability snapshots and backs
// off settle_after without overwriting a newer hint.
func requeueHintPending(ctx context.Context, tx pgx.Tx, h hintRow, observed map[string]observedFile, backoff time.Duration, maxAttempts int) error {
	encoded, err := json.Marshal(observed)
	if err != nil {
		return err
	}
	if len(observed) == 0 {
		encoded = nil
	}
	_, err = tx.Exec(ctx, `UPDATE scan_hints
		SET observed = $4::jsonb, attempts = $5, worker = NULL, lease_expires_at = NULL,
			settle_after = clock_timestamp() + make_interval(secs => $6)
		WHERE location = $1 AND folder = $2 AND kind = $3`,
		h.location, h.folder, h.kind, encoded, maxAttempts, backoff.Seconds())
	return err
}

// requeueHintFailed backs off a hint after a transient or persistent failure so
// newer healthy hints are never starved.
func requeueHintFailed(ctx context.Context, pool *pgxpool.Pool, h hintRow, worker string, observed map[string]observedFile, backoff time.Duration) error {
	var encoded []byte
	if len(observed) > 0 {
		var err error
		if encoded, err = json.Marshal(observed); err != nil {
			return err
		}
	}
	tag, err := pool.Exec(ctx, `UPDATE scan_hints
		SET attempts = attempts + 1,
			observed = COALESCE($5::jsonb, observed),
			worker = NULL,
			lease_expires_at = NULL,
			settle_after = clock_timestamp() + make_interval(secs => $6)
		WHERE location = $1 AND folder = $2 AND kind = $3 AND last_seen_at <= $4
			AND (worker IS NULL OR worker = $7)`,
		h.location, h.folder, h.kind, h.lastSeenAt, encoded, backoff.Seconds(), worker)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		releaseHintLease(ctx, pool, h, worker)
	}
	return nil
}

func claimDueHints(ctx context.Context, pool *pgxpool.Pool, worker string, limit int) (hints []hintRow, err error) {
	rows, err := pool.Query(ctx, `WITH picked AS (
			SELECT location, folder, kind
			FROM scan_hints
			WHERE kind = 'folder' AND settle_after <= clock_timestamp()
				AND (lease_expires_at IS NULL OR lease_expires_at < clock_timestamp())
			ORDER BY settle_after, first_seen_at, location, folder, kind
			LIMIT $1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE scan_hints s
		SET worker = $2, lease_expires_at = clock_timestamp() + make_interval(secs => $3)
		FROM picked
		WHERE s.location = picked.location AND s.folder = picked.folder AND s.kind = picked.kind
		RETURNING s.location, s.folder, s.kind, s.needs_stability, s.external, s.attempts, s.observed, s.first_seen_at, s.last_seen_at`,
		limit, worker, leaseTime.Seconds())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var h hintRow
		var raw []byte
		if err := rows.Scan(&h.location, &h.folder, &h.kind, &h.needsStability, &h.external, &h.attempts, &raw, &h.firstSeenAt, &h.lastSeenAt); err != nil {
			return nil, err
		}
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &h.observed); err != nil {
				h.observed = nil
			}
		}
		hints = append(hints, h)
	}
	return hints, rows.Err()
}
