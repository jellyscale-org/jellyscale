package collection

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/subtitles"
)

// SubtitlePrepRequest describes the tracks a caller wants prepared at a
// speculative priority (> 0) for one canonical episode's best allowed ready copy.
// Collection knows no viewer or access rule; callers pass AllowedVersions after
// checking access and resolve viewer language preferences before calling.
type SubtitlePrepRequest struct {
	EpisodeID       string
	AllowedVersions map[string]bool // nil means all versions allowed; empty non-nil means none.
	AudioLanguage   string
	SubtitleLang    string
	SubtitlesWanted bool
	IncludeDefault  bool
	AllowCommentary bool
	Priority        int16
	Locations       []Location
	// MadeBudget caps opportunistic work when positive: if sweeps.store_bytes
	// is at or above MadeBudget, no new job is enqueued.
	MadeBudget int64
}

// PreparedCopyCandidate describes the copy selected for an episode's
// opportunistic preparation so callers may also ensure compatible reusable
// prepared renditions without repeating copy selection queries.
type PreparedCopyCandidate struct {
	VersionID  string
	Copy       Copy
	LengthMs   *int64
	AudioIndex int // First non-special audio track matching AudioLanguage, or -1.
}

// NextListedEpisode returns the canonical listed regular episode immediately
// following episodeID in its show's order (including across seasons and past
// multi-episode files). Films, specials (season 0), hidden/merged titles, and
// final episodes return "".
func NextListedEpisode(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, episodeID string) (string, error) {
	var nextID string
	err := q.QueryRow(ctx, `SELECT e.id::text
		FROM items a
		JOIN items s ON s.id = a.parent_id AND s.kind = 'season' AND s.season > 0
			AND s.hidden_since IS NULL AND s.merged_into IS NULL
		JOIN items g ON g.id = s.parent_id AND g.kind = 'show'
			AND g.hidden_since IS NULL AND g.merged_into IS NULL
		JOIN items r ON r.parent_id = s.parent_id AND r.kind = 'season' AND r.season > 0
			AND r.hidden_since IS NULL AND r.merged_into IS NULL
		JOIN items e ON e.parent_id = r.id AND e.kind = 'episode'
			AND e.hidden_since IS NULL AND e.merged_into IS NULL
		WHERE a.id = $1::uuid AND a.kind = 'episode'
			AND a.hidden_since IS NULL AND a.merged_into IS NULL
			AND (r.season > s.season OR r.season = s.season AND CASE
				WHEN a.episode IS NOT NULL THEN e.episode IS NULL OR e.episode > COALESCE(a.episode_last, a.episode)
				ELSE e.episode IS NULL AND (e.name COLLATE "C", e.id) > (a.name COLLATE "C", a.id) END)
		ORDER BY r.season, e.episode, e.episode_last, e.name COLLATE "C", e.id
		LIMIT 1`, episodeID).Scan(&nextID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return nextID, err
}

// EnqueueEpisodeSubtitles queues speculative subtitle preparation jobs for the
// best allowed present, read copy of req.EpisodeID matching the requested
// preferences, honoring location policies, durable watermarks, existing jobs,
// and made.budget. Existing higher-urgency jobs are never downgraded; lower-
// urgency queued/running jobs are promoted via LEAST without duplication.
func EnqueueEpisodeSubtitles(ctx context.Context, pool *pgxpool.Pool, req SubtitlePrepRequest) (bool, *PreparedCopyCandidate, error) {
	if pool == nil || req.EpisodeID == "" || req.Priority <= 0 {
		return false, nil, nil
	}
	if req.AllowedVersions != nil && len(req.AllowedVersions) == 0 {
		return false, nil, nil
	}
	policies := storagePolicies(req.Locations)
	if len(policies) == 0 {
		return false, nil, nil
	}
	var allowedList []string
	filterVersions := req.AllowedVersions != nil
	if filterVersions {
		allowedList = make([]string, 0, len(req.AllowedVersions))
		for id := range req.AllowedVersions {
			allowedList = append(allowedList, strings.ToLower(id))
		}
	}
	var queued bool
	var candidate *PreparedCopyCandidate
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if req.MadeBudget > 0 {
			var storeBytes int64
			if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT store_bytes FROM sweeps WHERE name = 'segments'), 0)`).Scan(&storeBytes); err != nil {
				return err
			}
			if storeBytes >= req.MadeBudget {
				return nil
			}
		}
		// Match Play's ranking between versions (HDR before SDR, larger resolution)
		// and collection.Copies' deterministic order within a version (earliest added).
		var c Copy
		var lengthMs *int64
		var rawTracks, rawCues []byte
		var subPrepared, imgPrepared *string
		err := tx.QueryRow(ctx, `SELECT c.id::text, c.reading_id::text, c.location, c.store_key, c.object_etag, c.size,
				COALESCE(c.container, ''), COALESCE(c.start_ms, 0),
				COALESCE((SELECT picture_start_ms FROM readings r WHERE r.id = c.reading_id), 0),
				c.length_ms,
				COALESCE(c.tracks, '{}'::jsonb), c.image_cues,
				m.subtitles_prepared_etag, m.images_prepared_etag
			FROM checked_sources c
			JOIN media_sources m ON m.id = c.id
			WHERE c.item_id = $1::uuid AND c.state = 'present' AND c.reading_state = 'read'
				AND (NOT $2::boolean OR c.reading_id = ANY($3::uuid[]))
			ORDER BY
				COALESCE(c.tracks->'picture'->>'transfer' IN ('smpte2084', 'arib-std-b67')
					OR jsonb_typeof(c.tracks->'picture'->'dolbyVision') = 'object', false) DESC,
				COALESCE((c.tracks->'picture'->>'width')::bigint * (c.tracks->'picture'->>'height')::bigint, 0) DESC,
				c.added_at, c.id
			LIMIT 1`, req.EpisodeID, filterVersions, allowedList).
			Scan(&c.ID, &c.VersionID, &c.Location, &c.Key, &c.Token, &c.Size,
				&c.Container, &c.StartMs, &c.PictureStartMs, &lengthMs,
				&rawTracks, &rawCues, &subPrepared, &imgPrepared)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		policy, known := policies[c.Location]
		if !known || (!policy.embedded && !policy.beside) {
			return nil
		}
		if err := json.Unmarshal(rawTracks, &c.Reading); err != nil {
			slog.Warn("skipping next-episode subtitle prep: reading tracks unreadable", "location", c.Location, "copy", c.ID, "error", err)
			return nil
		}
		var cues library.ImageCues
		if len(rawCues) > 0 && string(rawCues) != "null" {
			if err := json.Unmarshal(rawCues, &cues); err != nil {
				slog.Warn("skipping next-episode subtitle prep: image cues unreadable", "location", c.Location, "copy", c.ID, "error", err)
				return nil
			}
		}
		candidate = &PreparedCopyCandidate{
			VersionID:  c.VersionID,
			Copy:       c,
			LengthMs:   lengthMs,
			AudioIndex: matchingAudioTrackIndex(c.Reading, req.AudioLanguage),
		}
		if !req.SubtitlesWanted {
			return nil
		}
		src := media.Source{ID: c.ID, ETag: c.Token, Container: c.Container, StoreURI: c.Location}
		if policy.embedded {
			subDone := subPrepared != nil && *subPrepared == c.Token
			if !subDone {
				if idx := matchingEmbeddedTextIndex(c.Reading, req.SubtitleLang, req.IncludeDefault, req.AllowCommentary); idx >= 0 {
					q, err := insertSubtitleJobTx(ctx, tx, subtitles.PassKey(src), "track", req.EpisodeID, c.ID, idx, req.Priority, c.Location, proactiveTransientRetry)
					if err != nil {
						return err
					}
					queued = queued || q
				}
			}
			imgDone := imgPrepared != nil && *imgPrepared == c.Token
			if !imgDone && needsEpisodeImages(c.Container, c.Reading, cues, req.SubtitleLang, req.IncludeDefault, req.AllowCommentary) {
				q, err := insertSubtitleJobTx(ctx, tx, subtitles.ImagesKey(src), "images", req.EpisodeID, c.ID, 0, req.Priority, c.Location, proactiveTransientRetry)
				if err != nil {
					return err
				}
				queued = queued || q
			}
		}
		if policy.beside {
			q, err := enqueueMatchingBesideTx(ctx, tx, c.Location, req.EpisodeID, c.ID, req.SubtitleLang, req.IncludeDefault, req.AllowCommentary, req.Priority)
			if err != nil {
				return err
			}
			queued = queued || q
		}
		return nil
	})
	if err != nil {
		return false, nil, err
	}
	if queued {
		notifySubtitleHint(ctx, pool)
	}
	return queued, candidate, nil
}

func isCommentaryTrack(t media.Track) bool {
	comm, _ := media.TitleFlags(t.Title)
	return t.Commentary || comm
}

func isSpecialAudioTrack(t media.Track) bool {
	comm, ad := media.TitleFlags(t.Title)
	return t.Commentary || t.AudioDescription || comm || ad
}

func matchingAudioTrackIndex(reading media.Reading, preferredLang string) int {
	if preferredLang == "" {
		return -1
	}
	normPref := library.NormalizeLanguage(preferredLang)
	if normPref == "" {
		return -1
	}
	prefBase, _, _ := strings.Cut(normPref, "-")
	bestIdx := -1
	bestExact := false
	bestChannels := -1
	for _, t := range reading.Tracks {
		if t.Kind != "audio" || t.Beside || isSpecialAudioTrack(t) {
			continue
		}
		normTrack := library.NormalizeLanguage(t.Language)
		if normTrack == "" {
			continue
		}
		exact := normTrack == normPref
		if !exact {
			trackBase, _, _ := strings.Cut(normTrack, "-")
			if trackBase != prefBase {
				continue
			}
		}
		if bestIdx < 0 || (exact && !bestExact) || (exact == bestExact && t.Channels > bestChannels) {
			bestIdx = t.Index
			bestExact = exact
			bestChannels = t.Channels
		}
	}
	return bestIdx
}

func matchingEmbeddedTextIndex(reading media.Reading, preferredLang string, includeDefault, allowCommentary bool) int {
	if preferredLang != "" {
		prefs := []string{preferredLang}
		for _, t := range reading.Tracks {
			if t.Kind != "subtitle" || !t.Text || t.Beside || t.Unreadable {
				continue
			}
			if !allowCommentary && isCommentaryTrack(t) {
				continue
			}
			if matchesPreferredLanguage(t.Language, prefs) {
				return t.Index
			}
		}
		return -1
	}
	if includeDefault {
		return firstEmbeddedTextIndex(reading)
	}
	return -1
}

func needsEpisodeImages(container string, reading media.Reading, cues library.ImageCues, preferredLang string, includeDefault, allowCommentary bool) bool {
	if preferredLang != "" {
		prefs := []string{preferredLang}
		for _, t := range reading.Tracks {
			if t.Kind != "subtitle" || !t.Image || t.Beside || t.Fingerprint != "" || t.Unreadable {
				continue
			}
			if container == "mkv" && len(cues[t.Index].Points) > 0 {
				continue
			}
			if !allowCommentary && isCommentaryTrack(t) {
				continue
			}
			if matchesPreferredLanguage(t.Language, prefs) {
				return true
			}
		}
		return false
	}
	if includeDefault {
		return needsProactiveImages(container, reading, cues, nil, true)
	}
	return false
}

func enqueueMatchingBesideTx(ctx context.Context, tx pgx.Tx, locationName, itemID, sourceID, preferredLang string, includeDefault, allowCommentary bool, priority int16) (bool, error) {
	if preferredLang == "" && !includeDefault {
		return false, nil
	}
	rows, err := tx.Query(ctx, `SELECT m.object_etag, s.numbers, COALESCE(r.tracks, '{}'::jsonb)
		FROM side_files s
		JOIN checked_sources m ON m.id = s.media_source_id
		JOIN readings r ON r.id = s.reading_id
		WHERE s.media_source_id = $1::uuid AND m.state = 'present' AND m.reading_state = 'read'
			AND s.checked_token IS NOT NULL
			AND (s.prepared_token IS DISTINCT FROM s.checked_token OR s.prepared_etag IS DISTINCT FROM m.object_etag)
			AND r.kind = 'subtitle' AND r.state = 'read' AND cardinality(s.numbers) > 0
		ORDER BY s.key`, sourceID)
	if err != nil {
		return false, err
	}
	type sideRow struct {
		etag      string
		numbers   []int32
		rawTracks []byte
	}
	sides, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (sideRow, error) {
		var s sideRow
		err := row.Scan(&s.etag, &s.numbers, &s.rawTracks)
		return s, err
	})
	if err != nil {
		return false, err
	}
	queued := false
	for _, s := range sides {
		if !besideMatchesPreference(s.rawTracks, preferredLang, includeDefault, allowCommentary) {
			continue
		}
		key, idx, ok, _ := besideSubtitleKey(locationName, sourceID, s.etag, s.numbers, s.rawTracks)
		if !ok {
			continue
		}
		q, err := insertSubtitleJobTx(ctx, tx, key, "track", itemID, sourceID, idx, priority, locationName, proactiveTransientRetry)
		if err != nil {
			return false, err
		}
		queued = queued || q
	}
	return queued, nil
}

func besideMatchesPreference(rawTracks []byte, preferredLang string, includeDefault, allowCommentary bool) bool {
	var reading media.Reading
	if err := json.Unmarshal(rawTracks, &reading); err != nil || len(reading.Tracks) == 0 {
		return false
	}
	track := reading.Tracks[0]
	if track.Kind != "subtitle" || !track.Text || track.Unreadable {
		return false
	}
	if preferredLang != "" {
		if !allowCommentary && isCommentaryTrack(track) {
			return false
		}
		return matchesPreferredLanguage(track.Language, []string{preferredLang})
	}
	return includeDefault
}
