package collection

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	matchVersionRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
	providerIDRe   = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
)

// FileID describes an explicit TMDB or IMDb identifier found in a title's file
// or folder name, both before and after a hand pick. Clashes is true only when
// chosenByHand is true and the file/folder ID disagrees with the chosen record,
// conflicts, or could not be resolved.
type FileID struct {
	TMDBID     string
	IMDbID     string
	ProviderID string
	Title      string
	Year       *int
	Clashes    bool
}

// storedFileID caches what a title's file/folder-name IDs resolve to so
// getTitleMatch never calls TMDB. Failed transient lookups are never cached as
// resolved; instead RetryCount and RetryAfter record a backoff window so the
// worker retries later without blocking episodes or arming a global cooldown.
type storedFileID struct {
	ForTMDBID  string     `json:"forTmdbId,omitempty"`
	ForIMDbID  string     `json:"forImdbId,omitempty"`
	Resolved   bool       `json:"resolved"`
	Conflict   bool       `json:"conflict,omitempty"`
	ProviderID string     `json:"providerId,omitempty"`
	Title      string     `json:"title,omitempty"`
	Year       *int       `json:"year,omitempty"`
	RetryCount int        `json:"retryCount,omitempty"`
	RetryAfter *time.Time `json:"retryAfter,omitempty"`
}

var fileIDBackoffSteps = []time.Duration{
	5 * time.Minute,
	15 * time.Minute,
	1 * time.Hour,
	6 * time.Hour,
	24 * time.Hour,
}

func fileIDLookupBackoff(prev *storedFileID, fileTMDB, fileIMDb string, now time.Time) *storedFileID {
	count := 0
	if prev != nil && !prev.Resolved && prev.ForTMDBID == fileTMDB && prev.ForIMDbID == fileIMDb {
		count = prev.RetryCount
	}
	step := count
	if step >= len(fileIDBackoffSteps) {
		step = len(fileIDBackoffSteps) - 1
	}
	next := now.Add(fileIDBackoffSteps[step])
	return &storedFileID{
		ForTMDBID:  fileTMDB,
		ForIMDbID:  fileIMDb,
		Resolved:   false,
		RetryCount: count + 1,
		RetryAfter: &next,
	}
}

func marshalFileID(info *storedFileID) (*string, error) {
	if info == nil {
		return nil, nil
	}
	data, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	text := string(data)
	return &text, nil
}

func unmarshalFileID(raw *string) *storedFileID {
	if raw == nil || *raw == "" || *raw == "null" {
		return nil
	}
	var info storedFileID
	if err := json.Unmarshal([]byte(*raw), &info); err != nil {
		return nil
	}
	return &info
}

// fileIDNeedsLookup reports whether cached file-ID metadata is missing, belongs
// to different file/folder IDs than currently stored, or is unresolved with its
// backoff elapsed. This predicate matches the SQL check in Enricher.nextDue.
func fileIDNeedsLookup(cached *storedFileID, fileTMDB, fileIMDb string, now time.Time) bool {
	if fileTMDB == "" && fileIMDb == "" {
		return false
	}
	if cached == nil || cached.ForTMDBID != fileTMDB || cached.ForIMDbID != fileIMDb {
		return true
	}
	if cached.Resolved {
		return false
	}
	return cached.RetryAfter == nil || !cached.RetryAfter.After(now)
}

func fileIDFromResult(fileTMDB, fileIMDb string, result providerResult) *storedFileID {
	if fileTMDB == "" && fileIMDb == "" {
		return nil
	}
	info := &storedFileID{
		ForTMDBID: fileTMDB,
		ForIMDbID: fileIMDb,
		Resolved:  true,
		Conflict:  result.Conflict,
	}
	if !result.NoMatch && !result.Conflict {
		if result.ProviderID != nil && *result.ProviderID > 0 {
			info.ProviderID = strconv.FormatInt(*result.ProviderID, 10)
		}
		if result.Facts.Title != nil {
			info.Title = *result.Facts.Title
		}
		info.Year = result.Facts.Year
	}
	return info
}

func fileIDForResponse(chosenByHand bool, chosenOrCurrentID *int64, fileTMDB, fileIMDb string, cached *storedFileID, currentFacts Facts) *FileID {
	if fileTMDB == "" && fileIMDb == "" {
		return nil
	}
	out := &FileID{
		TMDBID: fileTMDB,
		IMDbID: fileIMDb,
	}
	var chosenIDStr string
	if chosenOrCurrentID != nil && *chosenOrCurrentID > 0 {
		chosenIDStr = strconv.FormatInt(*chosenOrCurrentID, 10)
	}
	if cached != nil && cached.Resolved && cached.ForTMDBID == fileTMDB && cached.ForIMDbID == fileIMDb {
		out.ProviderID = cached.ProviderID
		out.Title = cached.Title
		out.Year = cached.Year
		if chosenByHand {
			out.Clashes = cached.Conflict || out.ProviderID == "" || chosenIDStr == "" || out.ProviderID != chosenIDStr
		}
		return out
	}
	// Pre-migration fallback when the single explicit TMDB ID already matches
	// the loaded current record without calling the provider.
	if fileTMDB != "" && fileIMDb == "" && chosenIDStr != "" && fileTMDB == chosenIDStr {
		out.ProviderID = chosenIDStr
		if currentFacts.Title != nil {
			out.Title = *currentFacts.Title
		}
		out.Year = currentFacts.Year
		out.Clashes = false
		return out
	}
	if chosenByHand {
		out.Clashes = true
	}
	return out
}

