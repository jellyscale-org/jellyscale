package collection

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
)

// scanSerializeLock serializes full-scan claims against targeted folder commits
// so neither interleaves with the other's catalogue writes.
const scanSerializeLock int64 = 730302

// maxTransientHoldAttempts bounds how many retries a transient read fault on a
// sibling file holds back creating a brand-new film or show title.
const maxTransientHoldAttempts = 3

// reconcileMinInterval rate-limits watcher-triggered catch-up scans so they
// run promptly instead of waiting up to a full scheduled scan interval.
const reconcileMinInterval = time.Minute

var (
	errScanRunning    = errors.New("a full scan is running")
	errHintSuperseded = errors.New("hint was superseded or deleted before commit")
)

func (scanner *Scanner) maxTargetedBatch() int {
	if scanner.MaxTargetedBatch > 0 {
		return scanner.MaxTargetedBatch
	}
	return defaultMaxTargetedBatch
}

func (scanner *Scanner) minStabilityInterval() time.Duration {
	if scanner.MinStabilityInterval > 0 {
		return scanner.MinStabilityInterval
	}
	return DefaultMinStabilityInterval
}

func (scanner *Scanner) stabilityBackoff(attempts int) time.Duration {
	schedule := scanner.StabilityBackoffs
	if len(schedule) == 0 {
		schedule = defaultStabilityBackoffs
	}
	if attempts < 0 {
		attempts = 0
	}
	if attempts >= len(schedule) {
		return schedule[len(schedule)-1]
	}
	return schedule[attempts]
}

func (scanner *Scanner) externalRetrySchedule() []time.Duration {
	if len(scanner.ExternalRetryBackoffs) > 0 {
		return scanner.ExternalRetryBackoffs
	}
	return defaultExternalRetryBackoffs
}

func (scanner *Scanner) maxExternalVisibilityRetries() int {
	return len(scanner.externalRetrySchedule())
}

func (scanner *Scanner) externalRetryBackoff(attempts int) time.Duration {
	schedule := scanner.externalRetrySchedule()
	if attempts < 0 {
		attempts = 0
	}
	if attempts >= len(schedule) {
		return schedule[len(schedule)-1]
	}
	return schedule[attempts]
}

func (scanner *Scanner) locationStore(name string) (Files, bool) {
	for _, loc := range scanner.Locations {
		if loc.Name == name {
			return loc.Files, true
		}
	}
	return nil, false
}

func (scanner *Scanner) nowTime(ctx context.Context) (time.Time, error) {
	if scanner.Now != nil {
		return scanner.Now(), nil
	}
	var now time.Time
	err := scanner.Pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&now)
	return now, err
}

func (scanner *Scanner) checkDisagree(ctx context.Context) (bool, error) {
	if scanner.Disagree == nil {
		return false, nil
	}
	var disagree bool
	err := pgx.BeginFunc(ctx, scanner.Pool, func(tx pgx.Tx) error {
		var e error
		disagree, e = scanner.Disagree(ctx, tx)
		return e
	})
	return disagree, err
}

func isDefinitiveStoreError(err error) bool {
	return errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrBadKey)
}

func logDeferred(location, key, reason string) {
	slog.Info("deferring file to full reconciliation", "location", location, "key", key, "reason", reason)
}

// runHints drains due scan_hints without enumerating the whole library. It
// returns queuedScan=true when it promoted a reconcile hint or >maxBatch batch
// to a paced scheduled catch-up scan, and didWork=true when it made forward
// progress.
func (scanner *Scanner) runHints(ctx context.Context) (didWork bool, queuedScan bool, err error) {
	limit := scanner.maxTargetedBatch()
	var running bool
	if err := scanner.Pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM scans WHERE state = 'running')").Scan(&running); err != nil {
		return false, false, err
	}
	if running {
		return false, false, nil
	}
	var anyDue bool
	if err := scanner.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM scan_hints WHERE settle_after <= clock_timestamp())`).Scan(&anyDue); err != nil {
		return false, false, err
	}
	if !anyDue {
		return false, false, nil
	}

	// Check worker location agreement only when hints are actually due, and
	// throttle the warning to blockedEvery so rolling upgrades stay quiet.
	disagree, err := scanner.checkDisagree(ctx)
	if err != nil {
		return false, false, err
	}
	if disagree {
		if time.Since(scanner.saidHintsBlocked) >= blockedEvery {
			scanner.saidHintsBlocked = time.Now()
			slog.Warn("deferring scan hints: running workers declare different films locations")
		}
		return false, false, nil
	}

	var hasReconcile bool
	if err := scanner.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM scan_hints WHERE kind = 'reconcile' AND settle_after <= clock_timestamp())`).Scan(&hasReconcile); err != nil {
		return false, false, err
	}
	if hasReconcile {
		if scanner.Interval > 0 {
			queued, _, err := queueScheduled(ctx, scanner.Pool, min(scanner.Interval, reconcileMinInterval))
			if err != nil {
				return false, false, err
			}
			if queued {
				return true, true, nil
			}
			// Paced or already waiting: fall through to drain due folder hints
			// instead of stalling targeted discovery behind the reconcile hint.
		} else {
			slog.Warn("ignoring reconcile hint because scheduled scans are disabled; request a manual scan if full reconciliation is needed")
			if _, err := scanner.Pool.Exec(ctx, "DELETE FROM scan_hints WHERE kind = 'reconcile' AND settle_after <= clock_timestamp()"); err != nil {
				return false, false, err
			}
		}
	}
	if scanner.Interval > 0 {
		var localDueCount, totalDueCount int
		if err := scanner.Pool.QueryRow(ctx, `SELECT
				(SELECT count(*) FROM (
					SELECT 1 FROM scan_hints WHERE kind = 'folder' AND NOT external AND settle_after <= clock_timestamp() LIMIT $1
				) AS local_due),
				(SELECT count(*) FROM (
					SELECT 1 FROM scan_hints WHERE kind = 'folder' AND settle_after <= clock_timestamp() LIMIT $1
				) AS total_due)`, limit+1).Scan(&localDueCount, &totalDueCount); err != nil {
			return false, false, err
		}
		if totalDueCount > limit {
			pace := scanner.Interval
			if localDueCount <= limit {
				// External hints pushed the batch past limit: never promote
				// faster than the remote catch-up cooldown.
				pace = max(scanner.Interval, DefaultRemoteCatchUpCooldown)
			}
			queued, _, err := queueScheduled(ctx, scanner.Pool, pace)
			if err != nil {
				return false, false, err
			}
			if queued {
				return true, true, nil
			}
			// Paced or already waiting: fall through to drain a bounded batch.
		}
	}

	hints, err := claimDueHints(ctx, scanner.Pool, scanner.Worker, limit)
	if err != nil {
		return false, false, err
	}
	if len(hints) == 0 {
		return false, false, nil
	}
	var needRead bool
	for _, h := range hints {
		if ctx.Err() != nil {
			releaseHintLease(context.WithoutCancel(ctx), scanner.Pool, h, scanner.Worker)
			return didWork, false, ctx.Err()
		}
		progressed, wakeRead, err := scanner.inspectHint(ctx, h)
		if errors.Is(err, errScanRunning) || errors.Is(err, errDisagreement) {
			releaseHintLease(ctx, scanner.Pool, h, scanner.Worker)
			break
		}
		if errors.Is(err, errHintSuperseded) {
			releaseHintLease(ctx, scanner.Pool, h, scanner.Worker)
			continue
		}
		if err != nil {
			slog.Warn("targeted folder inspection failed; backing off hint",
				"location", h.location, "folder", h.folder, "error", err)
			_ = requeueHintFailed(ctx, scanner.Pool, h, scanner.Worker, nil, scanner.stabilityBackoff(h.attempts))
			continue
		}
		didWork = didWork || progressed
		needRead = needRead || wakeRead
	}
	if needRead {
		Notify(ctx, scanner.Pool, ReadNotify)
	}
	return didWork, false, nil
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

func isBesideCandidate(key string) bool {
	return library.BesideKind(key) != "" || strings.EqualFold(path.Ext(key), ".sub")
}

// stabilitySnapshot records the size and version of every non-empty,
// media-relevant, non-dot object in a listing. Zero-byte files are excluded so
// an empty sibling (such as a 0-byte poster) never blocks complete videos.
func stabilitySnapshot(objects []store.Object) map[string]observedFile {
	snap := map[string]observedFile{}
	for _, obj := range objects {
		if obj.Size == 0 || hasDotPart(obj.Key) {
			continue
		}
		if !isVideo(obj.Key) && !isImage(obj.Key) && !isBesideCandidate(obj.Key) {
			continue
		}
		snap[obj.Key] = observedFile{Size: obj.Size, ETag: obj.ETag}
	}
	return snap
}

