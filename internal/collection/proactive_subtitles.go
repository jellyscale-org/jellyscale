package collection

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/watch"
)

const (
	// StorageLocal identifies locally watchable disk filesystems.
	StorageLocal = "local"
	// StorageNAS identifies network, FUSE, or unclassified disk mounts.
	StorageNAS = "nas"
	// StorageS3 identifies object-storage locations.
	StorageS3 = "s3"

	// SubtitlePrepAuto enables storage-aware defaults: local and NAS prepare
	// embedded and beside-text subtitles (NAS with conservative concurrency);
	// S3 prepares beside-text subtitles only.
	SubtitlePrepAuto = "auto"
	// SubtitlePrepOn forces proactive subtitle preparation including full-file
	// embedded extraction (even on S3).
	SubtitlePrepOn = "on"
	// SubtitlePrepOff disables proactive subtitle preparation for the location.
	SubtitlePrepOff = "off"

	subtitlePriorityProactive = 10
	subtitlePriorityBackfill  = 20
	proactiveTransientRetry   = 30 * time.Second
	speculativeMaxAttempts    = 3
	subtitleNotifyChannel     = "jellyscale_transcode"
	subtitleNotifyPayload     = "subtitle"
)

// StorageClass classifies a location as local disk, NAS, or S3. A disk
// location is NAS, which is shared storage, when its folder or any mount below
// it can't be watched: network, FUSE and unclassified filesystems.
func (loc Location) StorageClass() string {
	if loc.Class != "" {
		return loc.Class
	}
	if loc.Kind == "s3" {
		return StorageS3
	}
	if loc.Path == "" {
		return StorageLocal
	}
	probe, mounts := loc.ProbeFS, loc.Mounts
	if probe == nil {
		probe = watch.ProbeFS
	}
	if mounts == nil {
		mounts = watch.MountsBelow
	}
	if !probe(loc.Path).Watchable {
		return StorageNAS
	}
	below, err := mounts(loc.Path)
	if err != nil {
		slog.Warn("reading the mounts below a location failed, so it counts as shared storage", "location", loc.Name, "error", err)
		return StorageNAS
	}
	for _, mount := range below {
		if !probe(mount).Watchable {
			return StorageNAS
		}
	}
	return StorageLocal
}

// SubtitlePrepPolicy returns whether proactive background preparation should
// enqueue full-file embedded subtitle jobs and beside-text subtitle jobs for
// this location.
func (loc Location) SubtitlePrepPolicy() (embedded, beside bool) {
	mode := loc.PrepareSubtitles
	if mode == "" {
		mode = SubtitlePrepAuto
	}
	switch mode {
	case SubtitlePrepOff:
		return false, false
	case SubtitlePrepOn:
		return true, true
	default:
		// Not StorageClass, which looks at filesystems: only the kind makes it S3.
		if loc.Kind == "s3" {
			return false, true
		}
		return true, true
	}
}

type prepPolicy struct {
	embedded bool
	beside   bool
}

func storagePolicies(locations []Location) map[string]prepPolicy {
	policies := make(map[string]prepPolicy, len(locations))
	for _, loc := range locations {
		embedded, beside := loc.SubtitlePrepPolicy()
		policies[loc.Name] = prepPolicy{embedded: embedded, beside: beside}
	}
	return policies
}

func (reader *Reader) prepPolicyFor(name string) prepPolicy {
	loc, ok := reader.locationByName(name)
	if !ok {
		return prepPolicy{}
	}
	embedded, beside := loc.SubtitlePrepPolicy()
	return prepPolicy{embedded: embedded, beside: beside}
}

func (reader *Reader) locationByName(name string) (Location, bool) {
	for _, declared := range reader.Locations {
		if declared.Name == name {
			return declared, true
		}
	}
	return Location{}, false
}

// firstEmbeddedTextIndex returns the stream index of the first extractable
// embedded text subtitle track, or -1 if the reading has none.
func firstEmbeddedTextIndex(reading media.Reading) int {
	for _, t := range reading.Tracks {
		if t.Kind == "subtitle" && t.Text && !t.Beside && !t.Unreadable {
			return t.Index
		}
	}
	return -1
}