// resolveFileID looks up what (fileTMDB, fileIMDb) resolves to on TMDB. If the
// lookup succeeds (including 404 unknown ID or conflicting IDs), it returns a
// Resolved=true entry safe to cache. If a transient provider error occurs, it
// returns (nil, err) so the caller never caches a false clash permanently.
func resolveFileID(ctx context.Context, client *tmdbClient, isShow bool, fileTMDB, fileIMDb string, known *providerResult, onRateLimit func(error)) (*storedFileID, error) {
	fileTMDB = strings.TrimSpace(fileTMDB)
	fileIMDb = strings.TrimSpace(fileIMDb)
	if fileTMDB == "" && fileIMDb == "" {
		return nil, nil
	}
	if known != nil && known.ProviderID != nil && *known.ProviderID > 0 && fileIMDb == "" && fileTMDB == strconv.FormatInt(*known.ProviderID, 10) {
		return fileIDFromResult(fileTMDB, fileIMDb, *known), nil
	}
	byID := client.movieByID
	if isShow {
		byID = client.showByID
	}
	result, err := client.resolveByIDs(ctx, fileTMDB, fileIMDb, byID, isShow)
	if err != nil {
		if onRateLimit != nil && isRealRateLimit(err) {
			onRateLimit(err)
		}
		return nil, err
	}
	if result.NoMatch {
		return &storedFileID{
			ForTMDBID: fileTMDB,
			ForIMDbID: fileIMDb,
			Resolved:  true,
		}, nil
	}
	if result.Conflict {
		info := &storedFileID{
			ForTMDBID: fileTMDB,
			ForIMDbID: fileIMDb,
			Resolved:  true,
			Conflict:  true,
		}
		// Best-effort lookup of whichever identifier resolves when both IDs disagree or one is unknown.
		if id, ok := parseTMDBID(fileTMDB); ok {
			if other, otherErr := byID(ctx, id); otherErr == nil && !other.NoMatch {
				if other.ProviderID != nil {
					info.ProviderID = strconv.FormatInt(*other.ProviderID, 10)
				}
				if other.Facts.Title != nil {
					info.Title = *other.Facts.Title
				}
				info.Year = other.Facts.Year
			}
		}
		if info.ProviderID == "" && fileIMDb != "" {
			if imdbID, ok := validIMDbID(fileIMDb); ok {
				if id, found, findErr := client.findByIMDb(ctx, imdbID, isShow); findErr == nil && found {
					if other, otherErr := byID(ctx, id); otherErr == nil && !other.NoMatch {
						if other.ProviderID != nil {
							info.ProviderID = strconv.FormatInt(*other.ProviderID, 10)
						}
						if other.Facts.Title != nil {
							info.Title = *other.Facts.Title
						}
						info.Year = other.Facts.Year
					}
				}
			}
		}
		return info, nil
	}
	return fileIDFromResult(fileTMDB, fileIMDb, result), nil
}

