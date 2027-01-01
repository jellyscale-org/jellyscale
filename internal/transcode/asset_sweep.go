package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/subtitles"
)

// assetState is what the sweep of the made location reads from Postgres after it
// has listed it, so that whatever is in the listing was put before the state
// that judges it.
type assetState struct {
	began     time.Time       // When the sweep began, before it listed anything.
	keep      map[string]bool // The keys, and chapter directories, of every current version.
	busy      []string        // Key prefixes that a queued or running job may be writing.
	unchecked []string        // Key prefixes of copies whose tracks are unknown.
	fonts     bool            // A fonts job runs, or ended since the sweep began: the fonts a manifest will name are not all named yet.
}

// listing is what a listing of the made location gave.
type listing struct {
	objects []store.Object
	// partial says a folder could not be read, so a manifest may not be listed.
	partial bool
}

// sweepAssets removes from the made location what no version of any file needs:
// the subtitle text, .sup copies, stored image tracks, bitmap cue manifests and
// window packs, fonts manifest and chapter pictures of a file that was removed
// (its item deleted) or of the previous version of a changed file, and the fonts
// that no remaining manifest names. The location is listed once, then Postgres is
// read (a handful of queries, however many films), and only then is anything
// removed: a sweep that cannot do both removes nothing.
func (w *Worker) sweepAssets(ctx context.Context) {
	made := w.Sources.Made
	locks := &assetLocks{pool: w.Pool}
	defer locks.close()
	var began time.Time
	if err := w.Pool.QueryRow(ctx, "SELECT now()").Scan(&began); err != nil {
		w.logSweepFailure(ctx, "asset store "+made, err)
		return
	}
	assets, err := w.Media(made)
	if err != nil {
		w.logSweepFailure(ctx, "asset store "+made, fmt.Errorf("listing it: %w", err))
		return
	}
	objects, skipped, err := assets.List(ctx, "")
	if err != nil {
		w.logSweepFailure(ctx, "asset store "+made, fmt.Errorf("listing it: %w", err))
		return
	}
	found := listing{objects, slices.ContainsFunc(skipped, func(entry store.Skipped) bool { return entry.Kind == "unreadable" })}
	state, err := w.readAssetState(ctx, began)
	if err == nil {
		err = w.sweepAssetStore(ctx, locks, made, assets, found, state)
	}
	if err == nil && !found.partial {
		err = w.forgetLostPictures(ctx, objects, began)
	}
	if err != nil {
		w.logSweepFailure(ctx, "asset store "+made, err)
	}
}

// tracksKnown are the states of a checked copy's reading that say what its tracks
// are. A copy in any other state, or unchecked, loses nothing to the sweep.
const tracksKnown = `('read', 'unsupported')`