// needsProactiveImages reports whether a reading contains at least one
// qualifying cue-less embedded bitmap track that benefits from proactive
// ImagesKey (.mkv) extraction. Indexed MKV bitmap tracks (which already have
// ranged cue points in cues) are skipped.
//
// Forced and SDH/accessibility cue-less bitmap tracks always qualify. Default
// tracks qualify when includeDefault is true (no active profile requesting
// subtitles has a preferred language set, or no active profile requests
// subtitles). Preferred-language tracks qualify when preferredLangs is non-empty.
func needsProactiveImages(container string, reading media.Reading, cues library.ImageCues, preferredLangs []string, includeDefault bool) bool {
	for _, t := range reading.Tracks {
		if t.Kind != "subtitle" || !t.Image || t.Beside || t.Fingerprint != "" || t.Unreadable {
			continue
		}
		// Indexed MKV bitmap tracks already use fast ranged cue reads.
		if container == "mkv" && len(cues[t.Index].Points) > 0 {
			continue
		}
		forced := t.Forced || media.IsForcedTitle(t.Title)
		sdh := t.HearingImpaired || t.HearingImpairedFromTitle || media.IsSDHTitle(t.Title)
		if forced || sdh {
			return true
		}
		if includeDefault && t.Default {
			return true
		}
		if len(preferredLangs) > 0 && matchesPreferredLanguage(t.Language, preferredLangs) {
			return true
		}
	}
	return false
}

// matchesPreferredLanguage checks whether trackLang matches any preferred
// language tag on exact canonical tag or base language code.
func matchesPreferredLanguage(trackLang string, preferred []string) bool {
	normTrack := library.NormalizeLanguage(trackLang)
	if normTrack == "" {
		return false
	}
	trackBase, _, _ := strings.Cut(normTrack, "-")
	for _, pref := range preferred {
		normPref := library.NormalizeLanguage(pref)
		if normPref == "" {
			continue
		}
		if normTrack == normPref {
			return true
		}
		prefBase, _, _ := strings.Cut(normPref, "-")
		if trackBase == prefBase {
			return true
		}
	}
	return false
}

func hasCandidateCuelessBitmap(container string, reading media.Reading, cues library.ImageCues) bool {
	for _, t := range reading.Tracks {
		if t.Kind != "subtitle" || !t.Image || t.Beside || t.Fingerprint != "" || t.Unreadable {
			continue
		}
		if container == "mkv" && len(cues[t.Index].Points) > 0 {
			continue
		}
		return true
	}
	return false
}

// enqueueProactiveSubtitlesTx queues proactive subtitle jobs inside tx for a
// checked and read copy and any ready beside-text files attached to it. Corrupt
// JSON payloads are logged and skipped so discovery still publishes; transient
// database errors are returned so the transaction rolls back and retries.
func enqueueProactiveSubtitlesTx(ctx context.Context, tx pgx.Tx, locationName string, policy prepPolicy, sourceID string) (bool, error) {
	if !policy.embedded && !policy.beside {
		return false, nil
	}
	queued := false
	if policy.embedded {
		q, err := enqueueEmbeddedProactiveTx(ctx, tx, locationName, sourceID)
		if err != nil {
			return false, err
		}
		queued = queued || q
	}
	if policy.beside {
		q, err := enqueueAllBesideProactiveTx(ctx, tx, locationName, sourceID)
		if err != nil {
			return false, err
		}
		queued = queued || q
	}
	return queued, nil
}

// enqueueProactiveForReadingTx queues proactive subtitle jobs inside tx for
// every checked, present copy attached to readingID in the given locations.
func enqueueProactiveForReadingTx(ctx context.Context, tx pgx.Tx, readingID string, locationNames []string, policies map[string]prepPolicy) (bool, error) {
	type copyLoc struct{ ID, Location string }
	rows, err := tx.Query(ctx, `SELECT id::text, location FROM checked_sources
		WHERE reading_id = $1::uuid AND state = 'present' AND reading_state = 'read' AND location = ANY($2)`,
		readingID, locationNames)
	if err != nil {
		return false, err
	}
	copies, err := pgx.CollectRows(rows, pgx.RowToStructByPos[copyLoc])
	if err != nil {
		return false, err
	}
	queued := false
	for _, c := range copies {
		q, err := enqueueProactiveSubtitlesTx(ctx, tx, c.Location, policies[c.Location], c.ID)
		if err != nil {
			return false, err
		}
		queued = queued || q
	}
	return queued, nil
}