func snapshotStable(prev, curr map[string]observedFile) bool {
	if len(prev) == 0 || len(curr) == 0 {
		return false
	}
	for key, now := range curr {
		before, ok := prev[key]
		if !ok || before.Size != now.Size || before.ETag != now.ETag || now.Size == 0 {
			return false
		}
	}
	return true
}

func (scanner *Scanner) confirmStat(ctx context.Context, files store.Store, f *foundFile) (stable bool, updated map[string]observedFile, err error) {
	if f.Disc {
		for _, stream := range f.Streams {
			st, err := files.Stat(ctx, stream.Key)
			if err != nil {
				return false, nil, err
			}
			if st.Size != stream.Size || st.ETag != stream.ETag || st.Size == 0 {
				return false, map[string]observedFile{stream.Key: {Size: st.Size, ETag: st.ETag}}, nil
			}
		}
		return true, nil, nil
	}
	st, err := files.Stat(ctx, f.Key)
	if err != nil {
		return false, nil, err
	}
	if st.Size != f.Size || st.ETag != f.Token || st.Size == 0 {
		return false, map[string]observedFile{f.Key: {Size: st.Size, ETag: st.ETag}}, nil
	}
	return true, nil, nil
}

type measuredWide struct {
	width, height int
	ok            bool
}

type pictureStatus struct {
	exists bool
	err    error
}

// filterRootOnly restricts root-folder hints to direct root-level entries so a
// root hint never recursively sweeps up unhinted subfolders.
func filterRootOnly(objects []store.Object, skipped []store.Skipped) ([]store.Object, []store.Skipped) {
	rootObjs := make([]store.Object, 0, len(objects))
	for _, obj := range objects {
		if !strings.Contains(obj.Key, "/") {
			rootObjs = append(rootObjs, obj)
		}
	}
	rootSkipped := make([]store.Skipped, 0, len(skipped))
	for _, entry := range skipped {
		if !strings.Contains(entry.Key, "/") {
			rootSkipped = append(rootSkipped, entry)
		}
	}
	return rootObjs, rootSkipped
}