func (w *Worker) readAssetState(ctx context.Context, began time.Time) (assetState, error) {
	state := assetState{began: began, keep: map[string]bool{}}
	rows, err := w.Pool.Query(ctx, `SELECT m.id::text, m.object_etag,
			c.id IS NOT NULL, COALESCE(c.tracks, '{}'::jsonb), `+library.BesideColumn("m")+`
		FROM media_sources m
		LEFT JOIN checked_sources c ON c.id = m.id AND c.reading_state IN `+tracksKnown)
	if err != nil {
		return state, err
	}
	for rows.Next() {
		var src media.Source
		var checked bool
		var reading media.Reading
		var beside library.Besides
		if err := rows.Scan(&src.ID, &src.ETag, &checked, &reading, &beside); err != nil {
			rows.Close()
			return state, err
		}
		if !checked {
			state.unchecked = append(state.unchecked,
				"subtitles/"+src.ID+"/",
				"attachments/"+src.ID+"/",
				"chapters/"+src.ID+"/",
			)
			continue
		}
		// A file beside the film is named by its fingerprint, which the key takes from here.
		besideStreams, unknown := beside.Streams()
		if unknown {
			// Which subtitles were made from that file is not known until it is
			// checked and read.
			state.unchecked = append(state.unchecked, "subtitles/"+src.ID+"/")
		}
		src.Streams = append(reading.Streams(), besideStreams...)
		for _, stream := range src.Streams {
			if stream.Type != "Subtitle" {
				continue
			}
			state.keep[subtitles.Key(src, stream.Index)] = true
			state.keep[subtitles.WebVTTKey(src, stream.Index)] = true
			state.keep[subtitles.DerivedKey(src, stream.Index)] = true
			state.keep[subtitles.SupKey(src, stream.Index)] = true
			state.keep[subtitles.ImageKey(src, stream.Index)] = true
			state.keep[subtitles.BitmapManifestKey(src, stream.Index)] = true
			state.keep[subtitles.BitmapWindowPrefix(src, stream.Index)] = true
		}
		state.keep[subtitles.FontsKey(src.ID, src.ETag)] = true
		state.keep[library.ChapterDir(src.ID, src.ETag)] = true
	}
	if err := rows.Err(); err != nil {
		return state, err
	}

	// A job writes under its source's prefix, and the fonts job puts the fonts
	// before the manifest that names them, so while one runs (or has ended since
	// the sweep began, with its manifest put after the listing) no font is
	// judged.
	rows, err = w.Pool.Query(ctx, `SELECT kind, source_id FROM subtitle_jobs
		WHERE state IN ('queued', 'running') OR (kind = 'fonts' AND ended_at >= $1)`, began)
	if err != nil {
		return state, err
	}
	for rows.Next() {
		var kind, source string
		if err := rows.Scan(&kind, &source); err != nil {
			rows.Close()
			return state, err
		}
		state.fonts = state.fonts || kind == "fonts"
		state.busy = append(state.busy, jobPrefix(kind, source))
	}
	if err := rows.Err(); err != nil {
		return state, err
	}
	// Live stills are kept in one bulk read, so the sweep never asks per still
	// whether a cached still belongs to a title.
	rows, err = w.Pool.Query(ctx, `SELECT e.still_key FROM title_enrichment e
		JOIN items i ON i.id = e.item_id
		LEFT JOIN items p ON p.id = i.parent_id
		LEFT JOIN items g ON g.id = p.parent_id
		WHERE e.still_key IS NOT NULL
			AND (i.hidden_since IS NULL OR i.hidden_since > now() - interval '30 days')
			AND (p.id IS NULL OR p.hidden_since IS NULL OR p.hidden_since > now() - interval '30 days')
			AND (g.id IS NULL OR g.hidden_since IS NULL OR g.hidden_since > now() - interval '30 days')`)
	if err != nil {
		return state, err
	}
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return state, err
		}
		state.keep[key] = true
	}
	if err := rows.Err(); err != nil {
		return state, err
	}
	// Live provider pictures likewise. The sweep keeps one a day longer than the
	// reader serves it (see pictureWantedSQL).
	rows, err = w.Pool.Query(ctx, `SELECT p.key FROM title_provider_pictures p
		JOIN items i ON i.id = p.item_id
		WHERE p.fetched_at > now() - interval '151 days'
			AND (i.hidden_since IS NULL OR i.hidden_since > now() - interval '30 days')`)
	if err != nil {
		return state, err
	}
	pictures, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return state, err
	}
	for _, key := range pictures {
		state.keep[key] = true
	}
	folders, err := w.pictureFolders(ctx)
	if err != nil {
		return state, err
	}
	for _, folder := range folders {
		state.keep[folder] = true
	}
	return state, nil
}

// jobPrefix is the key prefix a job of the kind writes under.
func jobPrefix(kind, source string) string {
	switch kind {
	case "fonts":
		return "attachments/" + source + "/"
	case "chapters":
		return "chapters/" + source + "/"
	}
	return "subtitles/" + source + "/"
}

func hasStemExt(name, ext string) bool {
	return len(name) > len(ext) && !strings.HasPrefix(name, ".") && strings.HasSuffix(name, ext)
}

func isBitmapManifestName(name string) bool {
	return hasStemExt(name, ".bitmap.json")
}

func isBitmapPackName(name string) bool {
	stem, ok := strings.CutSuffix(name, ".pack")
	if !ok || strings.HasPrefix(stem, ".") {
		return false
	}
	prefix, winStr, ok := strings.Cut(stem, ".win.")
	if !ok || prefix == "" || winStr == "" {
		return false
	}
	if len(winStr) > 1 && winStr[0] == '0' {
		return false
	}
	for i := range len(winStr) {
		if winStr[i] < '0' || winStr[i] > '9' {
			return false
		}
	}
	return true
}

func bitmapPackPrefix(key string) string {
	dir, name := path.Split(key)
	if !isBitmapPackName(name) {
		return ""
	}
	prefix, _, _ := strings.Cut(name, ".win.")
	return dir + prefix + ".win."
}