// enqueueProactiveBesideTx queues proactive preparation inside tx for one
// checked beside-text subtitle file if its watermark does not match both
// side_files.checked_token and media_sources.object_etag.
func enqueueProactiveBesideTx(ctx context.Context, tx pgx.Tx, locationName string, policy prepPolicy, sourceID, sideKey string) (bool, error) {
	if !policy.beside {
		return false, nil
	}
	return enqueueOneBesideProactiveTx(ctx, tx, locationName, sourceID, sideKey)
}

// enqueueProactiveSubtitles queues proactive subtitle jobs for a checked and
// read copy in its own short transaction (used by direct callers/tests).
func (reader *Reader) enqueueProactiveSubtitles(ctx context.Context, locationName, sourceID string) {
	policy := reader.prepPolicyFor(locationName)
	if !policy.embedded && !policy.beside {
		return
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordBound)
	defer cancel()
	var queued bool
	err := pgx.BeginFunc(bounded, reader.Pool, func(tx pgx.Tx) error {
		var err error
		queued, err = enqueueProactiveSubtitlesTx(bounded, tx, locationName, policy, sourceID)
		return err
	})
	if err != nil {
		slog.Warn("queueing proactive subtitle preparation failed", "location", locationName, "copy", sourceID, "error", err)
		return
	}
	if queued {
		notifySubtitleHint(bounded, reader.Pool)
	}
}

func enqueueEmbeddedProactiveTx(ctx context.Context, tx pgx.Tx, locationName, sourceID string) (bool, error) {
	var itemID, etag, container string
	var subPrepared, imgPrepared *string
	var rawTracks, rawCues []byte
	err := tx.QueryRow(ctx, `SELECT c.item_id::text, c.object_etag, m.subtitles_prepared_etag, m.images_prepared_etag,
			COALESCE(c.container, ''), COALESCE(c.tracks, '{}'::jsonb), c.image_cues
		FROM checked_sources c
		JOIN media_sources m ON m.id = c.id
		WHERE c.id = $1::uuid AND c.state = 'present' AND c.reading_state = 'read'`, sourceID).
		Scan(&itemID, &etag, &subPrepared, &imgPrepared, &container, &rawTracks, &rawCues)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	subDone := subPrepared != nil && *subPrepared == etag
	imgDone := imgPrepared != nil && *imgPrepared == etag
	if subDone && imgDone {
		return false, nil
	}
	var reading media.Reading
	if err := json.Unmarshal(rawTracks, &reading); err != nil {
		slog.Warn("skipping proactive subtitle enqueue: reading tracks unreadable", "location", locationName, "copy", sourceID, "error", err)
		return false, nil
	}
	var cues library.ImageCues
	if len(rawCues) > 0 && string(rawCues) != "null" {
		if err := json.Unmarshal(rawCues, &cues); err != nil {
			slog.Warn("skipping proactive subtitle enqueue: image cues unreadable", "location", locationName, "copy", sourceID, "error", err)
			return false, nil
		}
	}
	src := media.Source{ID: sourceID, ETag: etag, Container: container, StoreURI: locationName}
	queued := false
	if !subDone {
		if idx := firstEmbeddedTextIndex(reading); idx >= 0 {
			q, err := insertProactiveJobTx(ctx, tx, subtitles.PassKey(src), "track", itemID, sourceID, idx, locationName)
			if err != nil {
				return false, err
			}
			queued = queued || q
		} else if err := markSubtitlesPreparedTx(ctx, tx, sourceID, etag); err != nil {
			return false, err
		}
	}
	if !imgDone {
		if !hasCandidateCuelessBitmap(container, reading, cues) {
			if err := markImagesPreparedTx(ctx, tx, sourceID, etag); err != nil {
				return false, err
			}
		} else {
			preferred, includeDefault, err := activeSubtitlePreferences(ctx, tx)
			if err != nil {
				return false, err
			}
			if needsProactiveImages(container, reading, cues, preferred, includeDefault) {
				q, err := insertProactiveJobTx(ctx, tx, subtitles.ImagesKey(src), "images", itemID, sourceID, 0, locationName)
				if err != nil {
					return false, err
				}
				queued = queued || q
			}
		}
	}
	return queued, nil
}

