package collection

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/subtitles"
)

const (
	// backfillInterval paces background subtitle backfill scans so idle workers
	// advance existing libraries without churning Postgres on every reader tick.
	backfillInterval = 15 * time.Second
	// backfillBatchSize caps how many new backfill jobs one tick enqueues.
	backfillBatchSize = 8
	// backfillMaxQueued caps total queued or running backfill jobs
	// (priority = 20) cluster-wide so subtitle_jobs is never flooded.
	backfillMaxQueued = 16
	// backfillPageSize bounds rows scanned per SQL page when skipping copies
	// with no qualifying tracks or existing jobs.
	backfillPageSize = 64
	// backfillMaxPages bounds SQL pages inspected per tick so one pass never
	// scans a whole large library at once.
	backfillMaxPages = 4
	// backfillTransientRetry delays retrying transient backfill failures so
	// flaky files or stores do not loop tightly.
	backfillTransientRetry = 5 * time.Minute
)

// backfillCursor tracks keyset scan position within a worker process. Restarts
// begin at zero values and skip prepared copies via durable watermarks and
// existing subtitle_jobs rows.
type backfillCursor struct {
	embeddedAfter     string
	besideAfterSource string
	besideAfterKey    string
}

type backfillLocations struct {
	embedded    []string
	nasEmbedded []string
	beside      []string
}

func classifyBackfillLocations(locations []Location) backfillLocations {
	var out backfillLocations
	for _, loc := range locations {
		embedded, beside := loc.SubtitlePrepPolicy()
		if embedded {
			out.embedded = append(out.embedded, loc.Name)
			if loc.StorageClass() == StorageNAS {
				out.nasEmbedded = append(out.nasEmbedded, loc.Name)
			}
		}
		if beside {
			out.beside = append(out.beside, loc.Name)
		}
	}
	return out
}

func (bl backfillLocations) activeEmbedded(playing bool) []string {
	if !playing || len(bl.nasEmbedded) == 0 {
		return bl.embedded
	}
	filtered := make([]string, 0, len(bl.embedded))
	for _, name := range bl.embedded {
		if !slices.Contains(bl.nasEmbedded, name) {
			filtered = append(filtered, name)
		}
	}
	return filtered
}

func (reader *Reader) backfillSubtitles(ctx context.Context) {
	locs := classifyBackfillLocations(reader.Locations)
	if len(locs.embedded) == 0 && len(locs.beside) == 0 {
		return
	}
	ticker := time.NewTicker(backfillInterval)
	defer ticker.Stop()
	var cursor backfillCursor
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if _, err := reader.backfillSubtitlesOnce(ctx, &cursor); err != nil && ctx.Err() == nil {
			slog.Warn("queueing background subtitle backfill failed", "error", err)
		}
	}
}