// canonicalID says whether s is an id spelled as the server writes one: lower
// case, with hyphens. uuid.Parse reads more (urn:uuid:<id>, braces, capitals, no
// hyphens, any 38 bytes around an id), and Postgres refuses some of what it reads.
func canonicalID(s string) bool {
	id, err := uuid.Parse(s)
	return err == nil && id.String() == s
}

// assetKind says what an object of an asset store is, or "" for one that is
// none of what the sweep judges (an operator's own file, a temporary file, one
// whose owner folder is not an id as the server writes it): the sweep never
// removes what it does not know.
func assetKind(key string) string {
	parts := strings.Split(key, "/")
	switch {
	case len(parts) == 4 && parts[0] == "subtitles" && canonicalID(parts[1]) && parts[2] != "" && (isBitmapManifestName(parts[3]) || isBitmapPackName(parts[3])):
		return "bitmap"
	case len(parts) == 4 && parts[0] == "subtitles" && canonicalID(parts[1]) && parts[2] != "" && (hasStemExt(parts[3], ".json") || hasStemExt(parts[3], ".vtt")):
		return "subtitles"
	case len(parts) == 4 && parts[0] == "subtitles" && canonicalID(parts[1]) && parts[2] != "" && hasStemExt(parts[3], ".sup"):
		return "sup"
	case len(parts) == 4 && parts[0] == "subtitles" && canonicalID(parts[1]) && parts[2] != "" && hasStemExt(parts[3], ".mkv"):
		return "tracks"
	case len(parts) == 3 && parts[0] == "attachments" && canonicalID(parts[1]) && hasStemExt(parts[2], ".fonts"):
		return "manifests"
	case len(parts) == 2 && parts[0] == "fonts" && parts[1] != "":
		return "fonts"
	case len(parts) == 4 && parts[0] == "chapters" && canonicalID(parts[1]) && parts[2] != "" && hasStemExt(parts[3], ".jpg"):
		return "chapters"
	case len(parts) == 4 && parts[0] == "metadata" && parts[1] == "stills" && canonicalID(parts[2]) && parts[3] != "":
		return "stills"
	case len(parts) == 4 && parts[0] == "metadata" && (parts[1] == "posters" || parts[1] == "backdrops") && canonicalID(parts[2]) && parts[3] != "":
		return "pictures"
	case len(parts) == 3 && parts[0] == "artwork" && isSHA256(parts[1]) && parts[2] != "" && !strings.HasPrefix(parts[2], "."):
		return "artwork"
	}
	return ""
}

func (w *Worker) sweepAssetStore(ctx context.Context, locks *assetLocks, uri string, assets store.Store, found listing, state assetState) error {
	current := state.keep
	var kept []string // The manifests that stay, which name the fonts that stay.
	var remove []store.Object
	var fonts []store.Object
	unknown := 0 // The objects that are none of what the sweep judges, which it leaves.
	for _, object := range found.objects {
		kind := assetKind(object.Key)
		if kind == "" {
			unknown++
			if w.Log != nil {
				w.Log.Debug("skipping an unknown asset store object", "store", uri, "key", object.Key)
			}
			continue
		}
		if keyUnder(state.busy, object.Key) || keyUnder(state.unchecked, object.Key) {
			if kind == "manifests" {
				kept = append(kept, object.Key)
			}
			continue
		}
		switch kind {
		case "fonts":
			fonts = append(fonts, object)
		case "chapters", "artwork": // Kept or removed by the folder.
			if !current[path.Dir(object.Key)] {
				remove = append(remove, object)
			}
		case "bitmap":
			if !current[object.Key] && !current[bitmapPackPrefix(object.Key)] {
				remove = append(remove, object)
			}
		default:
			if current[object.Key] {
				if kind == "manifests" {
					kept = append(kept, object.Key)
				}
			} else {
				remove = append(remove, object)
			}
		}
	}
	removed := map[string]int{}
	spared, failure := w.deleteOrphans(ctx, locks, uri, assets, remove, state.began, removed)
	// A font is reached only through a manifest, so the fonts are judged last, by
	// every manifest that stays: one meant to be removed and spared included.
	if failure == nil && len(fonts) > 0 && !state.fonts && !found.partial {
		orphans := w.unnamedFonts(ctx, uri, assets, fonts, append(kept, spared...))
		_, failure = w.deleteOrphans(ctx, locks, uri, assets, orphans, state.began, removed)
	}
	if w.Log != nil {
		w.Log.Info("swept an asset store", "store", uri, "subtitles", removed["subtitles"], "sup", removed["sup"], "tracks", removed["tracks"],
			"bitmap", removed["bitmap"], "fonts", removed["fonts"], "chapters", removed["chapters"], "manifests", removed["manifests"],
			"stills", removed["stills"], "pictures", removed["pictures"], "artwork", removed["artwork"], "unknown", unknown)
	}
	return failure
}