func markSubtitlesPreparedTx(ctx context.Context, tx pgx.Tx, sourceID, etag string) error {
	_, err := tx.Exec(ctx, `UPDATE media_sources SET subtitles_prepared_etag = $2
		WHERE id = $1::uuid AND object_etag = $2`, sourceID, etag)
	return err
}

func markImagesPreparedTx(ctx context.Context, tx pgx.Tx, sourceID, etag string) error {
	_, err := tx.Exec(ctx, `UPDATE media_sources SET images_prepared_etag = $2
		WHERE id = $1::uuid AND object_etag = $2`, sourceID, etag)
	return err
}

func markBesidePreparedTx(ctx context.Context, tx pgx.Tx, sourceID, sideKey, etag string) error {
	_, err := tx.Exec(ctx, `UPDATE side_files SET prepared_token = checked_token, prepared_etag = $3
		WHERE media_source_id = $1::uuid AND key = $2 AND checked_token IS NOT NULL`,
		sourceID, sideKey, etag)
	return err
}

func activeSubtitlePreferences(ctx context.Context, tx pgx.Tx) (langs []string, includeDefault bool, err error) {
	rows, err := tx.Query(ctx, `SELECT COALESCE(preferred_subtitle_language, '') FROM profiles
		WHERE hidden_at IS NULL AND subtitle_mode <> 'off'`)
	if err != nil {
		return nil, false, err
	}
	raw, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, false, err
	}
	if len(raw) == 0 {
		return nil, true, nil
	}
	seen := map[string]bool{}
	for _, lang := range raw {
		if lang == "" {
			includeDefault = true
			continue
		}
		if !seen[lang] {
			seen[lang] = true
			langs = append(langs, lang)
		}
	}
	return langs, includeDefault, nil
}

func enqueueAllBesideProactiveTx(ctx context.Context, tx pgx.Tx, locationName, sourceID string) (bool, error) {
	rows, err := tx.Query(ctx, `SELECT s.key FROM side_files s
		JOIN checked_sources m ON m.id = s.media_source_id
		JOIN readings r ON r.id = s.reading_id
		WHERE s.media_source_id = $1::uuid AND m.state = 'present' AND m.reading_state = 'read'
			AND s.checked_token IS NOT NULL
			AND (s.prepared_token IS DISTINCT FROM s.checked_token OR s.prepared_etag IS DISTINCT FROM m.object_etag)
			AND r.kind = 'subtitle' AND r.state = 'read' AND cardinality(s.numbers) > 0`, sourceID)
	if err != nil {
		return false, err
	}
	keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	queued := false
	for _, key := range keys {
		q, err := enqueueOneBesideProactiveTx(ctx, tx, locationName, sourceID, key)
		if err != nil {
			return false, err
		}
		queued = queued || q
	}
	return queued, nil
}

func enqueueOneBesideProactiveTx(ctx context.Context, tx pgx.Tx, locationName, sourceID, sideKey string) (bool, error) {
	var itemID, etag string
	var numbers []int32
	var rawTracks []byte
	err := tx.QueryRow(ctx, `SELECT m.item_id::text, m.object_etag, s.numbers, COALESCE(r.tracks, '{}'::jsonb)
		FROM side_files s
		JOIN checked_sources m ON m.id = s.media_source_id
		JOIN readings r ON r.id = s.reading_id
		WHERE s.media_source_id = $1::uuid AND s.key = $2
			AND m.state = 'present' AND m.reading_state = 'read'
			AND s.checked_token IS NOT NULL
			AND (s.prepared_token IS DISTINCT FROM s.checked_token OR s.prepared_etag IS DISTINCT FROM m.object_etag)
			AND r.kind = 'subtitle' AND r.state = 'read' AND cardinality(s.numbers) > 0`,
		sourceID, sideKey).Scan(&itemID, &etag, &numbers, &rawTracks)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	key, idx, ok, corrupt := besideSubtitleKey(locationName, sourceID, etag, numbers, rawTracks)
	if !ok {
		if !corrupt {
			return false, markBesidePreparedTx(ctx, tx, sourceID, sideKey, etag)
		}
		return false, nil
	}
	return insertProactiveJobTx(ctx, tx, key, "track", itemID, sourceID, idx, locationName)
}