func (scanner *Scanner) inspectHint(ctx context.Context, h hintRow) (progressed bool, wakeRead bool, err error) {
	folder, ok := normalizeHintFolder(h.folder)
	if !ok {
		slog.Warn("dropping hint with invalid folder", "location", h.location, "folder", h.folder)
		return true, false, deleteHintIfUnchanged(ctx, scanner.Pool, h, scanner.Worker)
	}
	files, declared := scanner.locationStore(h.location)
	if !declared {
		return true, false, deleteHintIfUnchanged(ctx, scanner.Pool, h, scanner.Worker)
	}
	objects, skipped, err := files.List(ctx, folder)
	if ctx.Err() != nil {
		releaseHintLease(context.WithoutCancel(ctx), scanner.Pool, h, scanner.Worker)
		return false, false, ctx.Err()
	}
	if err != nil {
		if isDefinitiveStoreError(err) {
			if h.external && errors.Is(err, store.ErrNotFound) && h.attempts < scanner.maxExternalVisibilityRetries() {
				backoff := scanner.externalRetryBackoff(h.attempts)
				slog.Info("external hinted folder not visible yet; retrying with backoff",
					"location", h.location, "folder", folder, "attempt", h.attempts+1, "retry_in", backoff.String())
				return false, false, requeueHintFailed(ctx, scanner.Pool, h, scanner.Worker, h.observed, backoff)
			}
			slog.Info("hinted folder does not exist; clearing hint",
				"location", h.location, "folder", folder, "error", err)
			return true, false, deleteHintIfUnchanged(ctx, scanner.Pool, h, scanner.Worker)
		}
		slog.Warn("hinted folder could not be listed; keeping hint with backoff",
			"location", h.location, "folder", folder, "error", faultWords(err))
		return false, false, requeueHintFailed(ctx, scanner.Pool, h, scanner.Worker, h.observed, scanner.stabilityBackoff(h.attempts))
	}
	if folder == "" {
		objects, skipped = filterRootOnly(objects, skipped)
	}
	for _, entry := range skipped {
		if entry.Key == folder && entry.Kind == "link" {
			slog.Warn("hinted folder is a symlink; skipping", "location", h.location, "folder", folder)
			return true, false, deleteHintIfUnchanged(ctx, scanner.Pool, h, scanner.Worker)
		}
		if entry.Key == folder && entry.Kind == "unreadable" {
			slog.Warn("hinted folder could not be read; keeping hint with backoff",
				"location", h.location, "folder", folder)
			return false, false, requeueHintFailed(ctx, scanner.Pool, h, scanner.Worker, h.observed, scanner.stabilityBackoff(h.attempts))
		}
		if entry.Kind == "unreadable" || entry.Kind == "link" {
			slog.Warn("skipped entry inside hinted folder",
				"location", h.location, "folder", folder, "key", entry.Key, "kind", entry.Kind)
		}
	}

	now, err := scanner.nowTime(ctx)
	if err != nil {
		return false, false, err
	}
	minInterval := scanner.minStabilityInterval()

	// Pre-load existing rows in this folder so readBefore matches full scans
	// and unchanged files do not need stability re-checking.
	existingReadKeys, existingByPlace, err := loadFolderReadInfo(ctx, scanner.Pool, h.location, folder, objects)
	if err != nil {
		return false, false, err
	}

	// Also honor unexpired open-file markers recorded on descendant folder rows
	// because Store.List(ctx, folder) walks subfolders recursively.
	descendantOpen := map[string]bool{}
	if folder != "" {
		rows, qErr := scanner.Pool.Query(ctx, `SELECT observed FROM scan_hints
			WHERE location = $1 AND kind = 'folder' AND folder LIKE $2 ESCAPE '\' AND observed IS NOT NULL`,
			h.location, escapeLike(folder)+"/%")
		if qErr != nil {
			return false, false, qErr
		}
		for rows.Next() {
			var raw []byte
			if sErr := rows.Scan(&raw); sErr != nil {
				rows.Close()
				return false, false, sErr
			}
			var subObs map[string]observedFile
			if json.Unmarshal(raw, &subObs) != nil {
				continue
			}
			for key, obs := range subObs {
				if obs.Open && now.Sub(obs.SeenAt) < openFileExpiry {
					descendantOpen[key] = true
				}
			}
		}
		rows.Close()
		if rErr := rows.Err(); rErr != nil {
			return false, false, rErr
		}
	}

	// Per-file stability evaluation: stable files proceed and commit, while
	// still-changing or not-yet-aged files remain in nextPending and keep the
	// hint alive with backoff. Files that already passed stability checking stay
	// in passed so a deferred rename beside a still-growing copy is not
	// re-checked and excluded on later passes.
	passed := map[string]observedFile{}
	nextPending := map[string]observedFile{}
	openKept := map[string]observedFile{}
	for key, prev := range h.observed {
		if prev.Open && now.Sub(prev.SeenAt) < openFileExpiry {
			openKept[key] = prev
		}
	}
	var maxPendingAttempts int
	var minWaitRemaining time.Duration
	unstableKeys := map[string]bool{}
	markPending := func(key string, size int64, etag string, prev observedFile, hadPrev bool) {
		attempts := 1
		if hadPrev && prev.Pending && h.attempts > 0 {
			attempts = prev.Attempts + 1
		}
		nextPending[key] = observedFile{
			Size:     size,
			ETag:     etag,
			SeenAt:   now,
			Attempts: attempts,
			Pending:  true,
		}
		if attempts > maxPendingAttempts {
			maxPendingAttempts = attempts
		}
		unstableKeys[key] = true
	}

	for _, obj := range objects {
		if obj.Size == 0 || hasDotPart(obj.Key) {
			continue
		}
		if !isVideo(obj.Key) && !isImage(obj.Key) && !isBesideCandidate(obj.Key) {
			continue
		}
		if existing, same := existingByPlace[place{h.location, obj.Key}]; same && existing.Token == obj.ETag && existing.Size == obj.Size {
			continue
		}
		prev, hadPrev := h.observed[obj.Key]
		if (hadPrev && prev.Open && now.Sub(prev.SeenAt) < openFileExpiry) || descendantOpen[obj.Key] {
			// Actively open 1-link write reported by the watcher: skip without
			// polling until IN_CLOSE_WRITE removes the open marker and emits a
			// fresh hint, while closed siblings in the same folder commit now.
			unstableKeys[obj.Key] = true
			continue
		}
		if hadPrev && !prev.Pending && !prev.Open && prev.Size == obj.Size && prev.ETag == obj.ETag {
			passed[obj.Key] = prev
			continue
		}
		needsCheck := h.needsStability || (hadPrev && prev.Pending)
		if !needsCheck {
			continue
		}
		if !hadPrev || !prev.Pending {
			markPending(obj.Key, obj.Size, obj.ETag, prev, false)
			continue
		}
		if prev.Size != obj.Size || prev.ETag != obj.ETag {
			markPending(obj.Key, obj.Size, obj.ETag, prev, true)
			continue
		}
		elapsed := now.Sub(prev.SeenAt)
		if elapsed < minInterval {
			// Require a real minimum interval between two observations without
			// inflating the backoff schedule.
			nextPending[obj.Key] = prev
			if prev.Attempts > maxPendingAttempts {
				maxPendingAttempts = prev.Attempts
			}
			rem := minInterval - elapsed
			if minWaitRemaining == 0 || rem < minWaitRemaining {
				minWaitRemaining = rem
			}
			unstableKeys[obj.Key] = true
			continue
		}
		passed[obj.Key] = observedFile{Size: obj.Size, ETag: obj.ETag}
	}

	// Exclude unstable files from listing so only stable files commit; keep
	// unchanged rows and stable videos/sidecars/images intact.
	stableObjects := make([]store.Object, 0, len(objects))
	for _, obj := range objects {
		if unstableKeys[obj.Key] {
			continue
		}
		stableObjects = append(stableObjects, obj)
	}

	found := &listing{
		readBefore: func(location, key string) []string {
			return existingReadKeys[place{location, key}]
		},
		declared:   map[string]bool{h.location: true},
		answered:   map[string]bool{h.location: true},
		untouched:  map[string][]string{},
		unreadable: map[string][]string{},
		images:     map[string]map[string]store.Object{},
		nfos:       map[place]store.Object{},
	}
	found.skip(h.location, skipped)
	found.add(h.location, stableObjects)

	// Verify Stat and sample contentIdentity for new or changed videos outside
	// any database transaction.
	var ready []*foundFile
	var identities []string
	seenID := map[string]bool{}
	transientErr := false
	notFoundFile := false
	for _, file := range found.files {
		if existing, same := existingByPlace[place{file.Location, file.Key}]; same && existing.Token == file.Token && existing.Size == file.Size {
			file.Identity = existing.Identity
			ready = append(ready, file)
			continue
		}
		ok, updated, statErr := scanner.confirmStat(ctx, files, file)
		if ctx.Err() != nil {
			releaseHintLease(context.WithoutCancel(ctx), scanner.Pool, h, scanner.Worker)
			return false, false, ctx.Err()
		}
		if statErr != nil {
			switch {
			case errors.Is(statErr, store.ErrNotFound):
				slog.Info("hinted file vanished before stat; skipping", "location", file.Location, "key", file.Key)
				if h.external {
					notFoundFile = true
				}
			case errors.Is(statErr, store.ErrChanged):
				markPending(file.Key, file.Size, file.Token, h.observed[file.Key], true)
			default:
				slog.Warn("stat failed on hinted file; keeping hint with backoff",
					"location", file.Location, "key", file.Key, "error", faultWords(statErr))
				transientErr = true
			}
			continue
		}
		if !ok {
			for k, v := range updated {
				markPending(k, v.Size, v.ETag, h.observed[k], true)
			}
			continue
		}
		id, readErr := contentIdentity(ctx, files, file.video)
		if ctx.Err() != nil {
			releaseHintLease(context.WithoutCancel(ctx), scanner.Pool, h, scanner.Worker)
			return false, false, ctx.Err()
		}
		if readErr != nil {
			switch {
			case errors.Is(readErr, store.ErrNotFound):
				slog.Info("hinted file vanished while sampling identity; skipping", "location", file.Location, "key", file.Key)
				if h.external {
					notFoundFile = true
				}
			case errors.Is(readErr, store.ErrChanged):
				markPending(file.Key, file.Size, file.Token, h.observed[file.Key], true)
			default:
				slog.Warn("reading content identity failed on hinted file; keeping hint with backoff",
					"location", file.Location, "key", file.Key, "error", faultWords(readErr))
				transientErr = true
			}
			continue
		}
		file.Identity = id
		ready = append(ready, file)
		if id != "" && !seenID[id] {
			seenID[id] = true
			identities = append(identities, id)
		}
	}
	found.files = ready

	// Pre-check whether any existing row sharing a candidate's content_identity
	// is missing on storage so moves/renames defer cleanly without DB I/O locks.
	missingOnDisk, err := scanner.statMatchingIdentities(ctx, identities)
	if err != nil {
		return false, false, err
	}

	// Check whether any episode in a season folder of an unknown show might
	// belong to a renamed show whose other season holds moved files.
	showDirMoved, siblingTransient, err := scanner.checkMovedSiblingSeasons(ctx, h.location, folder, files, found.files, existingByPlace)
	if err != nil {
		return false, false, err
	}
	transientErr = transientErr || siblingTransient

	// Pre-check existing posters/wide pictures outside this folder so targeted
	// inspection never flaps pictures between two locations.
	existingPics, err := scanner.statExistingPictures(ctx, h.location, folder, found.files, found.images[h.location])
	if err != nil {
		return false, false, err
	}

	// Pre-measure dimensions of candidate wide pictures outside the commit tx.
	wideSizes := scanner.measureWideImages(ctx, files, found.images[h.location])
	if ctx.Err() != nil {
		releaseHintLease(context.WithoutCancel(ctx), scanner.Pool, h, scanner.Worker)
		return false, false, ctx.Err()
	}

	// Commit transaction: serialized against full-scan claims and protected
	// against stale concurrent hint workers.
	policies := storagePolicies(scanner.Locations)
	committedSomething := false
	retryingExternal := false
	queuedSubtitle := false
	err = pgx.BeginFunc(ctx, scanner.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", scanSerializeLock); err != nil {
			return err
		}
		var running bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM scans WHERE state = 'running')").Scan(&running); err != nil {
			return err
		}
		if running {
			return errScanRunning
		}
		if scanner.Disagree != nil {
			disagree, err := scanner.Disagree(ctx, tx)
			if err != nil {
				return err
			}
			if disagree {
				return errDisagreement
			}
		}
		// Lock the hint row and abort if another worker or full scan deleted it,
		// replaced its lease, or a newer hint superseded it while we inspected.
		var curLastSeen time.Time
		var curWorker string
		err := tx.QueryRow(ctx, `SELECT last_seen_at, COALESCE(worker, '')
			FROM scan_hints WHERE location = $1 AND folder = $2 AND kind = $3 FOR UPDATE`,
			h.location, h.folder, h.kind).Scan(&curLastSeen, &curWorker)
		if errors.Is(err, pgx.ErrNoRows) {
			return errHintSuperseded
		}
		if err != nil {
			return err
		}
		if curLastSeen.After(h.lastSeenAt) || curWorker != scanner.Worker {
			return errHintSuperseded
		}

		woke, wrote, err := scanner.applyTargetedTx(ctx, tx, h, folder, found, identities, missingOnDisk, showDirMoved, existingPics, wideSizes, transientErr, policies, &queuedSubtitle)
		if err != nil {
			return err
		}
		wakeRead = woke
		committedSomething = wrote

		retryExternal := h.external &&
			len(nextPending) == 0 && !transientErr &&
			(!committedSomething || notFoundFile) &&
			h.attempts < scanner.maxExternalVisibilityRetries()
		if len(nextPending) > 0 || transientErr || retryExternal {
			if retryExternal {
				retryingExternal = true
				backoff := scanner.externalRetryBackoff(h.attempts)
				attempts := h.attempts + 1
				saved := maps.Clone(passed)
				if saved == nil {
					saved = map[string]observedFile{}
				}
				maps.Copy(saved, openKept)
				slog.Info("external hinted folder has no visible changes yet; retrying with backoff",
					"location", h.location, "folder", folder, "attempt", attempts, "retry_in", backoff.String())
				return requeueHintPending(ctx, tx, h, saved, backoff, attempts)
			}
			backoff := scanner.stabilityBackoff(h.attempts)
			attempts := h.attempts + 1
			if transientErr {
				backoff = scanner.stabilityBackoff(h.attempts)
			} else if maxPendingAttempts > 0 {
				attempts = maxPendingAttempts
				// If every pending file only needs the rest of minInterval, wait
				// just that remainder rather than the full backoff.
				onlyWaitingInterval := true
				for _, obs := range nextPending {
					if now.Sub(obs.SeenAt) >= minInterval {
						onlyWaitingInterval = false
						break
					}
				}
				if onlyWaitingInterval && minWaitRemaining > 0 && minWaitRemaining < backoff {
					backoff = minWaitRemaining
				} else {
					backoff = scanner.stabilityBackoff(maxPendingAttempts - 1)
				}
			}
			saved := maps.Clone(passed)
			if saved == nil {
				saved = map[string]observedFile{}
			}
			maps.Copy(saved, nextPending)
			// Preserve unexpired open-file markers across sibling retries so a
			// hard-linked or transiently failing sibling never exposes an open video.
			maps.Copy(saved, openKept)
			return requeueHintPending(ctx, tx, h, saved, backoff, attempts)
		}
		return deleteHintTx(ctx, tx, h)
	})
	if err != nil {
		return false, false, err
	}
	if queuedSubtitle {
		notifySubtitleHint(ctx, scanner.Pool)
	}
	progressed = committedSomething || (len(nextPending) == 0 && !transientErr && !retryingExternal)
	return progressed, wakeRead, nil
}