func computeMatchVersion(titleID, kind, name string, year *int, tmdbID, imdbID, provider string, providerID *int64, chosenByHand bool, revision int64) string {
	var providerIDStr string
	if providerID != nil && *providerID > 0 {
		providerIDStr = strconv.FormatInt(*providerID, 10)
	}
	parts := []string{
		titleID,
		kind,
		name,
		intText(year),
		tmdbID,
		imdbID,
		strings.ToLower(strings.TrimSpace(provider)),
		providerIDStr,
		strconv.FormatBool(chosenByHand),
		strconv.FormatInt(revision, 10),
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
	return hex.EncodeToString(sum[:])
}

// ValidateMatchVersion reports whether raw is a syntactically valid opaque
// match version token issued by getTitleMatch.
func ValidateMatchVersion(raw string) bool {
	return matchVersionRe.MatchString(raw)
}

// ValidateProviderID parses a strictly positive canonical TMDB record id.
func ValidateProviderID(raw string) (int64, bool) {
	if !providerIDRe.MatchString(raw) {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	return id, err == nil && id > 0
}

// ValidateMatchProvider reports whether provider is empty or names TMDB.
func ValidateMatchProvider(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	return trimmed == "" || strings.EqualFold(trimmed, tmdbProviderName)
}

type matchSnapshot struct {
	title            matchTitleRow
	provider         string
	providerID       *int64
	chosenProviderID *int64
	chosenByHand     bool
	matchRevision    int64
	localName        *string
	localYear        *int
	matchVersion     string
}

type matchQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func readMatchSnapshot(ctx context.Context, db matchQuerier, titleID string, forUpdate bool) (matchSnapshot, error) {
	var snap matchSnapshot
	lock := ""
	if forUpdate {
		lock = " FOR UPDATE"
	}
	err := db.QueryRow(ctx, `SELECT id::text, kind, name, year, COALESCE(tmdb_id, ''), COALESCE(imdb_id, ''),
			COALESCE(picture_location, ''), COALESCE(picture_key, ''), COALESCE(picture_version, '')
		FROM items
		WHERE id = $1::uuid AND hidden_since IS NULL AND merged_into IS NULL AND kind IN ('film', 'show')`+lock,
		titleID).Scan(
		&snap.title.id, &snap.title.kind, &snap.title.name, &snap.title.year,
		&snap.title.tmdbID, &snap.title.imdbID,
		&snap.title.poster.Location, &snap.title.poster.Key, &snap.title.poster.Version,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return matchSnapshot{}, ErrMatchTitleNotFound
	}
	if err != nil {
		return matchSnapshot{}, err
	}
	err = db.QueryRow(ctx, `SELECT provider, provider_id, chosen_provider_id, chosen_by_hand, match_revision, local_name, local_year
		FROM title_enrichment WHERE item_id = $1::uuid`+lock, titleID).Scan(
		&snap.provider, &snap.providerID, &snap.chosenProviderID, &snap.chosenByHand, &snap.matchRevision, &snap.localName, &snap.localYear)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return matchSnapshot{}, err
	}
	effectiveID := snap.providerID
	if snap.chosenByHand && snap.chosenProviderID != nil && *snap.chosenProviderID > 0 {
		effectiveID = snap.chosenProviderID
	}
	snap.matchVersion = computeMatchVersion(
		snap.title.id, snap.title.kind, snap.title.name, snap.title.year,
		snap.title.tmdbID, snap.title.imdbID,
		snap.provider, effectiveID, snap.chosenByHand, snap.matchRevision,
	)
	return snap, nil
}

type showEpisodeTarget struct {
	id      string
	season  *int
	episode *int
}

type fetchedEpisode struct {
	id             string
	fingerprint    string
	noMatch        bool
	providerID     *int64
	facts          Facts
	still          *stillBytes
	stillTransient bool
}

type fetchedArtwork struct {
	posterPath        string
	poster            *stillBytes
	posterTransient   bool
	backdropPath      string
	backdrop          *stillBytes
	backdropTransient bool
}

func (art fetchedArtwork) hasTransient() bool {
	return art.posterTransient || art.backdropTransient
}

func listShowEpisodes(ctx context.Context, pool *pgxpool.Pool, showID string) ([]showEpisodeTarget, error) {
	rows, err := pool.Query(ctx, `SELECT e.id::text, e.season, e.episode
		FROM items s
		JOIN items e ON e.parent_id = s.id AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
		WHERE s.parent_id = $1::uuid AND s.kind = 'season' AND s.hidden_since IS NULL AND s.merged_into IS NULL
		ORDER BY s.season = 0, s.season, e.episode, e.episode_last, e.id`, showID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (showEpisodeTarget, error) {
		var ep showEpisodeTarget
		err := row.Scan(&ep.id, &ep.season, &ep.episode)
		return ep, err
	})
}

func (service *MatchService) fetchTitleArtwork(ctx context.Context, itemID string, result providerResult) fetchedArtwork {
	var art fetchedArtwork
	if service.Made == nil {
		return art
	}
	if result.PosterPath != "" {
		picture, err := service.client.image(ctx, result.PosterPath)
		switch {
		case err == nil:
			prepared := picture.under("posters", itemID)
			art.posterPath = result.PosterPath
			art.poster = &prepared
		case imageUnavailable(err):
			service.Log.Warn("a chosen match poster is unavailable", "item_id", itemID, "reason", err.Error())
		default:
			if isRealRateLimit(err) {
				service.recordRateLimit(ctx, err)
			}
			art.posterTransient = true
			service.Log.Warn("a chosen match poster download failed transiently; scheduling retry", "item_id", itemID, "reason", err.Error())
		}
	}
	if result.BackdropPath != "" {
		picture, err := service.client.backdrop(ctx, result.BackdropPath)
		switch {
		case err == nil:
			prepared := picture.under("backdrops", itemID)
			art.backdropPath = result.BackdropPath
			art.backdrop = &prepared
		case imageUnavailable(err):
			service.Log.Warn("a chosen match backdrop is unavailable", "item_id", itemID, "reason", err.Error())
		default:
			if isRealRateLimit(err) {
				service.recordRateLimit(ctx, err)
			}
			art.backdropTransient = true
			service.Log.Warn("a chosen match backdrop download failed transiently; scheduling retry", "item_id", itemID, "reason", err.Error())
		}
	}
	return art
}

func (service *MatchService) fetchShowEpisodes(callerCtx, workCtx context.Context, showID string, showResult providerResult, episodes []showEpisodeTarget, manual bool, autoShowName string, autoShowYear *int, autoTMDB, autoIMDb string) ([]fetchedEpisode, error) {
	if showResult.ProviderID == nil || *showResult.ProviderID <= 0 || len(episodes) == 0 {
		return nil, nil
	}
	seriesID := *showResult.ProviderID
	limit := min(len(episodes), service.MaxSyncEpisodes)
	budgetCtx, cancel := context.WithTimeout(workCtx, service.EpisodeBudget)
	defer cancel()

	out := make([]fetchedEpisode, 0, limit)
	for i := 0; i < limit; i++ {
		ep := episodes[i]
		fingerprint := ""
		if manual {
			fingerprint = manualEpisodeFingerprint(showID, seriesID, ep.season, ep.episode)
		} else {
			fingerprint = queryFingerprintForLanguage(kindEpisode, "", nil, autoShowName, autoShowYear, ep.season, ep.episode, autoTMDB, autoIMDb, service.effectiveLanguage())
		}
		if ep.season == nil || ep.episode == nil {
			out = append(out, fetchedEpisode{id: ep.id, fingerprint: fingerprint, noMatch: true})
			continue
		}
		epResult, err := service.client.episode(budgetCtx, seriesID, *ep.season, *ep.episode)
		if err != nil {
			if callerCtx.Err() != nil {
				return nil, callerCtx.Err()
			}
			// If the overall episode sync budget elapsed after fetching earlier
			// episodes cleanly, commit what we have and leave remaining episodes
			// cleared so the worker finishes them against the new show match.
			if i > 0 && errors.Is(budgetCtx.Err(), context.DeadlineExceeded) && workCtx.Err() == nil {
				break
			}
			return nil, service.handleApplyProviderError(callerCtx, workCtx, err)
		}
		if epResult.NoMatch {
			if !manual {
				fingerprint = unmatchedQueryFingerprint(kindEpisode, "", nil, autoShowName, autoShowYear, ep.season, ep.episode, autoTMDB, autoIMDb, service.effectiveLanguage())
			}
			out = append(out, fetchedEpisode{id: ep.id, fingerprint: fingerprint, noMatch: true})
			continue
		}
		merged := mergeShowFacts(epResult.Facts, showResult.Facts)
		var still *stillBytes
		var stillTransient bool
		if service.Made != nil && epResult.StillPath != "" {
			picture, imageErr := service.client.image(budgetCtx, epResult.StillPath)
			switch {
			case imageErr == nil:
				prepared := picture.forItem(ep.id)
				still = &prepared
			case imageUnavailable(imageErr):
				service.Log.Warn("an episode still is unavailable while applying a show match", "item_id", ep.id, "reason", imageErr.Error())
			default:
				if isRealRateLimit(imageErr) {
					service.recordRateLimit(callerCtx, imageErr)
				}
				stillTransient = true
				service.Log.Warn("an episode still download failed transiently; scheduling retry", "item_id", ep.id, "reason", imageErr.Error())
			}
		}
		out = append(out, fetchedEpisode{
			id:             ep.id,
			fingerprint:    fingerprint,
			providerID:     epResult.ProviderID,
			facts:          merged,
			still:          still,
			stillTransient: stillTransient,
		})
	}
	return out, nil
}

func (service *MatchService) handleApplyProviderError(callerCtx, workCtx context.Context, err error) error {
	if callerCtx.Err() != nil {
		return callerCtx.Err()
	}
	if isNotFound(err) {
		return ErrMatchNotFound
	}
	return service.handleProviderError(callerCtx, workCtx, err)
}

// lockAssetsSorted acquires ONE pooled connection and holds all shared asset
// locks on it in sorted UUID order, preventing both deadlocks and connection
// pool exhaustion on large shows.
func (service *MatchService) lockAssetsSorted(ctx context.Context, ids []string) (*pgxpool.Conn, error) {
	if service.Made == nil || len(ids) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	conn, err := service.Pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	for _, id := range sorted {
		if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock_shared(hashtextextended($1, 0))", "asset:"+id); err != nil {
			unlockAssetShared(ctx, conn)
			return nil, err
		}
	}
	return conn, nil
}