// deleteOrphans removes each object that is still wanted by nothing, counts by
// kind those it removed, and returns the manifests it spared. It stops at the
// first failure.
func (w *Worker) deleteOrphans(ctx context.Context, locks *assetLocks, uri string, assets store.Store, orphans []store.Object,
	began time.Time, removed map[string]int) (spared []string, err error) {
	for _, object := range orphans {
		gone, err := w.deleteAsset(ctx, locks, uri, assets, object.Key, began)
		if err != nil {
			return spared, err
		}
		kind := assetKind(object.Key)
		switch {
		case gone:
			removed[kind]++
		case kind == "manifests":
			spared = append(spared, object.Key)
		}
	}
	return spared, nil
}

// unnamedFonts are the fonts that none of the manifests names. Reading them
// costs a request each, so it is for a store that has fonts and a sweep that may
// judge them. With one that can't be read, no font is unnamed.
func (w *Worker) unnamedFonts(ctx context.Context, uri string, assets store.Store, fonts []store.Object, manifests []string) []store.Object {
	named := map[string]bool{}
	for _, key := range manifests {
		sums, err := readManifest(ctx, assets, key)
		if err != nil {
			if w.Log != nil {
				w.Log.Warn("a fonts manifest could not be read, so no font of this store is removed", "store", uri, "manifest", key, "error", err)
			}
			return nil
		}
		for _, sum := range sums {
			named[subtitles.FontKey(sum)] = true
		}
	}
	return slices.DeleteFunc(fonts, func(font store.Object) bool { return named[font.Key] })
}

// deleteAsset removes an orphan of the sweep's listing unless it has been put
// again since the sweep read its state: a job writes under keys that an earlier
// version used, so each object is asked for once more, with a keyed query (never
// a read of every film). The object is held under its owner's asset lock (see
// lockedAssets) from the question to the delete, so a job that starts then puts
// after the delete, not between the question and it. A lock that is held is a
// put in flight, and the object is left for the next sweep. It reports whether
// the object was removed.
func (w *Worker) deleteAsset(ctx context.Context, locks *assetLocks, uri string, assets store.Store, key string, began time.Time) (bool, error) {
	kind := assetKind(key)
	if kind == "" {
		return false, nil
	}
	lock, err := locks.get(ctx)
	if err != nil {
		return false, err
	}
	defer locks.unlockAll(ctx)
	ok, err := lock.Try(ctx, assetLockName(key))
	if err != nil || !ok {
		return false, err
	}
	wanted, err := w.assetWanted(ctx, kind, assetOwner(key, kind), key, began)
	if err != nil || wanted {
		return false, err
	}
	return true, assets.Delete(ctx, key)
}

// assetLockName names the advisory lock of the objects a job puts and the sweep
// deletes: those of one source or title, and all fonts together, since a font
// belongs to no source.
func assetLockName(key string) string {
	return "asset:" + assetOwner(key, assetKind(key))
}

// assetOwner is the id whose lock serializes a key's puts and deletes: a still
// belongs to its episode id, under metadata/stills/<id>/..., and a provider
// picture to its title's, under metadata/posters/<id>/..., not "stills" or
// "posters".
func assetOwner(key, kind string) string {
	parts := strings.Split(key, "/")
	switch kind {
	case "stills", "pictures":
		if len(parts) < 3 {
			return ""
		}
		return parts[2]
	case "fonts":
		return "fonts"
	case "subtitles", "sup", "tracks", "bitmap", "manifests", "chapters", "artwork":
		if len(parts) < 2 {
			return ""
		}
		return parts[1]
	default:
		return ""
	}
}

// lockedAssets is an asset store whose puts of what a job writes hold the
// object's asset lock for the put alone, so the sweep never deletes between
// asking for an object and removing it while a put of it lands. Puts share the
// lock, so that a frozen worker's holds up the sweep and no other put.
type lockedAssets struct {
	store.Store
	pool *pgxpool.Pool
}

