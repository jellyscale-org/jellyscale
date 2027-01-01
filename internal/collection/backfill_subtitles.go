package collection

import (
	"context"
	"encoding/json"
	"log/slog"
	"maps"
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
	// backfillMaxQueued caps total queued or running non-NAS (and beside-text)
	// backfill jobs (priority = 20) cluster-wide so subtitle_jobs is never flooded.
	backfillMaxQueued = 16
	// backfillMaxQueuedNAS caps queued or running full-file embedded backfill
	// jobs per NAS location cluster-wide so playback-paused NAS jobs cannot
	// fill backfillMaxQueued and starve local or beside-text backfill.
	backfillMaxQueuedNAS = 2
	// backfillPageSize bounds rows scanned per SQL page when skipping copies
	// with no qualifying tracks or existing jobs.
	backfillPageSize = 64
	// backfillMaxPages bounds SQL pages inspected per tick so one pass never
	// scans a whole large library at once.
	backfillMaxPages = 4
	// backfillTransientRetry is the base cooldown before retrying a transient
	// backfill failure; retries back off by 4x per attempt and stop at
	// speculativeMaxAttempts.
	backfillTransientRetry = 5 * time.Minute
)

// backfillCursor tracks keyset scan position within a worker process. Restarts
// begin at zero values and skip prepared copies via durable watermarks and
// existing subtitle_jobs rows.
type backfillCursor struct {
	embeddedAfter     string
	nasAfter          map[string]string
	besideAfterSource string
	besideAfterKey    string
}

func (c backfillCursor) clone() backfillCursor {
	out := c
	if c.nasAfter != nil {
		out.nasAfter = maps.Clone(c.nasAfter)
	}
	return out
}

func (c *backfillCursor) setEmbeddedAfter(loc string, nas bool, after string) {
	if !nas {
		c.embeddedAfter = after
		return
	}
	if after == "" {
		delete(c.nasAfter, loc)
		return
	}
	if c.nasAfter == nil {
		c.nasAfter = map[string]string{}
	}
	c.nasAfter[loc] = after
}

func (c backfillCursor) getEmbeddedAfter(loc string, nas bool) string {
	if !nas {
		return c.embeddedAfter
	}
	return c.nasAfter[loc]
}

type backfillLocations struct {
	nonNASEmbedded []string
	nasEmbedded    []string
	beside         []string
}

func classifyBackfillLocations(locations []Location) backfillLocations {
	var out backfillLocations
	for _, loc := range locations {
		embedded, beside := loc.SubtitlePrepPolicy()
		if embedded {
			if loc.StorageClass() == StorageNAS {
				out.nasEmbedded = append(out.nasEmbedded, loc.Name)
			} else {
				out.nonNASEmbedded = append(out.nonNASEmbedded, loc.Name)
			}
		}
		if beside {
			out.beside = append(out.beside, loc.Name)
		}
	}
	return out
}

func (bl backfillLocations) anyEnabled() bool {
	return len(bl.nonNASEmbedded) > 0 || len(bl.nasEmbedded) > 0 || len(bl.beside) > 0
}