// checkMovedSiblingSeasons handles a new-season import inside a renamed show
// folder (e.g. "Shows/Renamed/Season 02/...") where the moved episode lives in
// a sibling season folder ("Shows/Renamed/Season 01/..."). It lists the show
// folder only when a brand-new show name sits below a season subfolder, and
// fails closed on any storage error so no duplicate show is created.
func (scanner *Scanner) checkMovedSiblingSeasons(ctx context.Context, location, folder string, files store.Store, foundFiles []*foundFile, existingByPlace map[place]row) (map[string]bool, bool, error) {
	movedDirs := map[string]bool{}
	transient := false
	var checkDirs []string
	seenDir := map[string]bool{}
	for _, f := range foundFiles {
		if f.read.Kind != kindEpisode {
			continue
		}
		if _, exists := existingByPlace[place{f.Location, f.Key}]; exists {
			continue
		}
		showDir := showFolderOf(f.Key)
		if showDir == "" || showDir == folder || seenDir[showDir] {
			continue
		}
		seenDir[showDir] = true
		var hasShow bool
		if err := scanner.Pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM items WHERE kind = 'show' AND merged_into IS NULL AND name_key = $1
		)`, showKey(f.read.Show.Name, f.read.Show.Year)).Scan(&hasShow); err != nil {
			return nil, false, err
		}
		if !hasShow {
			checkDirs = append(checkDirs, showDir)
		}
	}
	for _, showDir := range checkDirs {
		objs, _, err := files.List(ctx, showDir)
		if err != nil {
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			slog.Warn("listing sibling show folder failed; deferring new show creation with backoff",
				"location", location, "folder", showDir, "error", faultWords(err))
			movedDirs[showDir] = true
			transient = true
			continue
		}
		var vids []video
		for _, obj := range objs {
			if hasDotPart(obj.Key) || obj.Size == 0 || !isVideo(obj.Key) {
				continue
			}
			if folderOf(obj.Key) == folder {
				continue
			}
			vids = append(vids, video{Key: obj.Key, Token: obj.ETag, Size: obj.Size})
		}
		if len(vids) == 0 {
			continue
		}
		var ids []string
		failedIdentity := false
		for _, v := range vids {
			id, err := contentIdentity(ctx, files, v)
			if err != nil {
				if ctx.Err() != nil {
					return nil, false, ctx.Err()
				}
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				slog.Warn("reading sibling season file identity failed; deferring new show creation with backoff",
					"location", location, "key", v.Key, "error", faultWords(err))
				failedIdentity = true
				continue
			}
			if id != "" {
				ids = append(ids, id)
			}
		}
		if failedIdentity {
			movedDirs[showDir] = true
			transient = true
		}
		if len(ids) == 0 {
			continue
		}
		var matchesExisting bool
		if err := scanner.Pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM media_sources WHERE content_identity <> '' AND content_identity = ANY($1::text[])
		)`, ids).Scan(&matchesExisting); err != nil {
			return nil, false, err
		}
		if matchesExisting {
			movedDirs[showDir] = true
		}
	}
	return movedDirs, transient, nil
}

func (scanner *Scanner) statExistingPictures(ctx context.Context, location, folder string, foundFiles []*foundFile, images map[string]store.Object) (map[string]pictureStatus, error) {
	status := map[string]pictureStatus{}
	if len(images) == 0 || len(foundFiles) == 0 {
		return status, nil
	}
	keys := make([]string, 0, len(foundFiles))
	for _, f := range foundFiles {
		keys = append(keys, f.Key)
	}
	rows, err := scanner.Pool.Query(ctx, `WITH owners AS (
			SELECT i.id, i.kind, i.parent_id, i.picture_location, i.picture_key, i.wide_location, i.wide_key
			FROM media_sources m
			JOIN items i ON i.id = m.item_id
			WHERE m.location = $1 AND m.store_key = ANY($2::text[])
		)
		SELECT COALESCE(o.picture_location, ''), COALESCE(o.picture_key, ''), COALESCE(o.wide_location, ''), COALESCE(o.wide_key, '') FROM owners o
		UNION ALL
		SELECT COALESCE(sh.picture_location, ''), COALESCE(sh.picture_key, ''), COALESCE(sh.wide_location, ''), COALESCE(sh.wide_key, '')
		FROM owners o
		JOIN items se ON se.id = o.parent_id AND o.kind = 'episode'
		JOIN items sh ON sh.id = se.parent_id AND sh.kind = 'show'`, location, keys)
	if err != nil {
		return nil, err
	}
	type ref struct{ loc, key string }
	var refs []ref
	for rows.Next() {
		var pLoc, pKey, wLoc, wKey string
		if err := rows.Scan(&pLoc, &pKey, &wLoc, &wKey); err != nil {
			rows.Close()
			return nil, err
		}
		if pKey != "" {
			refs = append(refs, ref{pLoc, pKey})
		}
		if wKey != "" {
			refs = append(refs, ref{wLoc, wKey})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, r := range refs {
		k := r.loc + "\x00" + r.key
		if _, done := status[k]; done {
			continue
		}
		if r.loc == location && (folder == "" && !strings.Contains(r.key, "/") || folder != "" && (folderOf(r.key) == folder || within(r.key, folder))) {
			continue
		}
		st, ok := scanner.locationStore(r.loc)
		if !ok {
			// Undeclared location: keep conservatively rather than flapping.
			status[k] = pictureStatus{exists: true}
			continue
		}
		_, err := st.Stat(ctx, r.key)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil {
			status[k] = pictureStatus{exists: true}
		} else if errors.Is(err, store.ErrNotFound) {
			status[k] = pictureStatus{exists: false}
		} else {
			status[k] = pictureStatus{exists: true, err: err}
		}
	}
	return status, nil
}

func loadFolderReadInfo(ctx context.Context, pool *pgxpool.Pool, location, folder string, objects []store.Object) (map[place][]string, map[place]row, error) {
	var rows pgx.Rows
	var err error
	if folder == "" {
		keys := make([]string, 0, len(objects))
		for _, obj := range objects {
			if isVideo(obj.Key) {
				keys = append(keys, obj.Key)
			}
		}
		if len(keys) == 0 {
			return map[place][]string{}, map[place]row{}, nil
		}
		rows, err = pool.Query(ctx, `SELECT location, store_key, object_etag, size, content_identity, read_key, state
			FROM media_sources WHERE location = $1 AND store_key = ANY($2::text[])
			ORDER BY CASE state WHEN 'present' THEN 0 WHEN 'held' THEN 1 ELSE 2 END, added_at`,
			location, keys)
	} else {
		pattern := escapeLike(folder) + "/%"
		rows, err = pool.Query(ctx, `SELECT location, store_key, object_etag, size, content_identity, read_key, state
			FROM media_sources WHERE location = $1 AND (store_key LIKE $2 ESCAPE '\' OR store_key = $3)
			ORDER BY CASE state WHEN 'present' THEN 0 WHEN 'held' THEN 1 ELSE 2 END, added_at`,
			location, pattern, folder)
	}
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	readKeys := map[place][]string{}
	byPlace := map[place]row{}
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.Location, &r.Key, &r.Token, &r.Size, &r.Identity, &r.ReadKey, &r.State); err != nil {
			return nil, nil, err
		}
		p := place{r.Location, r.Key}
		readKeys[p] = append(readKeys[p], r.ReadKey)
		if _, exists := byPlace[p]; !exists {
			byPlace[p] = r
		}
	}
	return readKeys, byPlace, rows.Err()
}

