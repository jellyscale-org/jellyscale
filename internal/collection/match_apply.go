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

// FileIDClash describes a clash between an administrator's chosen match and
// an explicit TMDB or IMDb identifier in a file or folder name.
type FileIDClash struct {
	TMDBID     string
	IMDbID     string
	ProviderID string
	Title      string
	Year       *int
}

// storedClash records what a title's file/folder-name IDs resolved to against
// the administrator's chosen providerId so getTitleMatch never calls TMDB.
type storedClash struct {
	ForProviderID int64  `json:"forProviderId"`
	ForTMDBID     string `json:"forTmdbId,omitempty"`
	ForIMDbID     string `json:"forImdbId,omitempty"`
	Clash         bool   `json:"clash"`
	ProviderID    string `json:"providerId,omitempty"`
	Title         string `json:"title,omitempty"`
	Year          *int   `json:"year,omitempty"`
}

func marshalClash(clash *storedClash) (*string, error) {
	if clash == nil {
		return nil, nil
	}
	data, err := json.Marshal(clash)
	if err != nil {
		return nil, err
	}
	text := string(data)
	return &text, nil
}

func unmarshalClash(raw *string) *storedClash {
	if raw == nil || *raw == "" || *raw == "null" {
		return nil
	}
	var clash storedClash
	if err := json.Unmarshal([]byte(*raw), &clash); err != nil {
		return nil
	}
	return &clash
}

func clashNeedsRefresh(clash *storedClash, chosenProviderID int64, fileTMDB, fileIMDb string) bool {
	if fileTMDB == "" && fileIMDb == "" {
		return false
	}
	if fileTMDB == strconv.FormatInt(chosenProviderID, 10) && fileIMDb == "" {
		return false
	}
	if clash == nil {
		return true
	}
	return clash.ForProviderID != chosenProviderID || clash.ForTMDBID != fileTMDB || clash.ForIMDbID != fileIMDb
}

func fileIDClashForResponse(chosenByHand bool, chosenProviderID int64, fileTMDB, fileIMDb string, cached *storedClash) *FileIDClash {
	if !chosenByHand || (fileTMDB == "" && fileIMDb == "") {
		return nil
	}
	if fileTMDB == strconv.FormatInt(chosenProviderID, 10) && fileIMDb == "" {
		return nil
	}
	if cached != nil && cached.ForProviderID == chosenProviderID && cached.ForTMDBID == fileTMDB && cached.ForIMDbID == fileIMDb {
		if !cached.Clash {
			return nil
		}
		return &FileIDClash{
			TMDBID:     fileTMDB,
			IMDbID:     fileIMDb,
			ProviderID: cached.ProviderID,
			Title:      cached.Title,
			Year:       cached.Year,
		}
	}
	// Report the clash immediately from stored file/folder IDs even before the
	// provider lookup has populated the clashing record's title and year.
	return &FileIDClash{
		TMDBID: fileTMDB,
		IMDbID: fileIMDb,
	}
}

