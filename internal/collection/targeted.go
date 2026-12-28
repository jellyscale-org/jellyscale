package collection

import (
	"cmp"
	"context"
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

var errScanRunning = errors.New("a full scan is running")

func (scanner *Scanner) maxTargetedBatch() int {
	if scanner.MaxTargetedBatch > 0 {
		return scanner.MaxTargetedBatch
	}
	return defaultMaxTargetedBatch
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

func (scanner *Scanner) locationStore(name string) (Files, bool) {
	for _, loc := range scanner.Locations {
		if loc.Name == name {
			return loc.Files, true
		}
	}
	return nil, false
}

// runHints drains due scan_hints without enumerating the whole library. It
// returns queuedScan=true when it promoted a reconcile hint or >maxBatch batch
// to a scheduled catch-up scan, and didWork=true when it made forward progress.
func (scanner *Scanner) runHints(ctx context.Context) (didWork bool, queuedScan bool, err error) {
	limit := scanner.maxTargetedBatch()
	hints, hasReconcile, overLimit, err := claimDueHints(ctx, scanner.Pool, limit)
	if err != nil {
		return false, false, err
	}
	if hasReconcile {
		if scanner.Interval > 0 {
			queued, err := enqueueCatchUpScan(ctx, scanner.Pool)
			if err != nil {
				return false, false, err
			}
			return queued, queued, nil
		}
		slog.Warn("ignoring reconcile hint because scheduled scans are disabled; request a manual scan if full reconciliation is needed")
		_, err := scanner.Pool.Exec(ctx, "DELETE FROM scan_hints WHERE kind = 'reconcile' AND settle_after <= clock_timestamp()")
		return err == nil, false, err
	}
	if overLimit && scanner.Interval > 0 {
		queued, err := enqueueCatchUpScan(ctx, scanner.Pool)
		if err != nil {
			return false, false, err
		}
		return queued, queued, nil
	}
	if len(hints) == 0 {
		return false, false, nil
	}
	var needRead bool
	for _, h := range hints {
		if ctx.Err() != nil {
			return didWork, false, ctx.Err()
		}
		progressed, wakeRead, err := scanner.inspectHint(ctx, h)
		if errors.Is(err, errScanRunning) || errors.Is(err, errDisagreement) {
			break
		}
		if err != nil {
			slog.Warn("targeted folder inspection failed", "location", h.location, "folder", h.folder, "error", err)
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

// stabilitySnapshot records the size and version of every media-relevant,
// non-dot object in a listing so create-only hints can wait until writes stop.
func stabilitySnapshot(objects []store.Object) map[string]observedFile {
	snap := map[string]observedFile{}
	for _, obj := range objects {
		if hasDotPart(obj.Key) {
			continue
		}
		if !isVideo(obj.Key) && !isImage(obj.Key) && !isBesideCandidate(obj.Key) {
			continue
		}
		snap[obj.Key] = observedFile{Size: obj.Size, ETag: obj.ETag}
	}
	return snap
}

func isBesideCandidate(key string) bool {
	return library.BesideKind(key) != "" || strings.EqualFold(path.Ext(key), ".sub")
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

func (scanner *Scanner) inspectHint(ctx context.Context, h hintRow) (progressed bool, wakeRead bool, err error) {
	folder, ok := normalizeHintFolder(h.folder)
	if !ok {
		return true, false, deleteHintIfUnchanged(ctx, scanner.Pool, h)
	}
	files, declared := scanner.locationStore(h.location)
	if !declared {
		return true, false, deleteHintIfUnchanged(ctx, scanner.Pool, h)
	}
	objects, skipped, err := files.List(ctx, folder)
	if ctx.Err() != nil {
		return false, false, ctx.Err()
	}
	if err != nil {
		slog.Warn("hinted folder could not be listed; leaving catalogue unchanged",
			"location", h.location, "folder", folder, "error", faultWords(err))
		return true, false, deleteHintIfUnchanged(ctx, scanner.Pool, h)
	}
	for _, entry := range skipped {
		if entry.Key == folder && (entry.Kind == "unreadable" || entry.Kind == "link") {
			return true, false, deleteHintIfUnchanged(ctx, scanner.Pool, h)
		}
	}

	// Stability check for create-only hints: wait until every relevant file
	// shows identical size and ETag across two observations before reading.
	var snap map[string]observedFile
	if h.needsStability {
		snap = stabilitySnapshot(objects)
		if len(snap) == 0 {
			return true, false, deleteHintIfUnchanged(ctx, scanner.Pool, h)
		}
		if len(h.observed) == 0 || !snapshotStable(h.observed, snap) {
			if err := requeueHintUnstable(ctx, scanner.Pool, h, snap, scanner.stabilityBackoff(h.attempts)); err != nil {
				return false, false, err
			}
			return false, false, nil
		}
	}

	// Pre-load existing rows in this folder so readBefore matches full scans.
	existingReadKeys, existingByPlace, err := loadFolderReadInfo(ctx, scanner.Pool, h.location, folder, objects)
	if err != nil {
		return false, false, err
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
	}
	found.skip(h.location, skipped)
	found.add(h.location, objects)

	// Verify Stat and sample contentIdentity for new or changed videos outside
	// any database transaction.
	var ready []*foundFile
	var identities []string
	seenID := map[string]bool{}
	for _, file := range found.files {
		if existing, same := existingByPlace[place{file.Location, file.Key}]; same && existing.Token == file.Token && existing.Size == file.Size {
			file.Identity = existing.Identity
			ready = append(ready, file)
			continue
		}
		ok, updated, statErr := scanner.confirmStat(ctx, files, file)
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		if statErr != nil {
			if h.needsStability && (errors.Is(statErr, store.ErrNotFound) || errors.Is(statErr, store.ErrChanged)) {
				return false, false, requeueHintUnstable(ctx, scanner.Pool, h, snap, scanner.stabilityBackoff(h.attempts))
			}
			continue
		}
		if !ok {
			if h.needsStability {
				maps.Copy(snap, updated)
				return false, false, requeueHintUnstable(ctx, scanner.Pool, h, snap, scanner.stabilityBackoff(h.attempts))
			}
			continue
		}
		id, readErr := contentIdentity(ctx, files, file.video)
		if ctx.Err() != nil {
			return false, false, ctx.Err()
		}
		if readErr != nil {
			if h.needsStability && (errors.Is(readErr, store.ErrNotFound) || errors.Is(readErr, store.ErrChanged)) {
				return false, false, requeueHintUnstable(ctx, scanner.Pool, h, snap, scanner.stabilityBackoff(h.attempts))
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

	// Pre-measure dimensions of candidate wide pictures outside the commit tx.
	wideSizes := scanner.measureWideImages(ctx, files, found.images[h.location])
	if ctx.Err() != nil {
		return false, false, ctx.Err()
	}

	// Commit transaction: serialized against full-scan claims.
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
		woke, err := scanner.applyTargetedTx(ctx, tx, h, folder, found, identities, missingOnDisk, wideSizes)
		if err != nil {
			return err
		}
		wakeRead = woke
		return deleteHintTx(ctx, tx, h)
	})
	if err != nil {
		return false, false, err
	}
	return true, wakeRead, nil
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
	identities []string, missingOnDisk map[string]bool, wideSizes map[string]measuredWide) (wakeRead bool, err error) {
	var started time.Time
	if scanner.Now != nil {
		started = scanner.Now()
	} else if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&started); err != nil {
		return false, err
	}
	known := newCatalogue(started)
	known.found = found

	// Load scoped rows and titles needed to decide safely.
	if err := loadTargetedCatalogue(ctx, tx, known, h.location, folder, found, identities); err != nil {
		return false, err
	}
	var maxCreated int64
	if err := tx.QueryRow(ctx, "SELECT COALESCE(max(created), 0) FROM items").Scan(&maxCreated); err != nil {
		return false, err
	}
	known.newest = maxCreated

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

	for _, file := range found.files {
		at := place{file.Location, file.Key}
		existingAtPath := slices.Clone(known.rowsAt[at])
		slices.SortStableFunc(existingAtPath, func(a, b *row) int {
			return cmp.Or(cmp.Compare(stateOrder[a.State], stateOrder[b.State]), byAdded(a, b))
		})

		if len(existingAtPath) > 0 {
			// Same path already exists in the catalogue.
			r := existingAtPath[0]
			if r.Token == file.Token && r.Size == file.Size {
				r.file = file
				presentRows = append(presentRows, r)
				continue
			}
			// Same-path replacement / quality upgrade.
			if !known.canReplaceInPlace(r, file) {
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
			continue
		}

		// New path: strictly additive only when unambiguous and not a move,
		// rename, or missing-namesake replacement.
		owner := known.resolveNewTargeted(file, missingOnDisk)
		if owner == nil {
			continue
		}
		added := known.newRow(file, owner.ID)
		added.finishedState = statePresent
		added.finishedLocation = file.Location
		inserted = append(inserted, added)
		presentRows = append(presentRows, added)
		if owner.Kind == kindEpisode {
			if show := known.showOf(owner); show != nil {
				markShow(show.ID)
			}
		}
		if !file.unreadableKind() {
			wakeRead = true
		}
	}

	// Write newly created titles first (shows -> seasons -> episodes/films).
	for _, t := range known.ordered {
		if t.stored != nil {
			continue
		}
		if err := writeTitle(ctx, tx, t); err != nil {
			return false, err
		}
		stored := t.titleData
		t.stored = &stored
	}

	// Uncheck replaced copies before updating their rows so nothing read
	// earlier is ever reused.
	if len(toUncheck) > 0 {
		if _, err := uncheckListed(ctx, tx, toUncheck); err != nil {
			return false, err
		}
	}

	for _, r := range updated {
		if _, err := tx.Exec(ctx, `UPDATE media_sources SET object_etag = $2, size = $3, content_identity = $4,
				read_key = $5, state = 'present', awaited = false, lost_since_request = false, lost_location = NULL,
				finished_state = 'present', finished_location = $6, hidden_since = NULL,
				seen = ($4 <> '' AND EXISTS (SELECT 1 FROM readings WHERE content_identity = $4 AND fingerprint <> ''))
			WHERE id = $1::uuid`,
			r.ID, r.Token, r.Size, r.Identity, r.ReadKey, r.Location); err != nil {
			return false, err
		}
		if r.disc {
			if err := attachDisc(ctx, tx, r); err != nil {
				return false, err
			}
		} else {
			if err := detachDisc(ctx, tx, r.ID); err != nil {
				return false, err
			}
		}
	}

	for _, r := range inserted {
		if _, err := tx.Exec(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size,
				content_identity, read_key, state, awaited, lost_since_request, lost_location, finished_state, finished_location,
				changed_scan, added_at, seen)
			VALUES ($1, $2, $3, $4, $5, $5, $6, $7, $8, 'present', false, false, NULL, 'present', $3, 0, $9,
				($7 <> '' AND EXISTS (SELECT 1 FROM readings WHERE content_identity = $7 AND fingerprint <> '')))`,
			r.ID, r.Title, r.Location, r.Key, r.Token, r.Size, r.Identity, r.ReadKey, r.addedAt); err != nil {
			return false, err
		}
		if r.disc {
			if err := attachDisc(ctx, tx, r); err != nil {
				return false, err
			}
		}
	}

	if len(affectedShows) > 0 {
		if err := orderShows(ctx, tx, affectedShows); err != nil {
			return false, err
		}
	}

	// Attach added or changed sidecars (subtitles, external audio) without
	// deleting any absent sidecars.
	if len(presentRows) > 0 {
		wokeBeside, err := applyTargetedBeside(ctx, tx, presentRows)
		if err != nil {
			return false, err
		}
		wakeRead = wakeRead || wokeBeside
	}

	// Update local poster and wide artwork for films in this folder and shows
	// whose folder is this folder. Never clears an existing picture.
	if len(found.images[h.location]) > 0 {
		if err := applyTargetedArtwork(ctx, tx, known, h.location, folder, presentRows, wideSizes); err != nil {
			return false, err
		}
	}

	return wakeRead, nil
}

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

// resolveNewTargeted decides whether a newly listed file at a new path can be
// safely added without hiding, holding, renaming, splitting, joining, creating
// a duplicate title, or losing watch history. Returning nil defers the file to
// full reconciliation.
func (known *catalogue) resolveNewTargeted(file *foundFile, missingOnDisk map[string]bool) *title {
	read := file.read
	if read.Kind == kindFilm && (len(read.ConflictTMDB) > 0 || len(read.ConflictIMDb) > 0) {
		return nil
	}

	// 1. Check content_identity against the whole catalogue.
	if file.Identity != "" {
		holders := known.holders(file.Identity, read.Kind)
		if len(holders) > 1 {
			return nil
		}
		if len(holders) == 1 {
			holder := holders[0]
			if holder.MergedInto != "" || holder.Hidden {
				return nil
			}
			// If any existing file of this identity on this title is missing or
			// held, this is a move/rename — defer to full reconciliation.
			hasPresent := false
			for _, candidate := range known.byIdentity[file.Identity] {
				if candidate.Title != holder.ID {
					continue
				}
				if candidate.State == stateHeld || missingOnDisk[candidate.ID] {
					return nil
				}
				if candidate.State == statePresent {
					hasPresent = true
				}
			}
			if !hasPresent {
				return nil
			}
			if read.Kind == kindFilm {
				if holder.NameKey != read.key() || !identifiersAgree(holder.TMDB, holder.IMDb, read.TMDB, read.IMDb) {
					return nil
				}
				return holder
			}
			show := known.showOf(holder)
			if show == nil || !matchesShow(read.Show, show) || holder.Season != read.Season || holder.First != read.First || holder.Last != read.Last {
				return nil
			}
			return holder
		}
	}

	if read.Kind == kindFilm {
		return known.resolveNewFilmTargeted(file)
	}
	return known.resolveNewEpisodeTargeted(file)
}

func (known *catalogue) resolveNewFilmTargeted(file *foundFile) *title {
	read := file.read
	readKey := read.key()

	// Check identifier matches across all live films.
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
			return nil
		}
		if len(idMatches) == 1 {
			existing := idMatches[0]
			if existing.Hidden || existing.Label != read.Label || existing.NameKey != readKey ||
				!identifiersAgree(existing.TMDB, existing.IMDb, read.TMDB, read.IMDb) || known.hasWaitingRow(existing) {
				return nil
			}
			return existing
		}
	}

	// Check own-folder matches (e.g. a second edition/copy placed in the same
	// film folder with agreeing name/year/IDs).
	if own := known.filmInOwnFolder(file, nil); own != nil {
		if own.Hidden || known.hasWaitingRow(own) {
			return nil
		}
		return own
	}

	// Namesake guard: if ANY film (present, held, awaited, or hidden) shares
	// this name+year+label, or shares the name when either lacks a year, defer
	// to full reconciliation so no duplicate title is created and no watch
	// history is lost.
	if len(known.index.find(readKey)) > 0 {
		return nil
	}
	for _, other := range known.index.find(filmNameEntry(read.Name, read.Label)) {
		if read.Year == 0 || other.Year == 0 {
			return nil
		}
	}

	// Brand-new unambiguous film.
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

func (known *catalogue) resolveNewEpisodeTargeted(file *foundFile) *title {
	read := file.read

	// Find an existing live show matching cleanly without ambiguity.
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
					return nil
				}
			}
		}
		sameName := known.index.find(showNameEntry(read.Show.Name))
		for _, other := range sameName {
			if (other.Year == 0) != (read.Show.Year == 0) {
				return nil
			}
			if other.Year == read.Show.Year && !identifiersAgree(other.TMDB, other.IMDb, read.Show.TMDB, read.Show.IMDb) {
				return nil
			}
		}
		fitting := slices.DeleteFunc(slices.Clone(sameName), func(candidate *title) bool {
			return candidate.Year != read.Show.Year || !identifiersAgree(candidate.TMDB, candidate.IMDb, read.Show.TMDB, read.Show.IMDb)
		})
		if len(fitting) > 1 {
			return nil
		}
		if len(fitting) == 1 {
			show = fitting[0]
		} else {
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
		// An episode with these numbers already exists (present, held, or
		// hidden): defer to full reconciliation.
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

func applyTargetedBeside(ctx context.Context, tx pgx.Tx, presentRows []*row) (wakeRead bool, err error) {
	sourceIDs := make([]string, len(presentRows))
	var files []*foundFile
	for i, r := range presentRows {
		sourceIDs[i] = r.ID
		if r.file != nil {
			files = append(files, r.file)
		}
	}
	if _, err := uncheckListedBeside(ctx, tx, files); err != nil {
		return false, err
	}
	rows, err := tx.Query(ctx, `SELECT media_source_id::text, key, partner_key, COALESCE(checked_token, '')
		FROM side_files WHERE media_source_id = ANY($1::uuid[])`, sourceIDs)
	if err != nil {
		return false, err
	}
	holding := map[string]map[string]storedBeside{}
	for rows.Next() {
		var b storedBeside
		if err := rows.Scan(&b.sourceID, &b.key, &b.partner, &b.checked); err != nil {
			rows.Close()
			return false, err
		}
		if holding[b.sourceID] == nil {
			holding[b.sourceID] = map[string]storedBeside{}
		}
		holding[b.sourceID][b.key] = b
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	for _, copied := range presentRows {
		if copied.file == nil {
			continue
		}
		before := holding[copied.ID]
		for _, listed := range copied.file.beside {
			had, was := before[listed.File.Key]
			if was && had.checked == listed.Token() && had.partner == listed.Partner.Key {
				continue
			}
			if err := attachBeside(ctx, tx, copied.ID, listed); err != nil {
				return false, err
			}
			if !library.IsTextBeside(listed.File.Key) {
				wakeRead = true
			}
		}
	}
	return wakeRead, nil
}

func applyTargetedArtwork(ctx context.Context, tx pgx.Tx, known *catalogue, location, folder string, presentRows []*row, wideSizes map[string]measuredWide) error {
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
	for _, owner := range owners {
		if owner.stored == nil {
			continue
		}
		changed := false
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
		if changed {
			if err := writeTitle(ctx, tx, owner); err != nil {
				return err
			}
		}
	}
	return nil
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

	// 1. Existing rows inside the hinted folder (or matching listed keys if root).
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

	// 2. Existing rows sharing content_identity with any new/changed video.
	if len(identities) > 0 {
		rows, err := tx.Query(ctx, selectRowCols+"WHERE content_identity <> '' AND content_identity = ANY($1::text[]) ORDER BY added_at, store_key, location, id", identities)
		if err != nil {
			return err
		}
		if err := scanRows(rows); err != nil {
			return err
		}
	}

	// 3. Collect lookup keys for candidate new/changed videos.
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
			COALESCE(e.chosen_by_hand, false), COALESCE(e.local_name, i.name), COALESCE(e.local_year, 0),
			COALESCE(e.manual_name, i.name), COALESCE(e.manual_year, 0)
		FROM items i
		LEFT JOIN title_enrichment e ON e.item_id = i.id `

	loadedTitles := map[string]bool{}
	scanTitles := func(rows pgx.Rows) ([]string, error) {
		defer rows.Close()
		var ids []string
		var loaded title
		var hiddenSince *time.Time
		var chosenByHand bool
		var localName, manualName string
		var localYear, manualYear int
		_, err := pgx.ForEachRow(rows, []any{&loaded.ID, &loaded.created, &loaded.Kind, &loaded.Parent, &loaded.Name, &loaded.Year,
			&loaded.NameKey, &loaded.Label, &loaded.TMDB, &loaded.IMDb, &loaded.Season, &loaded.First, &loaded.Last,
			&loaded.LinkedTo, &loaded.MergedInto, &loaded.Hidden, &hiddenSince, &loaded.PictureLocation, &loaded.PictureKey, &loaded.PictureVersion,
			&loaded.Wide.Location, &loaded.Wide.Key, &loaded.Wide.Version, &loaded.Wide.Width, &loaded.Wide.Height, &loaded.Wide.Lettering,
			&chosenByHand, &localName, &localYear, &manualName, &manualYear},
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

	// Load candidate namesake / ID-matching films & shows.
	if len(nameKeys) > 0 || len(basePrefixes) > 0 || len(tmdbs) > 0 || len(imdbs) > 0 || len(showNamePrefixes) > 0 {
		prefixes := append(slices.Clone(basePrefixes), showNamePrefixes...)
		for i, p := range prefixes {
			// Escape literal characters inside fold(name) while keeping the trailing %.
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

	// Load titles for rows we already have, and walk up to seasons/shows.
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

	// Load seasons and episodes of every loaded show so seasonOf and episode
	// number checks see the full show.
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

	// Load media_sources for any loaded film titles so own-folder and
	// waiting-row checks see every copy of those films.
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
