package collection

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"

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
	subtitleNotifyChannel     = "jellyscale_transcode"
	subtitleNotifyPayload     = "subtitle"
)

// StorageClass classifies a location as local disk, NAS, or S3 using
// Location.Kind and statfs(2) via watch.ProbeFS. Unknown or non-watchable disk
// mounts default conservatively to StorageNAS.
func (loc Location) StorageClass() string {
	if loc.Kind == "s3" {
		return StorageS3
	}
	if loc.Path == "" {
		return StorageLocal
	}
	probe := loc.ProbeFS
	if probe == nil {
		probe = watch.ProbeFS
	}
	if probe(loc.Path).Watchable {
		return StorageLocal
	}
	return StorageNAS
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
		if loc.StorageClass() == StorageS3 {
			return false, true
		}
		return true, true
	}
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

// enqueueProactiveSubtitles queues proactive subtitle jobs for a checked and
// read copy and any ready beside-text files attached to it. Errors are logged
// and never fail media discovery or publication.
func (reader *Reader) enqueueProactiveSubtitles(ctx context.Context, locationName, sourceID string) {
	loc, ok := reader.locationByName(locationName)
	if !ok {
		return
	}
	embedded, beside := loc.SubtitlePrepPolicy()
	if !embedded && !beside {
		return
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordBound)
	defer cancel()
	queued := false
	err := pgx.BeginFunc(bounded, reader.Pool, func(tx pgx.Tx) error {
		var err error
		if embedded {
			var q bool
			q, err = enqueueEmbeddedProactiveTx(bounded, tx, loc, sourceID)
			if err != nil {
				return err
			}
			queued = queued || q
		}
		if beside {
			q, err := enqueueAllBesideProactiveTx(bounded, tx, loc, sourceID)
			if err != nil {
				return err
			}
			queued = queued || q
		}
		return nil
	})
	if err != nil {
		slog.Warn("queueing proactive subtitle preparation failed", "location", locationName, "copy", sourceID, "error", err)
		return
	}
	if queued {
		notifySubtitleHint(bounded, reader.Pool)
	}
}

// enqueueProactiveForReading queues proactive subtitle jobs for every checked,
// present copy attached to readingID in this worker's declared locations.
func (reader *Reader) enqueueProactiveForReading(ctx context.Context, readingID string) {
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordBound)
	defer cancel()
	type copyLoc struct{ id, location string }
	rows, err := reader.Pool.Query(bounded, `SELECT id::text, location FROM checked_sources
		WHERE reading_id = $1::uuid AND state = 'present' AND reading_state = 'read' AND location = ANY($2)`,
		readingID, reader.locationNames())
	if err != nil {
		slog.Warn("listing copies for proactive subtitle preparation failed", "reading", readingID, "error", err)
		return
	}
	copies, err := pgx.CollectRows(rows, pgx.RowToStructByPos[copyLoc])
	if err != nil {
		slog.Warn("reading copies for proactive subtitle preparation failed", "reading", readingID, "error", err)
		return
	}
	for _, c := range copies {
		reader.enqueueProactiveSubtitles(bounded, c.location, c.id)
	}
}

// enqueueProactiveBeside queues proactive preparation for one checked beside-text
// subtitle file if its prepared_token does not match checked_token.
func (reader *Reader) enqueueProactiveBeside(ctx context.Context, locationName, sourceID, sideKey string) {
	loc, ok := reader.locationByName(locationName)
	if !ok {
		return
	}
	_, beside := loc.SubtitlePrepPolicy()
	if !beside {
		return
	}
	bounded, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordBound)
	defer cancel()
	var queued bool
	err := pgx.BeginFunc(bounded, reader.Pool, func(tx pgx.Tx) error {
		var err error
		queued, err = enqueueOneBesideProactiveTx(bounded, tx, loc, sourceID, sideKey)
		return err
	})
	if err != nil {
		slog.Warn("queueing proactive beside subtitle preparation failed", "location", locationName, "copy", sourceID, "error", err)
		return
	}
	if queued {
		notifySubtitleHint(bounded, reader.Pool)
	}
}