func (service *MatchService) uploadArtwork(ctx context.Context, art fetchedArtwork, episodes []fetchedEpisode) error {
	if service.Made == nil {
		return nil
	}
	if art.poster != nil {
		if err := ensureObject(ctx, service.Made, art.poster.key, art.poster.bytes); err != nil {
			return &providerError{reason: failureStore}
		}
	}
	if art.backdrop != nil {
		if err := ensureObject(ctx, service.Made, art.backdrop.key, art.backdrop.bytes); err != nil {
			return &providerError{reason: failureStore}
		}
	}
	for _, ep := range episodes {
		if ep.still != nil {
			if err := ensureObject(ctx, service.Made, ep.still.key, ep.still.bytes); err != nil {
				return &providerError{reason: failureStore}
			}
		}
	}
	return nil
}

func assetIDsForUpload(titleID string, art fetchedArtwork, episodes []fetchedEpisode) []string {
	var ids []string
	if art.poster != nil || art.backdrop != nil {
		ids = append(ids, titleID)
	}
	for _, ep := range episodes {
		if ep.still != nil {
			ids = append(ids, ep.id)
		}
	}
	return ids
}

func applyTitleDisplay(ctx context.Context, tx pgx.Tx, titleID, name string, year *int) error {
	sortName, sortGroup := sortFacts(name)
	_, err := tx.Exec(ctx, `UPDATE items SET name = $2, year = $3, sort_name = $4, sort_group = $5
		WHERE id = $1::uuid`, titleID, name, year, sortName, sortGroup)
	return err
}