func (reader *Reader) backfillSubtitlesOnce(ctx context.Context, cursor *backfillCursor) (int, error) {
	locs := classifyBackfillLocations(reader.Locations)
	if len(locs.embedded) == 0 && len(locs.beside) == 0 {
		return 0, nil
	}
	bounded, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	enqueued := 0
	err := pgx.BeginFunc(bounded, reader.Pool, func(tx pgx.Tx) error {
		var locked bool
		if err := tx.QueryRow(bounded, `SELECT pg_try_advisory_xact_lock(hashtextextended('subtitle-backfill-producer', 0))`).Scan(&locked); err != nil || !locked {
			return err
		}
		if reader.Disagree != nil {
			disagree, err := reader.Disagree(bounded, tx)
			if err != nil || disagree {
				return err
			}
		}
		// Yield while viewer subtitle work, newly discovered proactive prep, or
		// live transcodes are active, and enforce the cluster-wide queue cap.
		var busy, playing bool
		var inFlight int
		if err := tx.QueryRow(bounded, `SELECT
			EXISTS (SELECT 1 FROM subtitle_jobs
				WHERE priority < $1 AND kind <> 'chapters'
				  AND (state = 'queued' OR (state = 'running' AND lease_expires_at > now())))
			OR EXISTS (SELECT 1 FROM transcode_jobs
				WHERE NOT prepare
				  AND (state = 'queued' OR (state = 'running' AND lease_expires_at > now()))),
			EXISTS (SELECT 1 FROM playbacks
				WHERE ended_at IS NULL AND NOT paused AND reported_at > now() - interval '2 minutes'),
			(SELECT count(*) FROM subtitle_jobs
				WHERE priority = $1 AND state IN ('queued', 'running'))`,
			subtitlePriorityBackfill).Scan(&busy, &playing, &inFlight); err != nil {
			return err
		}
		if busy || inFlight >= backfillMaxQueued {
			return nil
		}
		budget := min(backfillBatchSize, backfillMaxQueued-inFlight)
		if embeddedLocs := locs.activeEmbedded(playing); len(embeddedLocs) > 0 && enqueued < budget {
			n, err := enqueueBackfillEmbeddedTx(bounded, tx, embeddedLocs, cursor, budget-enqueued)
			if err != nil {
				return err
			}
			enqueued += n
		}
		if len(locs.beside) > 0 && enqueued < budget {
			n, err := enqueueBackfillBesideTx(bounded, tx, locs.beside, cursor, budget-enqueued)
			if err != nil {
				return err
			}
			enqueued += n
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if enqueued > 0 {
		notifySubtitleHint(bounded, reader.Pool)
	}
	return enqueued, nil
}

type backfillEmbeddedRow struct {
	id            string
	itemID        string
	location      string
	etag          string
	container     string
	rawTracks     []byte
	rawCues       []byte
	subDone       bool
	imgDone       bool
	textBlocked   bool
	imagesBlocked bool
}

func enqueueBackfillEmbeddedTx(ctx context.Context, tx pgx.Tx, locations []string, cursor *backfillCursor, budget int) (int, error) {
	preferred, includeDefault, err := activeSubtitlePreferences(ctx, tx)
	if err != nil {
		return 0, err
	}
	enqueued := 0
	for range backfillMaxPages {
		if enqueued >= budget {
			break
		}
		var after *string
		if cursor.embeddedAfter != "" {
			v := cursor.embeddedAfter
			after = &v
		}
		rows, err := tx.Query(ctx, `WITH candidates AS (
			SELECT c.id, c.item_id, c.location, c.object_etag,
				COALESCE(c.container, '') AS container,
				COALESCE(c.tracks, '{}'::jsonb) AS tracks,
				c.image_cues,
				(m.subtitles_prepared_etag IS NOT DISTINCT FROM c.object_etag) AS sub_done,
				(m.images_prepared_etag IS NOT DISTINCT FROM c.object_etag) AS img_done,
				'subtitles/' || m.id || '/' || left(encode(sha256(convert_to(c.object_etag, 'UTF8')), 'hex'), 16) AS key_prefix
			FROM checked_sources c
			JOIN media_sources m ON m.id = c.id
			WHERE c.state = 'present' AND c.reading_state = 'read'
				AND c.location = ANY($1::text[])
				AND ($2::uuid IS NULL OR c.id > $2::uuid)
				AND (m.subtitles_prepared_etag IS DISTINCT FROM c.object_etag
				     OR m.images_prepared_etag IS DISTINCT FROM c.object_etag)
		), annotated AS (
			SELECT id, item_id, location, object_etag, container, tracks, image_cues, sub_done, img_done,
				EXISTS (SELECT 1 FROM subtitle_jobs j
					WHERE j.key = candidates.key_prefix || '/text'
					  AND (j.state IN ('queued', 'running', 'done')
					       OR (j.state = 'failed' AND (j.permanent OR j.ended_at >= now() - make_interval(secs => $4))))) AS text_blocked,
				EXISTS (SELECT 1 FROM subtitle_jobs j
					WHERE j.key = candidates.key_prefix || '/images'
					  AND (j.state IN ('queued', 'running', 'done')
					       OR (j.state = 'failed' AND (j.permanent OR j.ended_at >= now() - make_interval(secs => $4))))) AS images_blocked
			FROM candidates
		)
		SELECT id::text, item_id::text, location, object_etag, container, tracks, image_cues,
			sub_done, img_done, text_blocked, images_blocked
		FROM annotated
		WHERE (NOT sub_done AND NOT text_blocked)
		   OR (NOT img_done AND NOT images_blocked)
		ORDER BY id
		LIMIT $3`, locations, after, backfillPageSize, backfillTransientRetry.Seconds())
		if err != nil {
			return enqueued, err
		}
		batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (backfillEmbeddedRow, error) {
			var r backfillEmbeddedRow
			err := row.Scan(&r.id, &r.itemID, &r.location, &r.etag, &r.container, &r.rawTracks, &r.rawCues,
				&r.subDone, &r.imgDone, &r.textBlocked, &r.imagesBlocked)
			return r, err
		})
		if err != nil {
			return enqueued, err
		}
		if len(batch) == 0 {
			cursor.embeddedAfter = ""
			break
		}
		stoppedEarly := false
		for _, row := range batch {
			var reading media.Reading
			if err := json.Unmarshal(row.rawTracks, &reading); err != nil {
				slog.Warn("skipping subtitle backfill: reading tracks unreadable", "location", row.location, "copy", row.id, "error", err)
				cursor.embeddedAfter = row.id
				continue
			}
			var cues library.ImageCues
			if len(row.rawCues) > 0 && string(row.rawCues) != "null" {
				if err := json.Unmarshal(row.rawCues, &cues); err != nil {
					slog.Warn("skipping subtitle backfill: image cues unreadable", "location", row.location, "copy", row.id, "error", err)
					cursor.embeddedAfter = row.id
					continue
				}
			}
			src := media.Source{ID: row.id, ETag: row.etag, Container: row.container, StoreURI: row.location}
			if !row.subDone && !row.textBlocked {
				if idx := firstEmbeddedTextIndex(reading); idx >= 0 {
					if enqueued >= budget {
						stoppedEarly = true
						break
					}
					q, err := insertSubtitleJobTx(ctx, tx, subtitles.PassKey(src), "track", row.itemID, row.id, idx, subtitlePriorityBackfill, row.location, backfillTransientRetry)
					if err != nil {
						return enqueued, err
					}
					if q {
						enqueued++
					}
				}
			}
			if !row.imgDone && !row.imagesBlocked && hasCandidateCuelessBitmap(row.container, reading, cues) &&
				needsProactiveImages(row.container, reading, cues, preferred, includeDefault) {
				if enqueued >= budget {
					stoppedEarly = true
					break
				}
				q, err := insertSubtitleJobTx(ctx, tx, subtitles.ImagesKey(src), "images", row.itemID, row.id, 0, subtitlePriorityBackfill, row.location, backfillTransientRetry)
				if err != nil {
					return enqueued, err
				}
				if q {
					enqueued++
				}
			}
			cursor.embeddedAfter = row.id
		}
		if stoppedEarly {
			break
		}
		if len(batch) < backfillPageSize {
			cursor.embeddedAfter = ""
			break
		}
	}
	return enqueued, nil
}

type backfillBesideRow struct {
	sourceID  string
	sideKey   string
	itemID    string
	location  string
	etag      string
	numbers   []int32
	rawTracks []byte
}

func enqueueBackfillBesideTx(ctx context.Context, tx pgx.Tx, locations []string, cursor *backfillCursor, budget int) (int, error) {
	enqueued := 0
	for range backfillMaxPages {
		if enqueued >= budget {
			break
		}
		var afterSource *string
		if cursor.besideAfterSource != "" {
			v := cursor.besideAfterSource
			afterSource = &v
		}
		rows, err := tx.Query(ctx, `SELECT s.media_source_id::text, s.key, m.item_id::text, m.location, m.object_etag,
				s.numbers, COALESCE(r.tracks, '{}'::jsonb)
			FROM side_files s
			JOIN checked_sources m ON m.id = s.media_source_id
			JOIN readings r ON r.id = s.reading_id
			WHERE m.state = 'present' AND m.reading_state = 'read'
				AND m.location = ANY($1::text[])
				AND s.checked_token IS NOT NULL
				AND (s.prepared_token IS DISTINCT FROM s.checked_token OR s.prepared_etag IS DISTINCT FROM m.object_etag)
				AND r.kind = 'subtitle' AND r.state = 'read' AND cardinality(s.numbers) > 0
				AND ($2::uuid IS NULL OR (s.media_source_id, s.key) > ($2::uuid, $3::text))
			ORDER BY s.media_source_id, s.key
			LIMIT $4`, locations, afterSource, cursor.besideAfterKey, backfillPageSize)
		if err != nil {
			return enqueued, err
		}
		batch, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (backfillBesideRow, error) {
			var r backfillBesideRow
			err := row.Scan(&r.sourceID, &r.sideKey, &r.itemID, &r.location, &r.etag, &r.numbers, &r.rawTracks)
			return r, err
		})
		if err != nil {
			return enqueued, err
		}
		if len(batch) == 0 {
			cursor.besideAfterSource = ""
			cursor.besideAfterKey = ""
			break
		}
		stoppedEarly := false
		for _, row := range batch {
			if enqueued >= budget {
				stoppedEarly = true
				break
			}
			key, idx, ok := besideSubtitleKey(row.location, row.sourceID, row.etag, row.numbers, row.rawTracks)
			if ok {
				q, err := insertSubtitleJobTx(ctx, tx, key, "track", row.itemID, row.sourceID, idx, subtitlePriorityBackfill, row.location, backfillTransientRetry)
				if err != nil {
					return enqueued, err
				}
				if q {
					enqueued++
				}
			}
			cursor.besideAfterSource = row.sourceID
			cursor.besideAfterKey = row.sideKey
		}
		if stoppedEarly {
			break
		}
		if len(batch) < backfillPageSize {
			cursor.besideAfterSource = ""
			cursor.besideAfterKey = ""
			break
		}
	}
	return enqueued, nil
}