func (l lockedAssets) Put(ctx context.Context, key string, body io.Reader) error {
	if assetKind(key) == "" {
		return l.Store.Put(ctx, key, body)
	}
	// A session's lock, since no transaction may be open while a store is written.
	conn, err := l.pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer unlockAndRelease(ctx, conn)
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock_shared(hashtextextended($1, 0))", assetLockName(key)); err != nil {
		return err
	}
	return l.Store.Put(ctx, key, body)
}

// unlockAndRelease gives a pooled connection back with no lock held. One that cannot unlock is closed, which unlocks.
func unlockAndRelease(ctx context.Context, conn *pgxpool.Conn) {
	ctx = context.WithoutCancel(ctx)
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock_all()"); err != nil {
		conn.Conn().Close(ctx) //nolint:errcheck
	}
	conn.Release()
}

// jobAssets opens the asset store of a job's put.
func (w *Worker) jobAssets(uri string) (store.Store, error) {
	assets, err := w.Media(uri)
	if err != nil {
		return nil, err
	}
	return lockedAssets{assets, w.Pool}, nil
}

// leasedAssets is jobAssets for the puts of subtitle job key, which this worker
// runs: a put only lands while the worker still holds the job's lease, so a worker
// that was replaced while it read the film (the lease keeper has not yet told it)
// stores nothing.
func (w *Worker) leasedAssets(uri, key string) (store.Store, error) {
	assets, err := w.jobAssets(uri)
	if err != nil {
		return nil, err
	}
	return leasedAssets{assets, w.Pool, key, w.ID}, nil
}

type leasedAssets struct {
	store.Store
	pool        *pgxpool.Pool
	job, worker string
}

func (l leasedAssets) Put(ctx context.Context, key string, body io.Reader) error {
	var held bool
	if err := l.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM subtitle_jobs WHERE key = $1 AND worker = $2 AND state = 'running'
		AND lease_expires_at > now())`, l.job, l.worker).Scan(&held); err != nil {
		return err
	}
	if !held {
		return errors.New("the job's lease is no longer this worker's, so nothing is stored")
	}
	return l.Store.Put(ctx, key, body)
}

// assetLocks is the one connection a sweep takes its delete locks on, however
// many objects it deletes: opened when the first is needed, outside the pool, so
// that the pool stays whole for the questions asked while a lock is held.
type assetLocks struct {
	pool *pgxpool.Pool
	lock *db.Lock
}

func (a *assetLocks) get(ctx context.Context) (*db.Lock, error) {
	if a.lock == nil {
		lock, err := db.NewLock(ctx, a.pool)
		if err != nil {
			return nil, err
		}
		a.lock = lock
	}
	return a.lock, nil
}

// unlockAll gives back what the last object took, so that nothing is held into
// the next. A connection that cannot do it is closed, which ends the locks, and
// the next object opens another.
func (a *assetLocks) unlockAll(ctx context.Context) {
	if err := a.lock.UnlockAll(context.WithoutCancel(ctx)); err != nil {
		a.close()
	}
}

func (a *assetLocks) close() {
	if a.lock != nil {
		a.lock.Release()
		a.lock = nil
	}
}

// assetWanted asks Postgres about one object: whether its copy is unchecked,
// whether the source's current version has the object, and whether a job of
// the source (for a font, any fonts job) is writing it or ended since the sweep
// began.
func (w *Worker) assetWanted(ctx context.Context, kind, id, key string, began time.Time) (bool, error) {
	if kind == "stills" {
		// Keep a cached still while its enrichment row references it and its
		// title has not been hidden past the 30-day removal window.
		var live bool
		err := w.Pool.QueryRow(ctx, stillWantedSQL, key, id).Scan(&live)
		return live, err
	}
	if kind == "pictures" {
		var live bool
		err := w.Pool.QueryRow(ctx, pictureWantedSQL, key, id).Scan(&live)
		return live, err
	}
	if kind == "artwork" {
		// A folder is named by one version of one picture, which a title can get
		// back while the sweep runs. The job's row goes once no title has it.
		var kept bool
		err := w.Pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM subtitle_jobs WHERE key = $1 AND kind = 'pictures')",
			path.Dir(key)).Scan(&kept)
		return kept, err
	}
	if kind == "fonts" {
		var running bool
		err := w.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM subtitle_jobs WHERE kind = 'fonts'
			AND (state IN ('queued', 'running') OR ended_at >= $1))`, began).Scan(&running)
		return running, err
	}
	uid, err := uuid.Parse(id)
	if err != nil {
		return true, nil // An owner that is no id is not the sweep's to remove.
	}
	rows, err := w.Pool.Query(ctx, `SELECT kind FROM subtitle_jobs WHERE source_id = $1
		AND (state IN ('queued', 'running') OR (kind = 'fonts' AND ended_at >= $2))`, uid, began)
	if err != nil {
		return false, err
	}
	kinds, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	for _, kind := range kinds {
		if strings.HasPrefix(key, jobPrefix(kind, id)) {
			return true, nil
		}
	}
	src := media.Source{ID: id}
	// One statement: asked in two, a copy checked in between would answer no to
	// both. No reading means its tracks are unknown.
	var reading *media.Reading
	var beside library.Besides
	err = w.Pool.QueryRow(ctx, `SELECT object_etag,
			(SELECT COALESCE(checked.tracks, '{}'::jsonb) FROM checked_sources checked
				WHERE checked.id = media_sources.id AND checked.reading_state IN `+tracksKnown+`), `+library.BesideColumn("media_sources")+`
		FROM media_sources WHERE id = $1`, uid).Scan(&src.ETag, &reading, &beside)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if reading == nil {
		return true, nil
	}
	besideStreams, unknown := beside.Streams()
	if unknown && kind != "chapters" {
		return true, nil
	}
	src.Streams = append(reading.Streams(), besideStreams...)
	for _, stream := range src.Streams {
		if stream.Type != "Subtitle" {
			continue
		}
		if key == subtitles.Key(src, stream.Index) || key == subtitles.WebVTTKey(src, stream.Index) ||
			key == subtitles.DerivedKey(src, stream.Index) || key == subtitles.SupKey(src, stream.Index) || key == subtitles.ImageKey(src, stream.Index) ||
			key == subtitles.BitmapManifestKey(src, stream.Index) ||
			bitmapPackPrefix(key) == subtitles.BitmapWindowPrefix(src, stream.Index) {
			return true, nil
		}
	}
	return key == subtitles.FontsKey(src.ID, src.ETag) || path.Dir(key) == library.ChapterDir(src.ID, src.ETag), nil
}