func resolveClash(ctx context.Context, client *tmdbClient, isShow bool, chosenProviderID int64, fileTMDB, fileIMDb string, onRateLimit func(error)) *storedClash {
	fileTMDB = strings.TrimSpace(fileTMDB)
	fileIMDb = strings.TrimSpace(fileIMDb)
	if fileTMDB == "" && fileIMDb == "" {
		return nil
	}
	if fileTMDB == strconv.FormatInt(chosenProviderID, 10) && fileIMDb == "" {
		return &storedClash{
			ForProviderID: chosenProviderID,
			ForTMDBID:     fileTMDB,
			Clash:         false,
		}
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
		// Degrade gracefully: keep recording that a clash exists without title/year.
		return &storedClash{
			ForProviderID: chosenProviderID,
			ForTMDBID:     fileTMDB,
			ForIMDbID:     fileIMDb,
			Clash:         true,
		}
	}
	if result.NoMatch {
		return &storedClash{
			ForProviderID: chosenProviderID,
			ForTMDBID:     fileTMDB,
			ForIMDbID:     fileIMDb,
			Clash:         true,
		}
	}
	if result.Conflict {
		clash := &storedClash{
			ForProviderID: chosenProviderID,
			ForTMDBID:     fileTMDB,
			ForIMDbID:     fileIMDb,
			Clash:         true,
		}
		// Best-effort lookup of the TMDB id when it differs from the chosen record.
		if id, ok := parseTMDBID(fileTMDB); ok && id != chosenProviderID {
			if other, otherErr := byID(ctx, id); otherErr == nil && !other.NoMatch {
				if other.ProviderID != nil {
					clash.ProviderID = strconv.FormatInt(*other.ProviderID, 10)
				}
				if other.Facts.Title != nil {
					clash.Title = *other.Facts.Title
				}
				clash.Year = other.Facts.Year
			}
		}
		return clash
	}
	if result.ProviderID != nil && *result.ProviderID == chosenProviderID {
		return &storedClash{
			ForProviderID: chosenProviderID,
			ForTMDBID:     fileTMDB,
			ForIMDbID:     fileIMDb,
			Clash:         false,
		}
	}
	clash := &storedClash{
		ForProviderID: chosenProviderID,
		ForTMDBID:     fileTMDB,
		ForIMDbID:     fileIMDb,
		Clash:         true,
	}
	if result.ProviderID != nil {
		clash.ProviderID = strconv.FormatInt(*result.ProviderID, 10)
	}
	if result.Facts.Title != nil {
		clash.Title = *result.Facts.Title
	}
	clash.Year = result.Facts.Year
	return clash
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
	title         matchTitleRow
	provider      string
	providerID    *int64
	chosenByHand  bool
	matchRevision int64
	localName     *string
	localYear     *int
	matchVersion  string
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
	err = db.QueryRow(ctx, `SELECT provider, provider_id, chosen_by_hand, match_revision, local_name, local_year
		FROM title_enrichment WHERE item_id = $1::uuid`+lock, titleID).Scan(
		&snap.provider, &snap.providerID, &snap.chosenByHand, &snap.matchRevision, &snap.localName, &snap.localYear)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return matchSnapshot{}, err
	}
	snap.matchVersion = computeMatchVersion(
		snap.title.id, snap.title.kind, snap.title.name, snap.title.year,
		snap.title.tmdbID, snap.title.imdbID,
		snap.provider, snap.providerID, snap.chosenByHand, snap.matchRevision,
	)
	return snap, nil
}

type showEpisodeTarget struct {
	id      string
	season  *int
	episode *int
}

type fetchedEpisode struct {
	id          string
	fingerprint string
	noMatch     bool
	providerID  *int64
	facts       Facts
	still       *stillBytes
}