func (scanner *Scanner) statMatchingIdentities(ctx context.Context, identities []string) (map[string]bool, error) {
	missing := map[string]bool{}
	if len(identities) == 0 {
		return missing, nil
	}
	rows, err := scanner.Pool.Query(ctx, `SELECT id::text, location, store_key, state FROM media_sources
		WHERE content_identity <> '' AND content_identity = ANY($1::text[]) AND state IN ('present', 'held')`, identities)
	if err != nil {
		return nil, err
	}
	type existing struct{ id, location, key, state string }
	var list []existing
	for rows.Next() {
		var e existing
		if err := rows.Scan(&e.id, &e.location, &e.key, &e.state); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, e := range list {
		if e.state == stateHeld {
			missing[e.id] = true
			continue
		}
		st, ok := scanner.locationStore(e.location)
		if !ok {
			missing[e.id] = true
			continue
		}
		if _, err := st.Stat(ctx, e.key); err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			// Treat any error other than confirmed existence as potentially missing
			// so targeted inspection defers conservatively to full reconciliation.
			missing[e.id] = true
		}
	}
	return missing, nil
}

func (scanner *Scanner) measureWideImages(ctx context.Context, files store.Store, images map[string]store.Object) map[string]measuredWide {
	sizes := map[string]measuredWide{}
	for key, obj := range images {
		base := strings.ToLower(strings.TrimSuffix(path.Base(key), path.Ext(key)))
		isWide := base == "fanart" || base == "backdrop" || base == "landscape" ||
			strings.HasSuffix(base, "-fanart") || strings.HasSuffix(base, "-backdrop") || strings.HasSuffix(base, "-landscape")
		if !isWide || obj.Size > maxPictureBytes {
			continue
		}
		w, h, err := pictureSize(ctx, files, obj)
		if ctx.Err() != nil {
			return sizes
		}
		if err == nil && w > h {
			sizes[key] = measuredWide{width: w, height: h, ok: true}
		}
	}
	return sizes
}