const stillWantedSQL = `SELECT EXISTS (
	SELECT 1 FROM title_enrichment e
	JOIN items i ON i.id = e.item_id
	LEFT JOIN items p ON p.id = i.parent_id
	LEFT JOIN items g ON g.id = p.parent_id
	WHERE e.item_id = $2::uuid AND e.still_key = $1
		AND (i.hidden_since IS NULL OR i.hidden_since > now() - interval '30 days')
		AND (p.id IS NULL OR p.hidden_since IS NULL OR p.hidden_since > now() - interval '30 days')
		AND (g.id IS NULL OR g.hidden_since IS NULL OR g.hidden_since > now() - interval '30 days')
)`

// A provider picture is kept while its title's row names it, for a day past the
// 150 days the readers serve it (collection.ProviderPictureDays), so the sweep
// never removes what a viewer is still served, and while its title is not hidden
// past the removal window. The sweep needs no provider key, so a picture the
// enricher can no longer renew still goes within the provider's limit.
const pictureWantedSQL = `SELECT EXISTS (
	SELECT 1 FROM title_provider_pictures p
	JOIN items i ON i.id = p.item_id
	WHERE p.item_id = $2::uuid AND p.key = $1
		AND p.fetched_at > now() - interval '151 days'
		AND (i.hidden_since IS NULL OR i.hidden_since > now() - interval '30 days')
)`

func keyUnder(prefixes []string, key string) bool {
	for _, prefix := range prefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// readManifest returns the hash of each font a fonts manifest names. A manifest
// that is gone names none, and one that does not parse is an error: the job
// would replace it, but this sweep cannot say what it named.
func readManifest(ctx context.Context, assets store.Store, key string) ([]string, error) {
	body, _, err := assets.Open(ctx, key, 0, "")
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer body.Close()
	var listed map[int]string
	if err := json.NewDecoder(body).Decode(&listed); err != nil {
		return nil, err
	}
	sums := make([]string, 0, len(listed))
	for _, sum := range listed {
		sums = append(sums, sum)
	}
	return sums, nil
}