type fetchedArtwork struct {
	posterPath   string
	poster       *stillBytes
	backdropPath string
	backdrop     *stillBytes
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
			service.Log.Warn("a chosen match poster could not be downloaded", "item_id", itemID, "reason", err.Error())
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
			service.Log.Warn("a chosen match backdrop could not be downloaded", "item_id", itemID, "reason", err.Error())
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
			fingerprint = queryFingerprint(kindEpisode, "", nil, autoShowName, autoShowYear, ep.season, ep.episode, autoTMDB, autoIMDb)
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
			out = append(out, fetchedEpisode{id: ep.id, fingerprint: fingerprint, noMatch: true})
			continue
		}
		merged := mergeShowFacts(epResult.Facts, showResult.Facts)
		var still *stillBytes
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
				service.Log.Warn("an episode still could not be downloaded while applying a show match", "item_id", ep.id, "reason", imageErr.Error())
			}
		}
		out = append(out, fetchedEpisode{
			id:          ep.id,
			fingerprint: fingerprint,
			providerID:  epResult.ProviderID,
			facts:       merged,
			still:       still,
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

func (service *MatchService) lockAssetsSorted(ctx context.Context, ids []string) ([]*pgxpool.Conn, error) {
	if service.Made == nil || len(ids) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	conns := make([]*pgxpool.Conn, 0, len(sorted))
	for _, id := range sorted {
		conn, err := lockAssetShared(ctx, service.Pool, id)
		if err != nil {
			for _, held := range conns {
				unlockAssetShared(ctx, held)
			}
			return nil, err
		}
		conns = append(conns, conn)
	}
	return conns, nil
}

func unlockAssets(ctx context.Context, conns []*pgxpool.Conn) {
	for _, conn := range conns {
		unlockAssetShared(ctx, conn)
	}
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

func syncProviderPicturesInTx(ctx context.Context, tx pgx.Tx, titleID, madeLocation string, art fetchedArtwork, now time.Time) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT kind, key FROM title_provider_pictures WHERE item_id = $1::uuid`, titleID)
	if err != nil {
		return nil, err
	}
	oldKeys := map[string]string{}
	for rows.Next() {
		var kind, key string
		if err := rows.Scan(&kind, &key); err != nil {
			rows.Close()
			return nil, err
		}
		oldKeys[kind] = key
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var retired []string
	applyOne := func(kind, path string, pic *stillBytes) error {
		oldKey := oldKeys[kind]
		if pic == nil {
			if oldKey != "" {
				if _, err := tx.Exec(ctx, `DELETE FROM title_provider_pictures WHERE item_id = $1::uuid AND kind = $2`, titleID, kind); err != nil {
					return err
				}
				retired = append(retired, oldKey)
			}
			return nil
		}
		if _, err := tx.Exec(ctx, `INSERT INTO title_provider_pictures
				(item_id, kind, provider_path, location, key, sha256, width, height, fetched_at)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (item_id, kind) DO UPDATE SET
				provider_path = EXCLUDED.provider_path, location = EXCLUDED.location, key = EXCLUDED.key,
				sha256 = EXCLUDED.sha256, width = EXCLUDED.width, height = EXCLUDED.height,
				fetched_at = EXCLUDED.fetched_at`,
			titleID, kind, path, madeLocation, pic.key, pic.sha256, pic.width, pic.height, now); err != nil {
			return err
		}
		if oldKey != "" && oldKey != pic.key {
			retired = append(retired, oldKey)
		}
		return nil
	}
	if err := applyOne("poster", art.posterPath, art.poster); err != nil {
		return nil, err
	}
	if err := applyOne("wide", art.backdropPath, art.backdrop); err != nil {
		return nil, err
	}
	return retired, nil
}

func applyEpisodesInTx(ctx context.Context, tx pgx.Tx, showID, madeLocation string, allEpisodeIDs []string, fetched []fetchedEpisode, now, nextRefresh time.Time) ([]string, error) {
	if len(allEpisodeIDs) == 0 {
		return nil, nil
	}
	// Collect existing still keys for all listed episodes so every retired still
	// is deleted after commit and no episode keeps the previous show's details.
	rows, err := tx.Query(ctx, `SELECT item_id::text, still_key FROM title_enrichment
		WHERE item_id = ANY($1::uuid[]) AND still_key IS NOT NULL`, allEpisodeIDs)
	if err != nil {
		return nil, err
	}
	oldStills := map[string]string{}
	for rows.Next() {
		var id, key string
		if err := rows.Scan(&id, &key); err != nil {
			rows.Close()
			return nil, err
		}
		oldStills[id] = key
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	fetchedByID := make(map[string]fetchedEpisode, len(fetched))
	for _, ep := range fetched {
		fetchedByID[ep.id] = ep
	}

	var retired []string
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
				return nil, err
			}
			if oldKey := oldStills[id]; oldKey != "" {
				retired = append(retired, oldKey)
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
				return nil, err
			}
			if oldKey := oldStills[id]; oldKey != "" {
				retired = append(retired, oldKey)
			}
			continue
		}
		encoded, err := json.Marshal(ep.facts)
		if err != nil {
			return nil, err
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
			id, ep.fingerprint, ep.providerID, string(encoded), now, nextRefresh,
			stillLoc, stillKey, stillVer, stillSHA, stillAt); err != nil {
			return nil, err
		}
		if oldKey := oldStills[id]; oldKey != "" && (stillKey == nil || *stillKey != oldKey) {
			retired = append(retired, oldKey)
		}
	}
	return retired, nil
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

	// Phase 2: fetch record, clash info, artwork, and show episodes with no DB tx or lock held.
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
	chosenID := *result.ProviderID
	art := service.fetchTitleArtwork(workCtx, resolved.id, result)
	clash := resolveClash(workCtx, service.client, isShow, chosenID, initial.title.tmdbID, initial.title.imdbID, func(err error) {
		service.recordRateLimit(ctx, err)
	})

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

	// Phase 3: upload artwork under shared asset locks, then commit atomically under the enrichment lock.
	lockConns, err := service.lockAssetsSorted(ctx, assetIDsForUpload(resolved.id, art, fetchedEpisodes))
	if err != nil {
		return TitleMatch{}, err
	}
	if err := service.uploadArtwork(ctx, art, fetchedEpisodes); err != nil {
		unlockAssets(ctx, lockConns)
		service.Log.Warn("could not store chosen match artwork", "item_id", resolved.id, "reason", err.Error())
		return TitleMatch{}, ErrMetadataProviderUnavailable
	}

	encodedFacts, err := json.Marshal(result.Facts)
	if err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}
	clashJSON, err := marshalClash(clash)
	if err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}

	tx, err := service.Pool.Begin(ctx)
	if err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('enrichment:' || $1::uuid::text, 0))", resolved.id); err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}
	current, err := readMatchSnapshot(ctx, tx, resolved.id, true)
	if err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}
	if current.matchVersion != expectedMatchVersion {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, ErrMatchChanged
	}

	// Preserve the original file-derived name and year across repeated manual applies.
	localName := current.title.name
	localYear := current.title.year
	if current.chosenByHand && current.localName != nil {
		localName = *current.localName
		localYear = current.localYear
	}
	displayName := current.title.name
	if result.Facts.Title != nil && strings.TrimSpace(*result.Facts.Title) != "" {
		displayName = strings.TrimSpace(*result.Facts.Title)
	}
	displayYear := result.Facts.Year
	if displayYear == nil {
		displayYear = current.title.year
	}
	searchName := Fold(displayName)
	nextRevision := current.matchRevision + 1
	now = service.Now()
	nextRefresh := now.Add(service.Refresh)
	if service.Made == nil {
		// Trigger the worker immediately to download artwork when api has no made store.
		nextRefresh = now
	}

	if err := applyTitleDisplay(ctx, tx, resolved.id, displayName, displayYear); err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO title_enrichment
			(item_id, provider, query_fingerprint, provider_id, facts, fetched_at, next_refresh_at,
			 failure_count, retry_at, last_failure,
			 chosen_by_hand, match_revision, local_name, local_year, search_name, clash_info, updated_at)
		VALUES ($1::uuid, 'tmdb', $2, $3, $4::jsonb, $5, $6, 0, NULL, NULL, true, $7, $8, $9, $10, $11::jsonb, $5)
		ON CONFLICT (item_id) DO UPDATE SET
			provider = 'tmdb',
			query_fingerprint = EXCLUDED.query_fingerprint,
			provider_id = EXCLUDED.provider_id,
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
		resolved.id, "manual:"+strconv.FormatInt(chosenID, 10), chosenID, string(encodedFacts), now, nextRefresh,
		nextRevision, localName, localYear, searchName, clashJSON); err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}

	retired, err := syncProviderPicturesInTx(ctx, tx, resolved.id, service.MadeLocation, art, now)
	if err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}
	if isShow {
		retiredStills, err := applyEpisodesInTx(ctx, tx, resolved.id, service.MadeLocation, episodeIDs, fetchedEpisodes, now, nextRefresh)
		if err != nil {
			unlockAssets(ctx, lockConns)
			return TitleMatch{}, err
		}
		retired = append(retired, retiredStills...)
	}

	if err := tx.Commit(ctx); err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}
	unlockAssets(ctx, lockConns)

	// Phase 4: delete retired objects after commit.
	for _, key := range retired {
		deleteRetiredObject(ctx, service.Made, service.Log, key)
	}
	return service.CurrentMatch(ctx, resolved.id)
}

// ResetMatch returns a film or show to automatic matching immediately,
// restoring its file-derived listed name and year and re-evaluating its match
// (using an explicit file/folder ID if present, else name-and-year matching).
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

	restoredName := initial.title.name
	restoredYear := initial.title.year
	if initial.chosenByHand && initial.localName != nil {
		restoredName = *initial.localName
		restoredYear = initial.localYear
	}

	isShow := initial.title.kind == kindShow
	hasProvider := strings.TrimSpace(service.Key) != ""
	var result providerResult
	var art fetchedArtwork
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

		fingerprint = queryFingerprint(initial.title.kind, restoredName, restoredYear, "", nil, nil, nil, initial.title.tmdbID, initial.title.imdbID)
		if isShow {
			result, err = service.client.showFor(workCtx, restoredName, intValue(restoredYear), initial.title.tmdbID, initial.title.imdbID)
		} else {
			result, err = service.client.movieFor(workCtx, restoredName, intValue(restoredYear), initial.title.tmdbID, initial.title.imdbID)
		}
		if err != nil {
			return TitleMatch{}, service.handleProviderError(ctx, workCtx, err)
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
					epFP := queryFingerprint(kindEpisode, "", nil, restoredName, restoredYear, ep.season, ep.episode, initial.title.tmdbID, initial.title.imdbID)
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

	lockConns, err := service.lockAssetsSorted(ctx, assetIDsForUpload(resolved.id, art, fetchedEpisodes))
	if err != nil {
		return TitleMatch{}, err
	}
	if err := service.uploadArtwork(ctx, art, fetchedEpisodes); err != nil {
		unlockAssets(ctx, lockConns)
		service.Log.Warn("could not store automatic match artwork", "item_id", resolved.id, "reason", err.Error())
		return TitleMatch{}, ErrMetadataProviderUnavailable
	}

	tx, err := service.Pool.Begin(ctx)
	if err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('enrichment:' || $1::uuid::text, 0))", resolved.id); err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}
	current, err := readMatchSnapshot(ctx, tx, resolved.id, true)
	if err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}
	if current.matchVersion != expectedMatchVersion {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, ErrMatchChanged
	}

	finalName := current.title.name
	finalYear := current.title.year
	if current.chosenByHand && current.localName != nil {
		finalName = *current.localName
		finalYear = current.localYear
	}
	if err := applyTitleDisplay(ctx, tx, resolved.id, finalName, finalYear); err != nil {
		unlockAssets(ctx, lockConns)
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
				unlockAssets(ctx, lockConns)
				return TitleMatch{}, err
			}
			text := string(encoded)
			factsValue = &text
			if service.Made == nil {
				nextRefresh = now
			}
		} else if result.Reason != "" {
			reason := result.Reason
			lastFailure = &reason
		}
	} else {
		nextRefresh = now
	}

	if _, err := tx.Exec(ctx, `INSERT INTO title_enrichment
			(item_id, provider, query_fingerprint, provider_id, facts, fetched_at, next_refresh_at,
			 failure_count, retry_at, last_failure,
			 chosen_by_hand, match_revision, local_name, local_year, search_name, clash_info, updated_at)
		VALUES ($1::uuid, 'tmdb', $2, $3, $4::jsonb, $5, $6, 0, NULL, $7, false, $8, NULL, NULL, NULL, NULL, $9)
		ON CONFLICT (item_id) DO UPDATE SET
			provider = 'tmdb',
			query_fingerprint = EXCLUDED.query_fingerprint,
			provider_id = EXCLUDED.provider_id,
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
			clash_info = NULL,
			updated_at = EXCLUDED.updated_at`,
		resolved.id, fpValue, providerID, factsValue, fetchedAt, nextRefresh, lastFailure, nextRevision, now); err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}

	retired, err := syncProviderPicturesInTx(ctx, tx, resolved.id, service.MadeLocation, art, now)
	if err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}
	if isShow {
		retiredStills, err := applyEpisodesInTx(ctx, tx, resolved.id, service.MadeLocation, episodeIDs, fetchedEpisodes, now, nextRefresh)
		if err != nil {
			unlockAssets(ctx, lockConns)
			return TitleMatch{}, err
		}
		retired = append(retired, retiredStills...)
	}

	if err := tx.Commit(ctx); err != nil {
		unlockAssets(ctx, lockConns)
		return TitleMatch{}, err
	}
	unlockAssets(ctx, lockConns)

	for _, key := range retired {
		deleteRetiredObject(ctx, service.Made, service.Log, key)
	}
	return service.CurrentMatch(ctx, resolved.id)
}