func enqueueEmbeddedProactiveTx(ctx context.Context, tx pgx.Tx, loc Location, sourceID string) (bool, error) {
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
		return false, err
	}
	var cues library.ImageCues
	if len(rawCues) > 0 && string(rawCues) != "null" {
		if err := json.Unmarshal(rawCues, &cues); err != nil {
			return false, err
		}
	}
	src := media.Source{ID: sourceID, ETag: etag, Container: container, StoreURI: loc.Name}
	queued := false
	if !subDone {
		if idx := firstEmbeddedTextIndex(reading); idx >= 0 {
			q, err := insertProactiveJobTx(ctx, tx, subtitles.PassKey(src), "track", itemID, sourceID, idx, loc.Name)
			if err != nil {
				return false, err
			}
			queued = queued || q
		}
	}
	if !imgDone && hasCandidateCuelessBitmap(container, reading, cues) {
		preferred, includeDefault, err := activeSubtitlePreferences(ctx, tx)
		if err != nil {
			return false, err
		}
		if needsProactiveImages(container, reading, cues, preferred, includeDefault) {
			q, err := insertProactiveJobTx(ctx, tx, subtitles.ImagesKey(src), "images", itemID, sourceID, 0, loc.Name)
			if err != nil {
				return false, err
			}
			queued = queued || q
		}
	}
	return queued, nil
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

func enqueueAllBesideProactiveTx(ctx context.Context, tx pgx.Tx, loc Location, sourceID string) (bool, error) {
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
		q, err := enqueueOneBesideProactiveTx(ctx, tx, loc, sourceID, key)
		if err != nil {
			return false, err
		}
		queued = queued || q
	}
	return queued, nil
}

func enqueueOneBesideProactiveTx(ctx context.Context, tx pgx.Tx, loc Location, sourceID, sideKey string) (bool, error) {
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
	var reading media.Reading
	if err := json.Unmarshal(rawTracks, &reading); err != nil {
		return false, err
	}
	if len(reading.Tracks) == 0 || len(numbers) == 0 {
		return false, nil
	}
	track := reading.Tracks[0]
	if track.Kind != "subtitle" || !track.Text || track.Unreadable {
		return false, nil
	}
	stream := track.Stream()
	stream.Index = int(numbers[0])
	src := media.Source{ID: sourceID, ETag: etag, StoreURI: loc.Name, Streams: []media.MediaStream{stream}}
	return insertProactiveJobTx(ctx, tx, subtitles.Key(src, stream.Index), "track", itemID, sourceID, stream.Index, loc.Name)
}

// insertProactiveJobTx inserts a proactive subtitle job at priority 10. It never
// duplicates or downgrades an existing queued/running job, never re-runs a done
// or permanently failed job, and only retries a transient failure after 30 s.
func insertProactiveJobTx(ctx context.Context, tx pgx.Tx, key, kind, itemID, sourceID string, index int, location string) (bool, error) {
	tag, err := tx.Exec(ctx, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (key) DO UPDATE SET
			state = 'queued', worker = NULL, attempts = 0, error = NULL, permanent = false,
			ended_at = NULL, lease_expires_at = NULL, created_at = now(), skipped = '{}',
			priority = LEAST(subtitle_jobs.priority, EXCLUDED.priority),
			location = COALESCE(NULLIF(EXCLUDED.location, ''), subtitle_jobs.location)
		WHERE subtitle_jobs.state = 'failed' AND NOT subtitle_jobs.permanent
			AND subtitle_jobs.ended_at < now() - interval '30 seconds'`,
		key, kind, itemID, sourceID, index, subtitlePriorityProactive, location)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

func notifySubtitleHint(ctx context.Context, pool interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}) {
	_, _ = pool.Exec(ctx, "SELECT pg_notify($1, $2)", subtitleNotifyChannel, subtitleNotifyPayload)
}