func (scanner *Scanner) applyTargetedTx(ctx context.Context, tx pgx.Tx, h hintRow, folder string, found *listing,
	identities []string, missingOnDisk map[string]bool, showDirMoved map[string]bool,
	existingPics map[string]pictureStatus, wideSizes map[string]measuredWide, transientErr bool,
	policies map[string]prepPolicy, queuedSubtitle *bool) (wakeRead bool, wrote bool, err error) {
	var started time.Time
	if scanner.Now != nil {
		started = scanner.Now()
	} else if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&started); err != nil {
		return false, false, err
	}
	known := newCatalogue(started)
	known.found = found

	if err := loadTargetedCatalogue(ctx, tx, known, h.location, folder, found, identities); err != nil {
		return false, false, err
	}
	var maxCreated int64
	if err := tx.QueryRow(ctx, "SELECT COALESCE(max(created), 0) FROM items").Scan(&maxCreated); err != nil {
		return false, false, err
	}
	known.newest = maxCreated

	// Attach unchanged listed videos to their rows first so showForFolder sees
	// every unchanged episode in this folder regardless of key order.
	for _, file := range found.files {
		for _, r := range known.rowsAt[place{file.Location, file.Key}] {
			if r.Token == file.Token && r.Size == file.Size {
				r.file = file
				break
			}
		}
	}

	// Pre-detect folders and shows holding a moved/renamed file so a sibling
	// new file imported alongside a rename never creates a duplicate title.
	movedFolders := map[string]bool{}
	movedShowDirs := maps.Clone(showDirMoved)
	if movedShowDirs == nil {
		movedShowDirs = map[string]bool{}
	}
	movedShowKeys := map[string]bool{}
	for _, file := range found.files {
		if len(known.rowsAt[place{file.Location, file.Key}]) > 0 || file.Identity == "" {
			continue
		}
		holders := known.holders(file.Identity, file.read.Kind)
		if len(holders) == 0 {
			continue
		}
		isMove := len(holders) > 1
		if !isMove && len(holders) == 1 {
			holder := holders[0]
			if holder.Kind == kindFilm && holder.NameKey != file.read.key() {
				isMove = true
			} else if holder.Kind == kindEpisode {
				show := known.showOf(holder)
				if show == nil || !matchesShow(file.read.Show, show) || holder.Season != file.read.Season || holder.First != file.read.First || holder.Last != file.read.Last {
					isMove = true
				}
			}
			for _, candidate := range known.byIdentity[file.Identity] {
				if candidate.Title == holder.ID && (candidate.State == stateHeld || missingOnDisk[candidate.ID]) {
					isMove = true
					break
				}
			}
		}
		if isMove {
			movedFolders[folderOf(file.Key)] = true
			if file.read.Kind == kindEpisode {
				movedShowDirs[showFolderOf(file.Key)] = true
				movedShowKeys[showKey(file.read.Show.Name, file.read.Show.Year)] = true
			}
		}
	}

	var toUncheck []*foundFile
	var inserted []*row
	var updated []*row
	var presentRows []*row
	var affectedShows []string
	showSet := map[string]bool{}
	markShow := func(id string) {
		if id != "" && !showSet[id] {
			showSet[id] = true
			affectedShows = append(affectedShows, id)
		}
	}

	for _, file := range found.files {
		at := place{file.Location, file.Key}
		existingAtPath := slices.Clone(known.rowsAt[at])
		slices.SortStableFunc(existingAtPath, func(a, b *row) int {
			return cmp.Or(cmp.Compare(stateOrder[a.State], stateOrder[b.State]), byAdded(a, b))
		})

		if len(existingAtPath) > 0 {
			r := existingAtPath[0]
			if r.State != statePresent {
				slog.Info("deferring hint for hidden or held file to full reconciliation",
					"location", file.Location, "key", file.Key, "state", r.State)
				continue
			}
			if r.Token == file.Token && r.Size == file.Size {
				r.file = file
				presentRows = append(presentRows, r)
				continue
			}
			if !known.canReplaceInPlace(r, file) {
				logDeferred(file.Location, file.Key, "same-path replacement cannot safely update in place")
				continue
			}
			r.file = file
			r.Token = file.Token
			r.Size = file.Size
			r.Identity = file.Identity
			r.ReadKey = file.read.key()
			r.State = statePresent
			r.Awaited = false
			r.lostSinceRequest = false
			r.lostLocation = ""
			r.disc = file.unreadableKind()
			if !file.unreadableKind() {
				toUncheck = append(toUncheck, file)
			}
			updated = append(updated, r)
			presentRows = append(presentRows, r)
			if !file.unreadableKind() {
				wakeRead = true
			}
			wrote = true
			continue
		}

		// If any file in this pass hit a transient read/stat fault, hold back
		// only files that would create a brand-new film or show title, bounded
		// to maxTransientHoldAttempts retries so a permanently unreadable
		// sibling never blocks discovery forever.
		holdNewTitles := transientErr && h.attempts < maxTransientHoldAttempts

		// If the file's folder or show holds a moved/renamed file, defer new
		// title creation so rename + new import never creates a duplicate title.
		if movedFolders[folderOf(file.Key)] && file.read.Kind == kindFilm && !known.hasSafeExistingFilm(file) {
			logDeferred(file.Location, file.Key, "folder contains a moved or renamed film")
			continue
		}
		if file.read.Kind == kindEpisode && (movedShowDirs[showFolderOf(file.Key)] || movedShowKeys[showKey(file.read.Show.Name, file.read.Show.Year)]) {
			logDeferred(file.Location, file.Key, "show folder contains a moved or renamed episode")
			continue
		}

		owner := known.resolveNewTargeted(file, missingOnDisk, holdNewTitles)
		if owner == nil {
			continue
		}
		added := known.newRow(file, owner.ID)
		added.finishedState = statePresent
		added.finishedLocation = file.Location
		inserted = append(inserted, added)
		presentRows = append(presentRows, added)
		wrote = true
		if owner.Kind == kindEpisode {
			if show := known.showOf(owner); show != nil {
				markShow(show.ID)
			}
		}
		if !file.unreadableKind() {
			wakeRead = true
		}
	}

	for _, t := range known.ordered {
		if t.stored != nil && !t.displayDirty {
			continue
		}
		if err := writeTitle(ctx, tx, t); err != nil {
			return false, false, err
		}
		stored := t.titleData
		t.stored = &stored
		t.displayDirty = false
		wrote = true
	}

	if len(toUncheck) > 0 {
		if _, err := uncheckListed(ctx, tx, toUncheck); err != nil {
			return false, false, err
		}
	}

	for _, r := range updated {
		if _, err := tx.Exec(ctx, `UPDATE media_sources SET object_etag = $2, size = $3, content_identity = $4,
				read_key = $5, state = 'present', awaited = false, lost_since_request = false, lost_location = NULL,
				finished_state = CASE WHEN finished_state IN ('present', 'held') THEN finished_state ELSE 'targeted' END,
				finished_location = CASE WHEN finished_state IN ('present', 'held') THEN finished_location ELSE $6 END,
				hidden_since = NULL,
				seen = ($4 <> '' AND EXISTS (SELECT 1 FROM readings WHERE content_identity = $4 AND fingerprint <> ''))
			WHERE id = $1::uuid`,
			r.ID, r.Token, r.Size, r.Identity, r.ReadKey, r.Location); err != nil {
			return false, false, err
		}
		if r.disc {
			if err := attachDisc(ctx, tx, r); err != nil {
				return false, false, err
			}
		} else {
			if err := detachDisc(ctx, tx, r.ID); err != nil {
				return false, false, err
			}
		}
	}

	for _, r := range inserted {
		if _, err := tx.Exec(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size,
				content_identity, read_key, state, awaited, lost_since_request, lost_location, finished_state, finished_location,
				changed_scan, added_at, seen)
			VALUES ($1, $2, $3, $4, $5, $5, $6, $7, $8, 'present', false, false, NULL, 'targeted', $3, 0, $9,
				($7 <> '' AND EXISTS (SELECT 1 FROM readings WHERE content_identity = $7 AND fingerprint <> '')))`,
			r.ID, r.Title, r.Location, r.Key, r.Token, r.Size, r.Identity, r.ReadKey, r.addedAt); err != nil {
			return false, false, err
		}
		if r.disc {
			if err := attachDisc(ctx, tx, r); err != nil {
				return false, false, err
			}
		}
	}

	if len(affectedShows) > 0 {
		if err := orderShows(ctx, tx, affectedShows); err != nil {
			return false, false, err
		}
	}

	if len(presentRows) > 0 {
		wokeBeside, wroteBeside, subBeside, err := applyTargetedBeside(ctx, tx, presentRows, policies)
		if err != nil {
			return false, false, err
		}
		wakeRead = wakeRead || wokeBeside
		wrote = wrote || wroteBeside
		if queuedSubtitle != nil && subBeside {
			*queuedSubtitle = true
		}
	}

	if len(found.images[h.location]) > 0 {
		wroteArt, err := applyTargetedArtwork(ctx, tx, known, h.location, folder, presentRows, existingPics, wideSizes)
		if err != nil {
			return false, false, err
		}
		wrote = wrote || wroteArt
	}

	return wakeRead, wrote, nil
}

func (known *catalogue) hasSafeExistingFilm(file *foundFile) bool {
	read := file.read
	if read.TMDB != "" && len(known.index.find(identifierEntry(kindFilm, "tmdb", read.TMDB))) == 1 {
		return true
	}
	if read.IMDb != "" && len(known.index.find(identifierEntry(kindFilm, "imdb", read.IMDb))) == 1 {
		return true
	}
	return false
}

// canReplaceInPlace permits in-place upgrades only on present rows with the
// same kind, read key, and agreeing identifiers; full scans restore hidden
// files and reconcile held rows.
func (known *catalogue) canReplaceInPlace(r *row, file *foundFile) bool {
	if r.State != statePresent {
		return false
	}
	owner := known.titles[r.Title]
	if owner == nil || owner.MergedInto != "" || owner.Kind != file.read.Kind {
		return false
	}
	if file.read.Kind == kindFilm && file.read.Year == 0 {
		return false
	}
	if r.ReadKey != file.read.key() {
		return false
	}
	if len(file.read.ConflictTMDB) > 0 || len(file.read.ConflictIMDb) > 0 {
		return false
	}
	if file.read.Kind == kindFilm && !identifiersAgree(owner.TMDB, owner.IMDb, file.read.TMDB, file.read.IMDb) {
		return false
	}
	if file.Identity != "" {
		for _, holder := range known.holders(file.Identity, file.read.Kind) {
			if holder.ID != owner.ID {
				return false
			}
		}
	}
	return true
}

func (known *catalogue) resolveNewTargeted(file *foundFile, missingOnDisk map[string]bool, holdNewTitles bool) *title {
	read := file.read
	if read.Kind == kindFilm && (len(read.ConflictTMDB) > 0 || len(read.ConflictIMDb) > 0) {
		logDeferred(file.Location, file.Key, "conflicting identifiers between folder and file")
		return nil
	}

	if file.Identity != "" {
		holders := known.holders(file.Identity, read.Kind)
		if len(holders) > 1 {
			logDeferred(file.Location, file.Key, "content identity matches multiple titles")
			return nil
		}
		if len(holders) == 1 {
			holder := holders[0]
			if holder.MergedInto != "" || holder.Hidden {
				logDeferred(file.Location, file.Key, "content identity matches a merged or hidden title")
				return nil
			}
			hasPresent := false
			for _, candidate := range known.byIdentity[file.Identity] {
				if candidate.Title != holder.ID {
					continue
				}
				if candidate.State == stateHeld || missingOnDisk[candidate.ID] {
					logDeferred(file.Location, file.Key, "existing file with same content identity is missing or held")
					return nil
				}
				if candidate.State == statePresent {
					hasPresent = true
				}
			}
			if !hasPresent {
				logDeferred(file.Location, file.Key, "no present file with matching content identity")
				return nil
			}
			if read.Kind == kindFilm {
				if holder.NameKey != read.key() || !identifiersAgree(holder.TMDB, holder.IMDb, read.TMDB, read.IMDb) {
					logDeferred(file.Location, file.Key, "matching content identity has a different film name, year, or identifier")
					return nil
				}
				return holder
			}
			show := known.showOf(holder)
			if show == nil || !matchesShow(read.Show, show) || holder.Season != read.Season || holder.First != read.First || holder.Last != read.Last {
				logDeferred(file.Location, file.Key, "matching content identity has a different show or episode number")
				return nil
			}
			return holder
		}
	}

	if read.Kind == kindFilm {
		return known.resolveNewFilmTargeted(file, holdNewTitles)
	}
	return known.resolveNewEpisodeTargeted(file, holdNewTitles)
}

func (known *catalogue) resolveNewFilmTargeted(file *foundFile, holdNewTitles bool) *title {
	read := file.read
	readKey := read.key()

	var idEntries []string
	if read.TMDB != "" {
		idEntries = append(idEntries, identifierEntry(kindFilm, "tmdb", read.TMDB))
	}
	if read.IMDb != "" {
		idEntries = append(idEntries, identifierEntry(kindFilm, "imdb", read.IMDb))
	}
	if len(idEntries) > 0 {
		idMatches := known.index.find(idEntries...)
		if len(idMatches) > 1 {
			logDeferred(file.Location, file.Key, "identifier matches multiple films")
			return nil
		}
		if len(idMatches) == 1 {
			existing := idMatches[0]
			if existing.Hidden || existing.Label != read.Label || existing.NameKey != readKey ||
				!identifiersAgree(existing.TMDB, existing.IMDb, read.TMDB, read.IMDb) || known.hasWaitingRow(existing) {
				logDeferred(file.Location, file.Key, "identifier matches an existing film that differs or is waiting on a file")
				return nil
			}
			return existing
		}
	}

	if own := known.filmInOwnFolder(file, nil); own != nil {
		if own.Hidden || known.hasWaitingRow(own) {
			logDeferred(file.Location, file.Key, "own film folder matches a hidden or waiting film")
			return nil
		}
		return own
	}

	if len(known.index.find(readKey)) > 0 {
		logDeferred(file.Location, file.Key, "a film with the same name and year already exists")
		return nil
	}
	for _, other := range known.index.find(filmNameEntry(read.Name, read.Label)) {
		if read.Year == 0 || other.Year == 0 {
			logDeferred(file.Location, file.Key, "name matches another film without a year")
			return nil
		}
	}

	if holdNewTitles {
		logDeferred(file.Location, file.Key, "another file in this folder hit a transient read error")
		return nil
	}

	var linkedTo string
	if read.Label != "" {
		for _, base := range known.index.find(nameKey(kindFilm, read.Name, read.Year, "")) {
			if identifiersAgree(base.TMDB, base.IMDb, read.TMDB, read.IMDb) {
				linkedTo = base.ID
				break
			}
		}
	}
	return known.newTitle(titleData{
		Kind: kindFilm, Name: read.Name, Year: read.Year, NameKey: readKey, Label: read.Label,
		TMDB: read.TMDB, IMDb: read.IMDb, LinkedTo: linkedTo, Season: -1, First: -1, Last: -1,
	})
}

func (known *catalogue) resolveNewEpisodeTargeted(file *foundFile, holdNewTitles bool) *title {
	read := file.read

	show := known.showForFolder(file.Location, file.Key, read.Show)
	if show == nil {
		var showIDEntries []string
		if read.Show.TMDB != "" {
			showIDEntries = append(showIDEntries, identifierEntry(kindShow, "tmdb", read.Show.TMDB))
		}
		if read.Show.IMDb != "" {
			showIDEntries = append(showIDEntries, identifierEntry(kindShow, "imdb", read.Show.IMDb))
		}
		if len(showIDEntries) > 0 {
			for _, other := range known.index.find(showIDEntries...) {
				if !matchesShow(read.Show, other) || !identifiersAgree(other.TMDB, other.IMDb, read.Show.TMDB, read.Show.IMDb) {
					logDeferred(file.Location, file.Key, "show identifier matches another show")
					return nil
				}
			}
		}
		sameName := known.index.find(showNameEntry(read.Show.Name))
		for _, other := range sameName {
			if (other.Year == 0) != (read.Show.Year == 0) {
				logDeferred(file.Location, file.Key, "show name matches another show with different year presence")
				return nil
			}
			if other.Year == read.Show.Year && !identifiersAgree(other.TMDB, other.IMDb, read.Show.TMDB, read.Show.IMDb) {
				logDeferred(file.Location, file.Key, "show identifier disagrees with existing show")
				return nil
			}
		}
		fitting := slices.DeleteFunc(slices.Clone(sameName), func(candidate *title) bool {
			return candidate.Year != read.Show.Year || !identifiersAgree(candidate.TMDB, candidate.IMDb, read.Show.TMDB, read.Show.IMDb)
		})
		if len(fitting) > 1 {
			logDeferred(file.Location, file.Key, "multiple shows match name and year")
			return nil
		}
		if len(fitting) == 1 {
			show = fitting[0]
		} else {
			if holdNewTitles {
				logDeferred(file.Location, file.Key, "another file in this folder hit a transient read error")
				return nil
			}
			show = known.newTitle(titleData{
				Kind: kindShow, Name: read.Show.Name, Year: read.Show.Year,
				NameKey: showKey(read.Show.Name, read.Show.Year),
				TMDB:    read.Show.TMDB, IMDb: read.Show.IMDb,
				Season: -1, First: -1, Last: -1,
			})
		}
	}

	season := known.seasonOf(show, read.Season)
	if len(known.index.find(numberEntry(season.ID, read.First, read.Last))) > 0 {
		logDeferred(file.Location, file.Key, "episode number already exists on this show")
		return nil
	}
	return known.newEpisode(season, read)
}

func (known *catalogue) hasWaitingRow(owner *title) bool {
	for _, r := range known.rowsOf[owner.ID] {
		if r.State == stateHeld || r.Awaited {
			return true
		}
	}
	return false
}

func applyTargetedBeside(ctx context.Context, tx pgx.Tx, presentRows []*row, policies map[string]prepPolicy) (wakeRead bool, wrote bool, queuedSubtitle bool, err error) {
	sourceIDs := make([]string, len(presentRows))
	var files []*foundFile
	for i, r := range presentRows {
		sourceIDs[i] = r.ID
		if r.file != nil {
			files = append(files, r.file)
		}
	}
	if _, err := uncheckListedBeside(ctx, tx, files); err != nil {
		return false, false, false, err
	}
	rows, err := tx.Query(ctx, `SELECT media_source_id::text, key, partner_key, COALESCE(checked_token, '')
		FROM side_files WHERE media_source_id = ANY($1::uuid[])`, sourceIDs)
	if err != nil {
		return false, false, false, err
	}
	holding := map[string]map[string]storedBeside{}
	for rows.Next() {
		var b storedBeside
		if err := rows.Scan(&b.sourceID, &b.key, &b.partner, &b.checked); err != nil {
			rows.Close()
			return false, false, false, err
		}
		if holding[b.sourceID] == nil {
			holding[b.sourceID] = map[string]storedBeside{}
		}
		holding[b.sourceID][b.key] = b
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, false, false, err
	}
	for _, copied := range presentRows {
		if copied.file == nil {
			continue
		}
		before := holding[copied.ID]
		policy := policies[copied.Location]
		for _, listed := range copied.file.beside {
			had, was := before[listed.File.Key]
			if was && had.checked == listed.Token() && had.partner == listed.Partner.Key {
				continue
			}
			if err := attachBeside(ctx, tx, copied.ID, listed); err != nil {
				return false, false, false, err
			}
			wrote = true
			if library.IsTextBeside(listed.File.Key) {
				q, err := enqueueProactiveBesideTx(ctx, tx, copied.Location, policy, copied.ID, listed.File.Key)
				if err != nil {
					return false, false, false, err
				}
				queuedSubtitle = queuedSubtitle || q
			} else {
				wakeRead = true
			}
		}
	}
	return wakeRead, wrote, queuedSubtitle, nil
}

func pictureStillExistsOutside(location, folder, curLoc, curKey string, existingPics map[string]pictureStatus) bool {
	if curKey == "" {
		return false
	}
	if curLoc == location && (folder == "" && !strings.Contains(curKey, "/") || folder != "" && (folderOf(curKey) == folder || within(curKey, folder))) {
		return false
	}
	st, ok := existingPics[curLoc+"\x00"+curKey]
	return !ok || st.exists
}

func applyTargetedArtwork(ctx context.Context, tx pgx.Tx, known *catalogue, location, folder string, presentRows []*row, existingPics map[string]pictureStatus, wideSizes map[string]measuredWide) (bool, error) {
	arranged := known.shelf()
	seen := map[string]bool{}
	var owners []*title
	addOwner := func(t *title) {
		if t != nil && t.MergedInto == "" && !seen[t.ID] {
			seen[t.ID] = true
			owners = append(owners, t)
		}
	}
	for _, r := range presentRows {
		owner := known.titles[r.Title]
		if owner == nil {
			continue
		}
		if owner.Kind == kindFilm {
			addOwner(owner)
		} else if owner.Kind == kindEpisode {
			if show := known.showOf(owner); show != nil {
				if showDir, ok := showFolder(r, show); ok && (showDir == folder || within(showDir, folder)) {
					addOwner(show)
				}
			}
		}
	}
	wrote := false
	for _, owner := range owners {
		if owner.stored == nil {
			continue
		}
		changed := false
		if !pictureStillExistsOutside(location, folder, owner.PictureLocation, owner.PictureKey, existingPics) {
			posterCandidates := known.candidates(owner, arranged.besideFilm, arranged.inShowFolder)
			usablePosters, _ := bySize(posterCandidates)
			if len(usablePosters) > 0 {
				chosen := usablePosters[0]
				if owner.PictureLocation != chosen.location || owner.PictureKey != chosen.object.Key || owner.PictureVersion != chosen.object.ETag {
					owner.PictureLocation = chosen.location
					owner.PictureKey = chosen.object.Key
					owner.PictureVersion = chosen.object.ETag
					changed = true
				}
			}
		}
		if !pictureStillExistsOutside(location, folder, owner.Wide.Location, owner.Wide.Key, existingPics) {
			wideCandidates := known.candidates(owner, arranged.wideBesideFilm, arranged.wideInShowFolder)
			usableWide, _ := bySize(wideCandidates)
			for _, candidate := range usableWide {
				size, ok := wideSizes[candidate.object.Key]
				if !ok {
					if owner.Wide.Location == candidate.location && owner.Wide.Key == candidate.object.Key && owner.Wide.Version == candidate.object.ETag {
						break
					}
					continue
				}
				next := WidePicture{
					PictureFile: PictureFile{Location: candidate.location, Key: candidate.object.Key, Version: candidate.object.ETag},
					Width:       size.width, Height: size.height, Lettering: lettered(candidate),
				}
				if owner.Wide != next {
					owner.Wide = next
					changed = true
				}
				break
			}
		}
		if changed {
			if err := writeTitle(ctx, tx, owner); err != nil {
				return false, err
			}
			wrote = true
		}
	}
	return wrote, nil
}

func loadTargetedCatalogue(ctx context.Context, tx pgx.Tx, known *catalogue, location, folder string, found *listing, identities []string) error {
	rowIDs := map[string]bool{}
	titleIDs := map[string]bool{}

	addLoadedRow := func(r row) {
		if rowIDs[r.ID] {
			return
		}
		rowIDs[r.ID] = true
		stored := r.rowData
		r.stored = &stored
		r.foundAt.location, r.foundAt.key = r.Location, r.Key
		known.addRow(&r)
		titleIDs[r.Title] = true
	}

	const selectRowCols = `SELECT id::text, item_id::text, location, store_key, object_etag, size, content_identity, read_key, state, awaited,
			lost_since_request, COALESCE(lost_location, ''), added_at, COALESCE(finished_state, ''), COALESCE(finished_location, ''), changed_scan
		FROM media_sources `

	scanRows := func(rows pgx.Rows) error {
		defer rows.Close()
		var r row
		_, err := pgx.ForEachRow(rows, []any{&r.ID, &r.Title, &r.Location, &r.Key, &r.Token, &r.Size,
			&r.Identity, &r.ReadKey, &r.State, &r.Awaited, &r.lostSinceRequest, &r.lostLocation,
			&r.addedAt, &r.finishedState, &r.finishedLocation, &r.changedScan}, func() error {
			addLoadedRow(r)
			return nil
		})
		return err
	}

	if folder == "" {
		var keys []string
		for _, f := range found.files {
			keys = append(keys, f.Key)
		}
		if len(keys) > 0 {
			rows, err := tx.Query(ctx, selectRowCols+"WHERE location = $1 AND store_key = ANY($2::text[]) ORDER BY added_at, store_key, location, id", location, keys)
			if err != nil {
				return err
			}
			if err := scanRows(rows); err != nil {
				return err
			}
		}
	} else {
		rows, err := tx.Query(ctx, selectRowCols+"WHERE location = $1 AND (store_key LIKE $2 ESCAPE '\\' OR store_key = $3) ORDER BY added_at, store_key, location, id",
			location, escapeLike(folder)+"/%", folder)
		if err != nil {
			return err
		}
		if err := scanRows(rows); err != nil {
			return err
		}
	}

	if len(identities) > 0 {
		rows, err := tx.Query(ctx, selectRowCols+"WHERE content_identity <> '' AND content_identity = ANY($1::text[]) ORDER BY added_at, store_key, location, id", identities)
		if err != nil {
			return err
		}
		if err := scanRows(rows); err != nil {
			return err
		}
	}

	var nameKeys, basePrefixes, tmdbs, imdbs []string
	var showNamePrefixes []string
	for _, f := range found.files {
		if f.read.Kind == kindFilm {
			nameKeys = append(nameKeys, f.read.key())
			nameKeys = append(nameKeys, nameKey(kindFilm, f.read.Name, f.read.Year, ""))
			basePrefixes = append(basePrefixes, "film|"+fold(f.read.Name)+"|%")
			if f.read.TMDB != "" {
				tmdbs = append(tmdbs, f.read.TMDB)
			}
			if f.read.IMDb != "" {
				imdbs = append(imdbs, f.read.IMDb)
			}
		} else {
			showNamePrefixes = append(showNamePrefixes, "show|"+fold(f.read.Show.Name)+"|%")
			if f.read.Show.TMDB != "" {
				tmdbs = append(tmdbs, f.read.Show.TMDB)
			}
			if f.read.Show.IMDb != "" {
				imdbs = append(imdbs, f.read.Show.IMDb)
			}
		}
	}

	const selectTitleCols = `SELECT i.id::text, i.created, i.kind, COALESCE(i.parent_id::text, ''), i.name, COALESCE(i.year, 0), i.name_key, i.label,
			COALESCE(i.tmdb_id, ''), COALESCE(i.imdb_id, ''), COALESCE(i.season, -1), COALESCE(i.episode, -1), COALESCE(i.episode_last, -1),
			COALESCE(i.linked_to::text, ''), COALESCE(i.merged_into::text, ''), i.hidden_since IS NOT NULL, i.hidden_since,
			COALESCE(i.picture_location, ''), COALESCE(i.picture_key, ''), COALESCE(i.picture_version, ''),
			COALESCE(i.wide_location, ''), COALESCE(i.wide_key, ''), COALESCE(i.wide_version, ''), COALESCE(i.wide_width, 0), COALESCE(i.wide_height, 0),
			COALESCE(i.wide_lettering, false),
			COALESCE(e.chosen_by_hand, false), e.local_name IS NOT NULL, COALESCE(e.local_name, i.name), COALESCE(e.local_year, 0),
			COALESCE(e.manual_name, i.name), COALESCE(e.manual_year, 0), COALESCE(e.facts->>'title', '')
		FROM items i
		LEFT JOIN title_enrichment e ON e.item_id = i.id `

	loadedTitles := map[string]bool{}
	scanTitles := func(rows pgx.Rows) ([]string, error) {
		defer rows.Close()
		var ids []string
		var loaded title
		var hiddenSince *time.Time
		var chosenByHand, hasLocalName bool
		var localName, manualName, localizedTitle string
		var localYear, manualYear int
		_, err := pgx.ForEachRow(rows, []any{&loaded.ID, &loaded.created, &loaded.Kind, &loaded.Parent, &loaded.Name, &loaded.Year,
			&loaded.NameKey, &loaded.Label, &loaded.TMDB, &loaded.IMDb, &loaded.Season, &loaded.First, &loaded.Last,
			&loaded.LinkedTo, &loaded.MergedInto, &loaded.Hidden, &hiddenSince, &loaded.PictureLocation, &loaded.PictureKey, &loaded.PictureVersion,
			&loaded.Wide.Location, &loaded.Wide.Key, &loaded.Wide.Version, &loaded.Wide.Width, &loaded.Wide.Height, &loaded.Wide.Lettering,
			&chosenByHand, &hasLocalName, &localName, &localYear, &manualName, &manualYear, &localizedTitle},
			func() error {
				if loadedTitles[loaded.ID] {
					hiddenSince = nil
					return nil
				}
				loadedTitles[loaded.ID] = true
				kept := loaded
				if kept.Hidden && hiddenSince != nil {
					kept.hiddenSince = *hiddenSince
				}
				if chosenByHand {
					kept.chosenByHand = true
					kept.displayDirty = kept.Name != manualName || kept.Year != manualYear
					kept.manualName = manualName
					kept.manualYear = manualYear
					kept.Name = localName
					kept.Year = localYear
				} else if hasLocalName {
					expected := strings.TrimSpace(localizedTitle)
					if expected == "" || kept.Name != expected {
						kept.displayDirty = true
					}
					kept.Name = localName
					kept.Year = localYear
				}
				hiddenSince = nil
				stored := kept.titleData
				kept.stored, kept.wasHidden = &stored, stored.Hidden
				known.addTitle(&kept)
				ids = append(ids, kept.ID)
				return nil
			})
		return ids, err
	}

	if len(nameKeys) > 0 || len(basePrefixes) > 0 || len(tmdbs) > 0 || len(imdbs) > 0 || len(showNamePrefixes) > 0 {
		prefixes := append(slices.Clone(basePrefixes), showNamePrefixes...)
		for i, p := range prefixes {
			prefixes[i] = escapeLike(strings.TrimSuffix(p, "%")) + "%"
		}
		rows, err := tx.Query(ctx, selectTitleCols+`WHERE i.merged_into IS NULL AND (
				i.name_key = ANY($1::text[])
				OR EXISTS (SELECT 1 FROM unnest($2::text[]) AS p WHERE i.name_key LIKE p ESCAPE '\')
				OR ($3::text[] <> '{}' AND i.tmdb_id = ANY($3::text[]))
				OR ($4::text[] <> '{}' AND i.imdb_id = ANY($4::text[]))
			) ORDER BY i.created`, nameKeys, prefixes, tmdbs, imdbs)
		if err != nil {
			return err
		}
		extraIDs, err := scanTitles(rows)
		if err != nil {
			return err
		}
		for _, id := range extraIDs {
			titleIDs[id] = true
		}
	}

	pendingIDs := slices.Collect(maps.Keys(titleIDs))
	for len(pendingIDs) > 0 {
		rows, err := tx.Query(ctx, selectTitleCols+"WHERE i.id = ANY($1::uuid[]) ORDER BY i.created", pendingIDs)
		if err != nil {
			return err
		}
		if _, err := scanTitles(rows); err != nil {
			return err
		}
		var next []string
		for _, id := range pendingIDs {
			if t := known.titles[id]; t != nil && t.Parent != "" && !loadedTitles[t.Parent] {
				next = append(next, t.Parent)
			}
		}
		pendingIDs = next
	}

	var showIDs []string
	for _, t := range known.ordered {
		if t.Kind == kindShow {
			showIDs = append(showIDs, t.ID)
		}
	}
	if len(showIDs) > 0 {
		rows, err := tx.Query(ctx, selectTitleCols+"WHERE i.parent_id = ANY($1::uuid[]) ORDER BY i.created", showIDs)
		if err != nil {
			return err
		}
		seasonIDs, err := scanTitles(rows)
		if err != nil {
			return err
		}
		if len(seasonIDs) > 0 {
			rows, err := tx.Query(ctx, selectTitleCols+"WHERE i.parent_id = ANY($1::uuid[]) ORDER BY i.created", seasonIDs)
			if err != nil {
				return err
			}
			if _, err := scanTitles(rows); err != nil {
				return err
			}
		}
	}

	var filmIDs []string
	for _, t := range known.ordered {
		if t.Kind == kindFilm {
			filmIDs = append(filmIDs, t.ID)
		}
	}
	if len(filmIDs) > 0 {
		rows, err := tx.Query(ctx, selectRowCols+"WHERE item_id = ANY($1::uuid[]) ORDER BY added_at, store_key, location, id", filmIDs)
		if err != nil {
			return err
		}
		if err := scanRows(rows); err != nil {
			return err
		}
	}

	known.reindex()
	return nil
}