func besideSubtitleKey(locationName, sourceID, etag string, numbers []int32, rawTracks []byte) (key string, idx int, ok, corrupt bool) {
	var reading media.Reading
	if err := json.Unmarshal(rawTracks, &reading); err != nil {
		slog.Warn("skipping proactive beside subtitle enqueue: reading tracks unreadable", "location", locationName, "copy", sourceID, "error", err)
		return "", 0, false, true
	}
	if len(reading.Tracks) == 0 || len(numbers) == 0 {
		return "", 0, false, false
	}
	track := reading.Tracks[0]
	if track.Kind != "subtitle" || !track.Text || track.Unreadable {
		return "", 0, false, false
	}
	stream := track.Stream()
	stream.Index = int(numbers[0])
	src := media.Source{ID: sourceID, ETag: etag, StoreURI: locationName, Streams: []media.MediaStream{stream}}
	return subtitles.Key(src, stream.Index), stream.Index, true, false
}

// insertProactiveJobTx inserts a proactive subtitle job at priority 10. It never
// downgrades an existing queued/running job, promotes a queued/running backfill
// job via LEAST without resetting its state, never re-runs a done or
// permanently failed job, and retries a transient failure only with exponential
// backoff up to speculativeMaxAttempts.
func insertProactiveJobTx(ctx context.Context, tx pgx.Tx, key, kind, itemID, sourceID string, index int, location string) (bool, error) {
	return insertSubtitleJobTx(ctx, tx, key, kind, itemID, sourceID, index, subtitlePriorityProactive, location, proactiveTransientRetry)
}

// insertSubtitleJobTx inserts a speculative subtitle job at priority. Existing
// live jobs are only promoted (via LEAST) without touching lease/attempt state;
// done and permanently failed jobs are left alone; transient failures keep
// their attempt count and retry with exponential backoff up to
// speculativeMaxAttempts. On-demand viewer requests (priority 0) bypass both.
func insertSubtitleJobTx(ctx context.Context, tx pgx.Tx, key, kind, itemID, sourceID string, index int, priority int16, location string, retryAfter time.Duration) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (key) DO UPDATE SET
			state = CASE WHEN subtitle_jobs.state = 'failed' THEN 'queued' ELSE subtitle_jobs.state END,
			worker = CASE WHEN subtitle_jobs.state = 'failed' THEN NULL ELSE subtitle_jobs.worker END,
			error = CASE WHEN subtitle_jobs.state = 'failed' THEN NULL ELSE subtitle_jobs.error END,
			permanent = CASE WHEN subtitle_jobs.state = 'failed' THEN false ELSE subtitle_jobs.permanent END,
			ended_at = CASE WHEN subtitle_jobs.state = 'failed' THEN NULL ELSE subtitle_jobs.ended_at END,
			lease_expires_at = CASE WHEN subtitle_jobs.state = 'failed' THEN NULL ELSE subtitle_jobs.lease_expires_at END,
			created_at = CASE WHEN subtitle_jobs.state = 'failed' THEN now() ELSE subtitle_jobs.created_at END,
			skipped = CASE WHEN subtitle_jobs.state = 'failed' THEN '{}' ELSE subtitle_jobs.skipped END,
			priority = CASE WHEN subtitle_jobs.state = 'failed' THEN EXCLUDED.priority ELSE LEAST(subtitle_jobs.priority, EXCLUDED.priority) END,
			location = COALESCE(NULLIF(EXCLUDED.location, ''), subtitle_jobs.location)
		WHERE (subtitle_jobs.state = 'failed' AND NOT subtitle_jobs.permanent
		       AND subtitle_jobs.attempts < $9
		       AND subtitle_jobs.ended_at < now() - make_interval(secs => $8::float8 * power(4::float8, GREATEST(subtitle_jobs.attempts - 1, 0))))
		   OR (subtitle_jobs.state IN ('queued', 'running') AND EXCLUDED.priority < subtitle_jobs.priority)`,
		key, kind, itemID, sourceID, index, priority, location, retryAfter.Seconds(), speculativeMaxAttempts)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func notifySubtitleHint(ctx context.Context, pool interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}) {
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordBound)
	defer cancel()
	_, _ = pool.Exec(bounded, "SELECT pg_notify($1, $2)", subtitleNotifyChannel, subtitleNotifyPayload)
}