func syncProviderPicturesInTx(ctx context.Context, tx pgx.Tx, titleID, madeLocation string, art fetchedArtwork, recordChanged bool, now time.Time) error {
	applyOne := func(kind, path string, pic *stillBytes, transient bool) error {
		if transient && !recordChanged {
			// Keep the same record's existing picture until the worker retries the transient failure.
			return nil
		}
		if pic == nil {
			_, err := tx.Exec(ctx, `DELETE FROM title_provider_pictures WHERE item_id = $1::uuid AND kind = $2`, titleID, kind)
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO title_provider_pictures
				(item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (item_id, kind) DO UPDATE SET
				provider_path = EXCLUDED.provider_path, location = EXCLUDED.location, key = EXCLUDED.key,
				sha256 = EXCLUDED.sha256, width = EXCLUDED.width, height = EXCLUDED.height,
				fetched_at = EXCLUDED.fetched_at`,
			titleID, kind, path, madeLocation, pic.key, pic.sha256, pic.width, pic.height, now)
		return err
	}
	if err := applyOne("poster", art.posterPath, art.poster, art.posterTransient); err != nil {
		return err
	}
	return applyOne("wide", art.backdropPath, art.backdrop, art.backdropTransient)
}

func applyEpisodesInTx(ctx context.Context, tx pgx.Tx, madeLocation string, allEpisodeIDs []string, fetched []fetchedEpisode, now, nextRefresh time.Time) error {
	if len(allEpisodeIDs) == 0 {
		return nil
	}
	fetchedByID := make(map[string]fetchedEpisode, len(fetched))
	for _, ep := range fetched {
		fetchedByID[ep.id] = ep
	}

	for _, id := range allEpisodeIDs {
		ep, ok := fetchedByID[id]
		if !ok {
			// Beyond the synchronous fetch budget: clear the previous show's
			// details and stills now so the worker fills them from the new show.
			if _, err := tx.Exec(ctx, `UPDATE title_enrichment SET
					query_fingerprint = NULL, provider_id = NULL, facts = NULL,
					fetched_at = NULL, next_refresh_at = $2, failure_count = 0, retry_at = NULL,
					last_failure = NULL, still_location = NULL, still_key = NULL, still_version = NULL,
					still_sha256 = NULL, still_at = NULL, updated_at = $2
				WHERE item_id = $1::uuid`, id, now); err != nil {
				return err
			}
			continue
		}
		if ep.noMatch {
			if _, err := tx.Exec(ctx, `INSERT INTO title_enrichment
					(item_id, provider, query_fingerprint, provider_id, facts, fetched_at, next_refresh_at,
					 failure_count, retry_at, last_failure,
					 still_location, still_key, still_version, still_sha256, still_at, updated_at)
				VALUES ($1::uuid, 'tmdb', $2, NULL, NULL, $3, $4, 0, NULL, NULL, NULL, NULL, NULL, NULL, NULL, $3)
				ON CONFLICT (item_id) DO UPDATE SET
					provider = 'tmdb', query_fingerprint = EXCLUDED.query_fingerprint,
					provider_id = NULL, facts = NULL, fetched_at = EXCLUDED.fetched_at,
					next_refresh_at = EXCLUDED.next_refresh_at, failure_count = 0, retry_at = NULL,
					last_failure = NULL, still_location = NULL, still_key = NULL, still_version = NULL,
					still_sha256 = NULL, still_at = NULL, updated_at = EXCLUDED.updated_at`,
				id, ep.fingerprint, now, nextRefresh); err != nil {
				return err
			}
			continue
		}
		encoded, err := json.Marshal(ep.facts)
		if err != nil {
			return err
		}
		epNextRefresh := nextRefresh
		if ep.stillTransient {
			epNextRefresh = now
		}
		var stillLoc, stillKey, stillVer, stillSHA *string
		var stillAt *time.Time
		if ep.still != nil {
			loc := madeLocation
			key := ep.still.key
			sha := ep.still.sha256
			at := now
			stillLoc, stillKey, stillVer, stillSHA, stillAt = &loc, &key, &sha, &sha, &at
		}
		if _, err := tx.Exec(ctx, `INSERT INTO title_enrichment
				(item_id, provider, query_fingerprint, provider_id, facts, fetched_at, next_refresh_at,
				 failure_count, retry_at, last_failure,
				 still_location, still_key, still_version, still_sha256, still_at, updated_at)
			VALUES ($1::uuid, 'tmdb', $2, $3, $4::jsonb, $5, $6, 0, NULL, NULL, $7, $8, $9, $10, $11, $5)
			ON CONFLICT (item_id) DO UPDATE SET
				provider = 'tmdb', query_fingerprint = EXCLUDED.query_fingerprint,
				provider_id = EXCLUDED.provider_id, facts = EXCLUDED.facts,
				fetched_at = EXCLUDED.fetched_at, next_refresh_at = EXCLUDED.next_refresh_at,
				failure_count = 0, retry_at = NULL, last_failure = NULL,
				still_location = EXCLUDED.still_location, still_key = EXCLUDED.still_key,
				still_version = EXCLUDED.still_version, still_sha256 = EXCLUDED.still_sha256,
				still_at = EXCLUDED.still_at, updated_at = EXCLUDED.updated_at`,
			id, ep.fingerprint, ep.providerID, string(encoded), now, epNextRefresh,
			stillLoc, stillKey, stillVer, stillSHA, stillAt); err != nil {
			return err
		}
	}
	return nil
}

// ApplyMatch applies an administrator's chosen TMDB record to a film or show at
// once, updating its displayed name, year, sort facts, searchable name, stored
// details, artwork, and (for a show) its episodes by existing season and
// episode numbers. A stale expectedMatchVersion is refused with ErrMatchChanged.
func (service *MatchService) ApplyMatch(ctx context.Context, titleID, provider, rawProviderID, expectedMatchVersion string) (TitleMatch, error) {
	service.prepare()
	if !ValidateMatchProvider(provider) || !ValidateMatchVersion(expectedMatchVersion) {
		return TitleMatch{}, ErrInvalidMatchRequest
	}
	providerID, ok := ValidateProviderID(rawProviderID)
	if !ok {
		return TitleMatch{}, ErrInvalidMatchRequest
	}
	resolved, err := readMatchTitle(ctx, service.Pool, titleID)
	if err != nil {
		return TitleMatch{}, err
	}
	if strings.TrimSpace(service.Key) == "" {
		return TitleMatch{}, ErrMetadataProviderNotConfigured
	}
	release, ok := tryTake(service.applyGate)
	if !ok {
		return TitleMatch{}, ErrMatchBusy
	}
	defer release()

	// Phase 1: fast concurrency check before hitting the provider.
	initial, err := readMatchSnapshot(ctx, service.Pool, resolved.id, false)
	if err != nil {
		return TitleMatch{}, err
	}
	if initial.matchVersion != expectedMatchVersion {
		return TitleMatch{}, ErrMatchChanged
	}

	workCtx, cancel := context.WithTimeout(ctx, service.ApplyTimeout)
	defer cancel()

	now := service.Now()
	if until, _, err := readProviderCooldown(workCtx, service.Pool); err != nil {
		return TitleMatch{}, err
	} else if until.After(now) {
		return TitleMatch{}, ErrMetadataProviderUnavailable
	}

	// Phase 2: fetch record, file-ID target info, artwork, and show episodes with no DB tx or lock held.
	isShow := initial.title.kind == kindShow
	var result providerResult
	if isShow {
		result, err = service.client.showByID(workCtx, providerID)
	} else {
		result, err = service.client.movieByID(workCtx, providerID)
	}
	if err != nil {
		return TitleMatch{}, service.handleApplyProviderError(ctx, workCtx, err)
	}
	if result.NoMatch || result.ProviderID == nil || *result.ProviderID <= 0 {
		return TitleMatch{}, ErrMatchNotFound
	}
	art := service.fetchTitleArtwork(workCtx, resolved.id, result)
	fileIDInfo, fileIDErr := resolveFileID(workCtx, service.client, isShow, initial.title.tmdbID, initial.title.imdbID, &result, func(err error) {
		service.recordRateLimit(ctx, err)
	})
	if fileIDErr != nil {
		// Never cache a transient lookup failure as resolved; worker will retry.
		service.Log.Warn("file identifier lookup failed transiently during apply; leaving unresolved for retry", "item_id", resolved.id, "reason", fileIDErr.Error())
		fileIDInfo = nil
	}

	var allEpisodes []showEpisodeTarget
	var episodeIDs []string
	var fetchedEpisodes []fetchedEpisode
	if isShow {
		allEpisodes, err = listShowEpisodes(workCtx, service.Pool, resolved.id)
		if err != nil {
			return TitleMatch{}, err
		}
		episodeIDs = make([]string, len(allEpisodes))
		for i, ep := range allEpisodes {
			episodeIDs[i] = ep.id
		}
		fetchedEpisodes, err = service.fetchShowEpisodes(ctx, workCtx, resolved.id, result, allEpisodes, true, "", nil, "", "")
		if err != nil {
			return TitleMatch{}, err
		}
	}

	// Pre-check concurrency before uploading bytes to made storage.
	recheck, err := readMatchSnapshot(ctx, service.Pool, resolved.id, false)
	if err != nil {
		return TitleMatch{}, err
	}
	if recheck.matchVersion != expectedMatchVersion {
		return TitleMatch{}, ErrMatchChanged
	}

	// Phase 3: upload artwork under ONE connection holding sorted shared asset locks,
	// with a bounded deadline, then commit atomically under the enrichment lock.
	uploadCtx, uploadCancel := context.WithTimeout(ctx, defaultMatchUploadTimeout)
	defer uploadCancel()

	lockConn, err := service.lockAssetsSorted(uploadCtx, assetIDsForUpload(resolved.id, art, fetchedEpisodes))
	if err != nil {
		return TitleMatch{}, err
	}
	defer func() {
		if lockConn != nil {
			unlockAssetShared(ctx, lockConn)
		}
	}()
	if err := service.uploadArtwork(uploadCtx, art, fetchedEpisodes); err != nil {
		service.Log.Warn("could not store chosen match artwork", "item_id", resolved.id, "reason", err.Error())
		return TitleMatch{}, ErrMetadataProviderUnavailable
	}

	chosenID := *result.ProviderID
	encodedFacts, err := json.Marshal(result.Facts)
	if err != nil {
		return TitleMatch{}, err
	}
	fileIDJSON, err := marshalFileID(fileIDInfo)
	if err != nil {
		return TitleMatch{}, err
	}

	tx, err := service.Pool.Begin(uploadCtx)
	if err != nil {
		return TitleMatch{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if _, err := tx.Exec(uploadCtx, "SELECT pg_advisory_xact_lock(hashtextextended('enrichment:' || $1::uuid::text, 0))", resolved.id); err != nil {
		return TitleMatch{}, err
	}
	current, err := readMatchSnapshot(uploadCtx, tx, resolved.id, true)
	if err != nil {
		return TitleMatch{}, err
	}
	if current.matchVersion != expectedMatchVersion {
		return TitleMatch{}, ErrMatchChanged
	}

	// Preserve the original file-derived name and year across both manual
	// applies and auto-localized titles.
	localName := current.title.name
	localYear := current.title.year
	if current.localName != nil {
		localName = *current.localName
		localYear = current.localYear
	}
	displayName := current.title.name
	if result.Facts.Title != nil && strings.TrimSpace(*result.Facts.Title) != "" {
		displayName = strings.TrimSpace(*result.Facts.Title)
	}
	// Clear items.year to NULL when the chosen record has no year rather than keeping the old one.
	displayYear := result.Facts.Year
	searchName := Fold(displayName)
	nextRevision := current.matchRevision + 1
	now = service.Now()
	nextRefresh := now.Add(service.Refresh)
	if service.Made == nil || art.hasTransient() {
		// Trigger the worker immediately to download artwork when api has no made store
		// or when a poster/backdrop download failed transiently.
		nextRefresh = now
	}

	if err := applyTitleDisplay(uploadCtx, tx, resolved.id, displayName, displayYear); err != nil {
		return TitleMatch{}, err
	}
	if _, err := tx.Exec(uploadCtx, `INSERT INTO title_enrichment
			(item_id, provider, query_fingerprint, provider_id, chosen_provider_id, manual_name, manual_year,
			 facts, fetched_at, next_refresh_at, failure_count, retry_at, last_failure,
			 chosen_by_hand, match_revision, local_name, local_year, search_name, clash_info, updated_at)
		VALUES ($1::uuid, 'tmdb', $2, $3, $3, $4, $5, $6::jsonb, $7, $8, 0, NULL, NULL, true, $9, $10, $11, $12, $13::jsonb, $7)
		ON CONFLICT (item_id) DO UPDATE SET
			provider = 'tmdb',
			query_fingerprint = EXCLUDED.query_fingerprint,
			provider_id = EXCLUDED.provider_id,
			chosen_provider_id = EXCLUDED.chosen_provider_id,
			manual_name = EXCLUDED.manual_name,
			manual_year = EXCLUDED.manual_year,
			facts = EXCLUDED.facts,
			fetched_at = EXCLUDED.fetched_at,
			next_refresh_at = EXCLUDED.next_refresh_at,
			failure_count = 0,
			retry_at = NULL,
			last_failure = NULL,
			chosen_by_hand = true,
			match_revision = EXCLUDED.match_revision,
			local_name = EXCLUDED.local_name,
			local_year = EXCLUDED.local_year,
			search_name = EXCLUDED.search_name,
			clash_info = EXCLUDED.clash_info,
			updated_at = EXCLUDED.updated_at`,
		resolved.id, "manual:"+strconv.FormatInt(chosenID, 10), chosenID, displayName, displayYear,
		string(encodedFacts), now, nextRefresh, nextRevision, localName, localYear, searchName, fileIDJSON); err != nil {
		return TitleMatch{}, err
	}

	recordChanged := current.providerID == nil || *current.providerID != chosenID
	if err := syncProviderPicturesInTx(uploadCtx, tx, resolved.id, service.MadeLocation, art, recordChanged, now); err != nil {
		return TitleMatch{}, err
	}
	if isShow {
		if err := applyEpisodesInTx(uploadCtx, tx, service.MadeLocation, episodeIDs, fetchedEpisodes, now, nextRefresh); err != nil {
			return TitleMatch{}, err
		}
	}

	if err := tx.Commit(uploadCtx); err != nil {
		return TitleMatch{}, err
	}
	if lockConn != nil {
		unlockAssetShared(ctx, lockConn)
		lockConn = nil
	}
	// Retired objects are collected by asset_sweep under exclusive asset locks.
	return service.CurrentMatch(ctx, resolved.id)
}

// ResetMatch returns a film or show to automatic matching immediately,
// restoring its file-derived listed name and year and re-evaluating its match
// (using an explicit file/folder ID if present, else name-and-year matching).
// When the title is not currently hand-picked, it is a safe no-op.
func (service *MatchService) ResetMatch(ctx context.Context, titleID, expectedMatchVersion string) (TitleMatch, error) {
	service.prepare()
	if !ValidateMatchVersion(expectedMatchVersion) {
		return TitleMatch{}, ErrInvalidMatchRequest
	}
	resolved, err := readMatchTitle(ctx, service.Pool, titleID)
	if err != nil {
		return TitleMatch{}, err
	}
	release, ok := tryTake(service.applyGate)
	if !ok {
		return TitleMatch{}, ErrMatchBusy
	}
	defer release()

	initial, err := readMatchSnapshot(ctx, service.Pool, resolved.id, false)
	if err != nil {
		return TitleMatch{}, err
	}
	if initial.matchVersion != expectedMatchVersion {
		return TitleMatch{}, ErrMatchChanged
	}
	if !initial.chosenByHand {
		return service.CurrentMatch(ctx, resolved.id)
	}

	restoredName := initial.title.name
	restoredYear := initial.title.year
	if initial.localName != nil {
		restoredName = *initial.localName
		restoredYear = initial.localYear
	}

	isShow := initial.title.kind == kindShow
	hasProvider := strings.TrimSpace(service.Key) != ""
	var result providerResult
	var art fetchedArtwork
	var fileIDInfo *storedFileID
	var allEpisodes []showEpisodeTarget
	var episodeIDs []string
	var fetchedEpisodes []fetchedEpisode
	var fingerprint string

	if hasProvider {
		workCtx, cancel := context.WithTimeout(ctx, service.ApplyTimeout)
		defer cancel()

		now := service.Now()
		if until, _, err := readProviderCooldown(workCtx, service.Pool); err != nil {
			return TitleMatch{}, err
		} else if until.After(now) {
			return TitleMatch{}, ErrMetadataProviderUnavailable
		}

		lang := service.effectiveLanguage()
		fingerprint = queryFingerprintForLanguage(initial.title.kind, restoredName, restoredYear, "", nil, nil, nil, initial.title.tmdbID, initial.title.imdbID, lang)
		var nfo nfoIDs
		if nfo, err = readNFOIDs(workCtx, service.Pool, resolved.id); err != nil {
			return TitleMatch{}, err
		}
		// The pick being reset is no record to keep. The enricher records why an
		// NFO was not used.
		result, _, err = service.client.lookFor(workCtx, isShow, restoredName, intValue(restoredYear), initial.title.tmdbID, initial.title.imdbID, nfo, 0)
		if err != nil {
			return TitleMatch{}, service.handleProviderError(ctx, workCtx, err)
		}
		if result.NoMatch {
			fingerprint = unmatchedQueryFingerprint(initial.title.kind, restoredName, restoredYear, "", nil, nil, nil, initial.title.tmdbID, initial.title.imdbID, lang)
		}
		if initial.title.tmdbID != "" || initial.title.imdbID != "" {
			if !result.NoMatch && !result.Conflict {
				fileIDInfo = fileIDFromResult(initial.title.tmdbID, initial.title.imdbID, result)
			} else if result.NoMatch {
				fileIDInfo = &storedFileID{ForTMDBID: initial.title.tmdbID, ForIMDbID: initial.title.imdbID, Resolved: true}
			}
		}
		if !result.NoMatch && !result.Conflict && result.ProviderID != nil && *result.ProviderID > 0 {
			art = service.fetchTitleArtwork(workCtx, resolved.id, result)
		}
		if isShow {
			allEpisodes, err = listShowEpisodes(workCtx, service.Pool, resolved.id)
			if err != nil {
				return TitleMatch{}, err
			}
			episodeIDs = make([]string, len(allEpisodes))
			for i, ep := range allEpisodes {
				episodeIDs[i] = ep.id
			}
			if !result.NoMatch && !result.Conflict && result.ProviderID != nil && *result.ProviderID > 0 {
				fetchedEpisodes, err = service.fetchShowEpisodes(ctx, workCtx, resolved.id, result, allEpisodes, false, restoredName, restoredYear, initial.title.tmdbID, initial.title.imdbID)
				if err != nil {
					return TitleMatch{}, err
				}
			} else {
				for _, ep := range allEpisodes {
					epFP := unmatchedQueryFingerprint(kindEpisode, "", nil, restoredName, restoredYear, ep.season, ep.episode, initial.title.tmdbID, initial.title.imdbID, lang)
					fetchedEpisodes = append(fetchedEpisodes, fetchedEpisode{id: ep.id, fingerprint: epFP, noMatch: true})
				}
			}
		}
	} else if isShow {
		allEpisodes, err = listShowEpisodes(ctx, service.Pool, resolved.id)
		if err != nil {
			return TitleMatch{}, err
		}
		episodeIDs = make([]string, len(allEpisodes))
		for i, ep := range allEpisodes {
			episodeIDs[i] = ep.id
		}
	}

	recheck, err := readMatchSnapshot(ctx, service.Pool, resolved.id, false)
	if err != nil {
		return TitleMatch{}, err
	}
	if recheck.matchVersion != expectedMatchVersion {
		return TitleMatch{}, ErrMatchChanged
	}
	if !recheck.chosenByHand {
		return service.CurrentMatch(ctx, resolved.id)
	}

	uploadCtx, uploadCancel := context.WithTimeout(ctx, defaultMatchUploadTimeout)
	defer uploadCancel()

	lockConn, err := service.lockAssetsSorted(uploadCtx, assetIDsForUpload(resolved.id, art, fetchedEpisodes))
	if err != nil {
		return TitleMatch{}, err
	}
	defer func() {
		if lockConn != nil {
			unlockAssetShared(ctx, lockConn)
		}
	}()
	if err := service.uploadArtwork(uploadCtx, art, fetchedEpisodes); err != nil {
		service.Log.Warn("could not store automatic match artwork", "item_id", resolved.id, "reason", err.Error())
		return TitleMatch{}, ErrMetadataProviderUnavailable
	}

	tx, err := service.Pool.Begin(uploadCtx)
	if err != nil {
		return TitleMatch{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if _, err := tx.Exec(uploadCtx, "SELECT pg_advisory_xact_lock(hashtextextended('enrichment:' || $1::uuid::text, 0))", resolved.id); err != nil {
		return TitleMatch{}, err
	}
	current, err := readMatchSnapshot(uploadCtx, tx, resolved.id, true)
	if err != nil {
		return TitleMatch{}, err
	}
	if current.matchVersion != expectedMatchVersion {
		return TitleMatch{}, ErrMatchChanged
	}
	if !current.chosenByHand {
		_ = tx.Rollback(ctx)
		if lockConn != nil {
			unlockAssetShared(ctx, lockConn)
			lockConn = nil
		}
		return service.CurrentMatch(ctx, resolved.id)
	}

	finalName := current.title.name
	finalYear := current.title.year
	if current.localName != nil {
		finalName = *current.localName
		finalYear = current.localYear
	}
	if err := applyTitleDisplay(uploadCtx, tx, resolved.id, finalName, finalYear); err != nil {
		return TitleMatch{}, err
	}

	now := service.Now()
	nextRefresh := now.Add(service.Refresh)
	nextRevision := current.matchRevision + 1

	var providerID *int64
	var factsValue *string
	var lastFailure *string
	var fetchedAt *time.Time
	var fpValue *string
	if hasProvider {
		fpValue = &fingerprint
		fetchedAt = &now
		if !result.NoMatch && !result.Conflict && result.ProviderID != nil && *result.ProviderID > 0 {
			providerID = result.ProviderID
			encoded, err := json.Marshal(result.Facts)
			if err != nil {
				return TitleMatch{}, err
			}
			text := string(encoded)
			factsValue = &text
			if service.Made == nil || art.hasTransient() {
				nextRefresh = now
			}
		} else if result.Reason != "" {
			reason := result.Reason
			lastFailure = &reason
		}
	} else {
		nextRefresh = now
	}
	fileIDJSON, err := marshalFileID(fileIDInfo)
	if err != nil {
		return TitleMatch{}, err
	}

	if _, err := tx.Exec(uploadCtx, `INSERT INTO title_enrichment
			(item_id, provider, query_fingerprint, provider_id, chosen_provider_id, manual_name, manual_year,
			 facts, fetched_at, next_refresh_at, failure_count, retry_at, last_failure,
			 chosen_by_hand, match_revision, local_name, local_year, search_name, clash_info, updated_at)
		VALUES ($1::uuid, 'tmdb', $2, $3, NULL, NULL, NULL, $4::jsonb, $5, $6, 0, NULL, $7, false, $8, NULL, NULL, NULL, $9::jsonb, $10)
		ON CONFLICT (item_id) DO UPDATE SET
			provider = 'tmdb',
			query_fingerprint = EXCLUDED.query_fingerprint,
			provider_id = EXCLUDED.provider_id,
			chosen_provider_id = NULL,
			manual_name = NULL,
			manual_year = NULL,
			facts = EXCLUDED.facts,
			fetched_at = EXCLUDED.fetched_at,
			next_refresh_at = EXCLUDED.next_refresh_at,
			failure_count = 0,
			retry_at = NULL,
			last_failure = EXCLUDED.last_failure,
			chosen_by_hand = false,
			match_revision = EXCLUDED.match_revision,
			local_name = NULL,
			local_year = NULL,
			search_name = NULL,
			clash_info = EXCLUDED.clash_info,
			updated_at = EXCLUDED.updated_at`,
		resolved.id, fpValue, providerID, factsValue, fetchedAt, nextRefresh, lastFailure, nextRevision, fileIDJSON, now); err != nil {
		return TitleMatch{}, err
	}

	recordChanged := current.providerID == nil || providerID == nil || *current.providerID != *providerID
	if err := syncProviderPicturesInTx(uploadCtx, tx, resolved.id, service.MadeLocation, art, recordChanged, now); err != nil {
		return TitleMatch{}, err
	}
	if isShow {
		if err := applyEpisodesInTx(uploadCtx, tx, service.MadeLocation, episodeIDs, fetchedEpisodes, now, nextRefresh); err != nil {
			return TitleMatch{}, err
		}
	}

	if err := tx.Commit(uploadCtx); err != nil {
		return TitleMatch{}, err
	}
	if lockConn != nil {
		unlockAssetShared(ctx, lockConn)
		lockConn = nil
	}
	// Retired objects are collected by asset_sweep under exclusive asset locks.
	return service.CurrentMatch(ctx, resolved.id)
}