func (reader *Reader) backfillSubtitles(ctx context.Context) {
	locs := classifyBackfillLocations(reader.Locations)
	if !locs.anyEnabled() {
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
	if !locs.anyEnabled() {
		return 0, nil
	}
	bounded, cancel := context.WithTimeout(ctx, recordBound)
	defer cancel()
	next := cursor.clone()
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
		// Yield while viewer subtitle work or newly discovered proactive prep is
		// queued or running.
		var busy, transcoding, playing bool
		if err := tx.QueryRow(bounded, `SELECT
			EXISTS (SELECT 1 FROM subtitle_jobs
				WHERE priority < $1 AND kind <> 'chapters'
				  AND (state = 'queued' OR (state = 'running' AND lease_expires_at > now()))),
			EXISTS (SELECT 1 FROM transcode_jobs
				WHERE NOT prepare
				  AND (state = 'queued' OR (state = 'running' AND lease_expires_at > now()))),
			EXISTS (SELECT 1 FROM playbacks
				WHERE ended_at IS NULL AND NOT paused AND reported_at > now() - interval '2 minutes')`,
			subtitlePriorityBackfill).Scan(&busy, &transcoding, &playing); err != nil {
			return err
		}
		if busy {
			return nil
		}
		// A read limit is what spares viewers, so a limited location is filled
		// while they watch; any other waits for live transcodes to end.
		limited := func(name string) bool {
			declared, _ := reader.locationByName(name)
			return declared.ReadLimit > 0
		}
		locs := locs
		if transcoding {
			unlimited := func(name string) bool { return !limited(name) }
			locs.nonNASEmbedded = slices.DeleteFunc(slices.Clone(locs.nonNASEmbedded), unlimited)
			locs.nasEmbedded = slices.DeleteFunc(slices.Clone(locs.nasEmbedded), unlimited)
			locs.beside = nil
		}
		nonNASInFlight, nasFullInFlight, err := backfillInFlightCountsTx(bounded, tx, locs.nasEmbedded)
		if err != nil {
			return err
		}
		nonNASBudget := min(backfillBatchSize, max(0, backfillMaxQueued-nonNASInFlight))
		batchLeft := backfillBatchSize
		if len(locs.nonNASEmbedded) > 0 && nonNASBudget > 0 && batchLeft > 0 {
			n, err := enqueueBackfillEmbeddedTx(bounded, tx, locs.nonNASEmbedded, "", false, &next, min(batchLeft, nonNASBudget))
			if err != nil {
				return err
			}
			enqueued += n
			nonNASBudget -= n
			batchLeft -= n
		}
		if batchLeft > 0 {
			for _, nasLoc := range locs.nasEmbedded {
				if playing && !limited(nasLoc) {
					continue
				}
				nasBudget := min(batchLeft, max(0, backfillMaxQueuedNAS-nasFullInFlight[nasLoc]))
				if nasBudget <= 0 {
					continue
				}
				n, err := enqueueBackfillEmbeddedTx(bounded, tx, []string{nasLoc}, nasLoc, true, &next, nasBudget)
				if err != nil {
					return err
				}
				enqueued += n
				batchLeft -= n
				if batchLeft <= 0 {
					break
				}
			}
		}
		if len(locs.beside) > 0 && nonNASBudget > 0 && batchLeft > 0 {
			n, err := enqueueBackfillBesideTx(bounded, tx, locs.beside, &next, min(batchLeft, nonNASBudget))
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
	*cursor = next
	if enqueued > 0 {
		notifySubtitleHint(bounded, reader.Pool)
	}
	return enqueued, nil
}

func backfillInFlightCountsTx(ctx context.Context, tx pgx.Tx, nasLocs []string) (nonNAS int, nasFull map[string]int, err error) {
	rows, err := tx.Query(ctx, `SELECT location,
			(kind IN ('images', 'sup') OR key LIKE '%/text' OR key LIKE '%/images') AS full_file,
			count(*)::int
		FROM subtitle_jobs
		WHERE priority = $1 AND state IN ('queued', 'running')
		GROUP BY location, full_file`, subtitlePriorityBackfill)
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	nasFull = map[string]int{}
	for rows.Next() {
		var loc string
		var fullFile bool
		var count int
		if err := rows.Scan(&loc, &fullFile, &count); err != nil {
			return 0, nil, err
		}
		if fullFile && slices.Contains(nasLocs, loc) {
			nasFull[loc] += count
		} else {
			nonNAS += count
		}
	}
	return nonNAS, nasFull, rows.Err()
}

const blockedBackfillJobCond = `(j.state IN ('queued', 'running', 'done')
	OR (j.state = 'failed' AND (
		j.permanent
		OR j.attempts >= $5
		OR j.ended_at >= now() - make_interval(secs => $4::float8 * power(4::float8, GREATEST(j.attempts - 1, 0)))
	)))`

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

func enqueueBackfillEmbeddedTx(ctx context.Context, tx pgx.Tx, locations []string, cursorKey string, isNAS bool, cursor *backfillCursor, budget int) (int, error) {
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
		if cur := cursor.getEmbeddedAfter(cursorKey, isNAS); cur != "" {
			after = &cur
		}
		// Join media_sources and readings directly (matching checked_sources) so
		// ORDER BY m.id stays uuid-typed for media_sources_pkey, and compute the
		// key prefix and job existence checks once per row via LATERAL.
		rows, err := tx.Query(ctx, `SELECT m.id::text, m.item_id::text, m.location, m.object_etag,
				COALESCE(r.container, ''), COALESCE(r.tracks, '{}'::jsonb), r.image_cues,
				st.sub_done, st.img_done, jb.text_blocked, jb.images_blocked
			FROM media_sources m
			JOIN readings r ON r.id = m.reading_id
			CROSS JOIN LATERAL (
				SELECT
					(m.subtitles_prepared_etag IS NOT DISTINCT FROM m.object_etag) AS sub_done,
					(m.images_prepared_etag IS NOT DISTINCT FROM m.object_etag) AS img_done,
					'subtitles/' || m.id || '/' || left(encode(sha256(convert_to(m.object_etag, 'UTF8')), 'hex'), 16) AS key_prefix
			) st
			CROSS JOIN LATERAL (
				SELECT
					(NOT st.sub_done AND EXISTS (SELECT 1 FROM subtitle_jobs j
						WHERE j.key = st.key_prefix || '/text' AND `+blockedBackfillJobCond+`)) AS text_blocked,
					(NOT st.img_done AND EXISTS (SELECT 1 FROM subtitle_jobs j
						WHERE j.key = st.key_prefix || '/images' AND `+blockedBackfillJobCond+`)) AS images_blocked
			) jb
			WHERE m.state = 'present' AND r.state = 'read'
				AND m.checked_token = m.object_etag
				AND CASE WHEN r.content_identity <> '' THEN m.content_identity = r.content_identity
				         ELSE r.media_source_id = m.id AND r.token = m.object_etag END
				AND m.location = ANY($1::text[])
				AND ($2::uuid IS NULL OR m.id > $2::uuid)
				AND ((NOT st.sub_done AND NOT jb.text_blocked)
				     OR (NOT st.img_done AND NOT jb.images_blocked))
			ORDER BY m.id
			LIMIT $3`, locations, after, backfillPageSize, backfillTransientRetry.Seconds(), speculativeMaxAttempts)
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
			cursor.setEmbeddedAfter(cursorKey, isNAS, "")
			break
		}
		stoppedEarly := false
		for _, row := range batch {
			var reading media.Reading
			if err := json.Unmarshal(row.rawTracks, &reading); err != nil {
				slog.Warn("skipping subtitle backfill: reading tracks unreadable", "location", row.location, "copy", row.id, "error", err)
				cursor.setEmbeddedAfter(cursorKey, isNAS, row.id)
				continue
			}
			var cues library.ImageCues
			if len(row.rawCues) > 0 && string(row.rawCues) != "null" {
				if err := json.Unmarshal(row.rawCues, &cues); err != nil {
					slog.Warn("skipping subtitle backfill: image cues unreadable", "location", row.location, "copy", row.id, "error", err)
					cursor.setEmbeddedAfter(cursorKey, isNAS, row.id)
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
				} else if err := markSubtitlesPreparedTx(ctx, tx, row.id, row.etag); err != nil {
					return enqueued, err
				}
			}
			if !row.imgDone && !row.imagesBlocked {
				if !hasCandidateCuelessBitmap(row.container, reading, cues) {
					if err := markImagesPreparedTx(ctx, tx, row.id, row.etag); err != nil {
						return enqueued, err
					}
				} else if needsProactiveImages(row.container, reading, cues, preferred, includeDefault) {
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
			}
			cursor.setEmbeddedAfter(cursorKey, isNAS, row.id)
		}
		if stoppedEarly {
			break
		}
		if len(batch) < backfillPageSize {
			cursor.setEmbeddedAfter(cursorKey, isNAS, "")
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
			JOIN media_sources m ON m.id = s.media_source_id
			JOIN readings mr ON mr.id = m.reading_id
			JOIN readings r ON r.id = s.reading_id
			CROSS JOIN LATERAL (
				SELECT 'subtitles/' || m.id || '/' || left(encode(sha256(convert_to(m.object_etag, 'UTF8')), 'hex'), 16)
					|| '/' || s.numbers[1]
					|| CASE WHEN COALESCE(r.tracks->'tracks'->0->>'fingerprint', '') <> ''
					        THEN '-' || (r.tracks->'tracks'->0->>'fingerprint')
					        ELSE '' END
					|| '.json' AS job_key
			) kp
			WHERE m.state = 'present' AND mr.state = 'read'
				AND m.checked_token = m.object_etag
				AND CASE WHEN mr.content_identity <> '' THEN m.content_identity = mr.content_identity
				         ELSE mr.media_source_id = m.id AND mr.token = m.object_etag END
				AND m.location = ANY($1::text[])
				AND s.checked_token IS NOT NULL
				AND (s.prepared_token IS DISTINCT FROM s.checked_token OR s.prepared_etag IS DISTINCT FROM m.object_etag)
				AND r.kind = 'subtitle' AND r.state = 'read' AND cardinality(s.numbers) > 0
				AND ($2::uuid IS NULL OR (s.media_source_id, s.key) > ($2::uuid, $3::text))
				AND NOT EXISTS (SELECT 1 FROM subtitle_jobs j WHERE j.key = kp.job_key AND `+blockedBackfillJobCond+`)
			ORDER BY s.media_source_id, s.key
			LIMIT $6`, locations, afterSource, cursor.besideAfterKey, backfillTransientRetry.Seconds(), speculativeMaxAttempts, backfillPageSize)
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
			key, idx, ok, corrupt := besideSubtitleKey(row.location, row.sourceID, row.etag, row.numbers, row.rawTracks)
			if !ok {
				if !corrupt {
					if err := markBesidePreparedTx(ctx, tx, row.sourceID, row.sideKey, row.etag); err != nil {
						return enqueued, err
					}
				}
				cursor.besideAfterSource = row.sourceID
				cursor.besideAfterKey = row.sideKey
				continue
			}
			if enqueued >= budget {
				stoppedEarly = true
				break
			}
			q, err := insertSubtitleJobTx(ctx, tx, key, "track", row.itemID, row.sourceID, idx, subtitlePriorityBackfill, row.location, backfillTransientRetry)
			if err != nil {
				return enqueued, err
			}
			if q {
				enqueued++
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
