package collection

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/store"
)

const (
	defaultMatchMinInterval   = 250 * time.Millisecond
	defaultMatchRequestLimit  = 5 * time.Second
	defaultMatchOverallLimit  = 10 * time.Second
	defaultMatchMaxResults    = 8
	defaultMatchConcurrency   = 4
	defaultMatchPosterConns   = 16
	defaultMatchApplyConns    = 4
	defaultMatchApplyTimeout  = 20 * time.Second
	defaultMatchUploadTimeout = 10 * time.Second
	defaultMatchRefresh       = 7 * 24 * time.Hour
	defaultMatchSyncEpisodes  = 20
	defaultMatchEpisodeBudget = 10 * time.Second
	defaultMatchCooldown      = 30 * time.Second
	defaultMatchPosterTTL     = 24 * time.Hour
	maxMatchPosterTTL         = ProviderPictureDays * 24 * time.Hour
	matchPosterKeyPurpose     = "jellyscale:match-suggestion-poster:v1"
	maxMatchQueryRunes        = 100
	minMatchYear              = 1870
	minTrailingYear           = 1888
	maxMatchYear              = 2100
	tmdbProviderName          = "tmdb"
	tmdbCreditName            = "TMDB"
	maxMatchCandidateDuration = 60 * 1000
)

var (
	// ErrMatchTitleNotFound is an id that names no listed film or show.
	ErrMatchTitleNotFound = errors.New("title not found")
	// ErrInvalidMatchRequest is a malformed suggestion query, year, provider id, or match version.
	ErrInvalidMatchRequest = errors.New("invalid match request")
	// ErrMatchChanged means the title's match state or local metadata changed since matchVersion was read.
	ErrMatchChanged = errors.New("match state changed")
	// ErrMatchNotFound means the provider does not know the requested record id.
	ErrMatchNotFound = errors.New("match record not found")
	// ErrMetadataProviderNotConfigured means no metadata provider credential is configured on the server.
	ErrMetadataProviderNotConfigured = errors.New("metadata provider not configured")
	// ErrMetadataProviderUnavailable means the metadata provider could not be reached, refused the request, rate-limited it, or answered badly.
	ErrMetadataProviderUnavailable = errors.New("metadata provider unavailable")
	// ErrMatchBusy means too many suggestion, apply, or poster requests are already running.
	ErrMatchBusy = errors.New("match service busy")
	// ErrNoMatchPoster means a poster token is invalid, expired, or the provider has no poster for it.
	ErrNoMatchPoster = errors.New("match poster not found")
)

var (
	matchUUIDRe    = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	trailingYearRe = regexp.MustCompile(`^(.*?)\s+(?:\((\d{4})\)|(\d{4}))$`)
)

// MatchService reads a title's stored match state, requests ordered TMDB
// alternatives, serves signed suggestion posters, and applies or resets an
// administrator's chosen match. Zero optional fields use production defaults.
type MatchService struct {
	Pool            *pgxpool.Pool
	Made            store.Store
	MadeLocation    string
	Key             string
	Language        string
	SealKey         []byte
	APIBase         string
	ImageBase       string
	BackdropBase    string
	HTTPClient      *http.Client
	Now             func() time.Time
	MinInterval     time.Duration
	RequestTimeout  time.Duration
	OverallTimeout  time.Duration
	ApplyTimeout    time.Duration
	EpisodeBudget   time.Duration
	MaxSyncEpisodes int
	Refresh         time.Duration
	MaxSuggestions  int
	MaxConcurrent   int
	MaxPosterConns  int
	MaxApplyConns   int
	PosterTokenTTL  time.Duration
	Log             *slog.Logger

	prepareOnce    sync.Once
	client         *tmdbClient
	posterKey      []byte
	suggestionGate chan struct{}
	posterGate     chan struct{}
	applyGate      chan struct{}
}

// TitleMatch is the stored match state of a film or show alongside local file
// clues that help an administrator tell whether the match is right.
type TitleMatch struct {
	TitleID      string
	Kind         string
	Name         string
	Year         *int
	FileName     *string
	FolderName   *string
	FileCount    *int
	RuntimeMs    *int64
	ProviderName string
	ChosenByHand bool
	MatchVersion string
	FileID       *FileID
	Current      *CurrentMatch
}

// CurrentMatch is the title's stored external match, if any.
type CurrentMatch struct {
	ProviderID   string
	Facts        Facts
	PosterDigest string
}

// MatchSuggestions is an ordered list of provider candidates for a title.
type MatchSuggestions struct {
	TitleID      string
	Kind         string
	ProviderName string
	Query        string
	Year         *int
	Suggestions  []MatchSuggestion
}

// MatchSuggestion is one candidate film or show returned by the provider.
type MatchSuggestion struct {
	ID            string
	PosterToken   string
	Title         string
	OriginalTitle *string
	Year          *int
	Director      *string
	Creator       *string
	Cast          []string
	RuntimeMs     *int64
	Description   *string
	SeasonCount   *int
	EpisodeCount  *int
}

func (service *MatchService) prepare() {
	service.prepareOnce.Do(func() {
		if service.Log == nil {
			service.Log = slog.Default()
		}
		if service.APIBase == "" {
			service.APIBase = defaultAPIBase
		}
		if service.ImageBase == "" {
			service.ImageBase = defaultImageBase
		}
		if service.BackdropBase == "" {
			service.BackdropBase = defaultBackdropBase
		}
		if service.Now == nil {
			service.Now = time.Now
		}
		if service.MinInterval <= 0 {
			service.MinInterval = defaultMatchMinInterval
		}
		if service.RequestTimeout <= 0 {
			service.RequestTimeout = defaultMatchRequestLimit
		}
		if service.OverallTimeout <= 0 {
			service.OverallTimeout = defaultMatchOverallLimit
		}
		if service.ApplyTimeout <= 0 {
			service.ApplyTimeout = defaultMatchApplyTimeout
		}
		if service.EpisodeBudget <= 0 {
			service.EpisodeBudget = defaultMatchEpisodeBudget
		}
		if service.MaxSyncEpisodes <= 0 {
			service.MaxSyncEpisodes = defaultMatchSyncEpisodes
		}
		if service.Refresh <= 0 {
			service.Refresh = defaultMatchRefresh
		}
		if service.MaxSuggestions <= 0 {
			service.MaxSuggestions = defaultMatchMaxResults
		}
		if service.MaxConcurrent <= 0 {
			service.MaxConcurrent = defaultMatchConcurrency
		}
		if service.MaxPosterConns <= 0 {
			service.MaxPosterConns = defaultMatchPosterConns
		}
		if service.MaxApplyConns <= 0 {
			service.MaxApplyConns = defaultMatchApplyConns
		}
		if service.PosterTokenTTL <= 0 {
			service.PosterTokenTTL = defaultMatchPosterTTL
		}
		if service.PosterTokenTTL > maxMatchPosterTTL {
			service.PosterTokenTTL = maxMatchPosterTTL
		}
		if len(service.SealKey) > 0 {
			mac := hmac.New(sha256.New, service.SealKey)
			_, _ = mac.Write([]byte(matchPosterKeyPurpose))
			service.posterKey = mac.Sum(nil)
		}
		httpClient := &http.Client{}
		if service.HTTPClient != nil {
			copied := *service.HTTPClient
			httpClient = &copied
		}
		// Never follow redirects from upstream API or image hosts.
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		language := strings.TrimSpace(service.Language)
		if language == "" {
			language = defaultMetadataLanguage
		}
		service.client = &tmdbClient{
			key:          strings.TrimSpace(service.Key),
			language:     language,
			apiBase:      service.APIBase,
			imageBase:    service.ImageBase,
			backdropBase: service.BackdropBase,
			http:         httpClient,
			minInterval:  service.MinInterval,
			timeout:      service.RequestTimeout,
			now:          service.Now,
		}
		if service.Pool != nil {
			service.client.sharedReserve = func(ctx context.Context) error {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return reserveProviderSlot(ctx, service.Pool, service.Now(), service.MinInterval, service.RequestTimeout)
			}
		}
		service.suggestionGate = make(chan struct{}, service.MaxConcurrent)
		service.posterGate = make(chan struct{}, service.MaxPosterConns)
		service.applyGate = make(chan struct{}, service.MaxApplyConns)
	})
}

func (service *MatchService) effectiveLanguage() string {
	if lang := strings.TrimSpace(service.Language); lang != "" {
		return lang
	}
	return defaultMetadataLanguage
}

func providerDisplayName(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", tmdbProviderName:
		return tmdbCreditName
	default:
		return provider
	}
}

type matchTitleRow struct {
	id, kind, name string
	year           *int
	tmdbID, imdbID string
	poster         PictureFile
	chosenByHand   bool
	localName      *string
	localYear      *int
}

const matchTitleSQL = `WITH RECURSIVE joined AS (
		SELECT id, merged_into FROM items WHERE id = $1::uuid
		UNION
		SELECT i.id, i.merged_into FROM items i JOIN joined j ON i.id = j.merged_into
	)
	SELECT t.id::text, t.kind, t.name, t.year,
		COALESCE(t.tmdb_id, ''), COALESCE(t.imdb_id, ''),
		COALESCE(t.picture_location, ''), COALESCE(t.picture_key, ''), COALESCE(t.picture_version, ''),
		COALESCE(e.chosen_by_hand, false), e.local_name, e.local_year
	FROM joined j JOIN items t ON t.id = j.id
	LEFT JOIN title_enrichment e ON e.item_id = t.id
	WHERE j.merged_into IS NULL AND t.hidden_since IS NULL AND t.kind IN ('film', 'show')`

func readMatchTitle(ctx context.Context, pool *pgxpool.Pool, titleID string) (matchTitleRow, error) {
	if !matchUUIDRe.MatchString(titleID) {
		return matchTitleRow{}, ErrMatchTitleNotFound
	}
	var found matchTitleRow
	err := pool.QueryRow(ctx, matchTitleSQL, titleID).Scan(
		&found.id, &found.kind, &found.name, &found.year,
		&found.tmdbID, &found.imdbID,
		&found.poster.Location, &found.poster.Key, &found.poster.Version,
		&found.chosenByHand, &found.localName, &found.localYear,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return matchTitleRow{}, ErrMatchTitleNotFound
	}
	return found, err
}

// CurrentMatch reads a film's or show's stored match, primary file and folder
// clues, and running time. It never contacts the metadata provider.
func (service *MatchService) CurrentMatch(ctx context.Context, titleID string) (TitleMatch, error) {
	service.prepare()
	title, err := readMatchTitle(ctx, service.Pool, titleID)
	if err != nil {
		return TitleMatch{}, err
	}
	result := TitleMatch{
		TitleID:      title.id,
		Kind:         title.kind,
		Name:         title.name,
		Year:         title.year,
		ProviderName: tmdbCreditName,
		ChosenByHand: false,
	}

	if title.kind == kindFilm {
		var storeKey string
		var lengthMs *int64
		var discFolder bool
		var fileCount int
		// Read file name, folder name, running time, and copy count from one
		// coherent selection so runtimeMs always describes the named file.
		err := service.Pool.QueryRow(ctx, `SELECT m.store_key,
				CASE WHEN r.state = 'read' THEN r.length_ms ELSE NULL END,
				COALESCE(r.state = 'unsupported' AND lower(m.store_key) NOT LIKE '%.iso', false),
				count(*) OVER ()
			FROM media_sources m
			LEFT JOIN readings r ON r.id = m.reading_id
				AND m.checked_token = m.object_etag
				AND CASE WHEN r.content_identity <> '' THEN m.content_identity = r.content_identity
					ELSE r.media_source_id = m.id AND r.token = m.object_etag END
			WHERE m.item_id = $1::uuid AND m.state IN ('present', 'held')
			ORDER BY (m.state = 'present') DESC, m.added_at, m.id
			LIMIT 1`, title.id).Scan(&storeKey, &lengthMs, &discFolder, &fileCount)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return TitleMatch{}, err
		}
		if err == nil {
			result.FileName, result.FolderName = splitFilmFileAndFolder(storeKey, discFolder)
			result.RuntimeMs = lengthMs
			result.FileCount = &fileCount
		} else {
			zero := 0
			result.FileCount = &zero
		}
	} else {
		var storeKey string
		err := service.Pool.QueryRow(ctx, `SELECT m.store_key
			FROM items s
			JOIN items e ON e.parent_id = s.id AND e.kind = 'episode' AND e.hidden_since IS NULL AND e.merged_into IS NULL
			JOIN media_sources m ON m.item_id = e.id AND m.state IN ('present', 'held')
			WHERE s.parent_id = $1::uuid AND s.kind = 'season' AND s.hidden_since IS NULL AND s.merged_into IS NULL
			ORDER BY (m.state = 'present') DESC, m.added_at, m.id LIMIT 1`, title.id).Scan(&storeKey)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return TitleMatch{}, err
		}
		if err == nil {
			result.FolderName = showFolderFromKey(storeKey)
		}
	}

	var provider string
	var providerID, chosenProviderID *int64
	var factsText, fileIDText *string
	var chosenByHand bool
	var matchRevision int64
	err = service.Pool.QueryRow(ctx, `SELECT provider, provider_id, chosen_provider_id, facts::text, chosen_by_hand, match_revision, clash_info::text
		FROM title_enrichment WHERE item_id = $1::uuid`, title.id).Scan(
		&provider, &providerID, &chosenProviderID, &factsText, &chosenByHand, &matchRevision, &fileIDText)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return TitleMatch{}, err
	}
	hasRow := err == nil
	if hasRow && provider != "" {
		result.ProviderName = providerDisplayName(provider)
	}
	if hasRow {
		result.ChosenByHand = chosenByHand
	}
	effectiveID := providerID
	if chosenByHand && chosenProviderID != nil && *chosenProviderID > 0 {
		effectiveID = chosenProviderID
	}
	result.MatchVersion = computeMatchVersion(title.id, title.kind, title.name, title.year, title.tmdbID, title.imdbID, provider, effectiveID, chosenByHand, matchRevision)
	var currentFacts Facts
	if hasRow && factsText != nil && *factsText != "null" {
		if unmarshalErr := json.Unmarshal([]byte(*factsText), &currentFacts); unmarshalErr != nil {
			service.Log.Warn("a title's stored enrichment facts do not decode", "error", unmarshalErr)
			currentFacts = Facts{}
		}
	}
	result.FileID = fileIDForResponse(chosenByHand, effectiveID, title.tmdbID, title.imdbID, unmarshalFileID(fileIDText), currentFacts)
	if hasRow && providerID != nil && *providerID > 0 {
		current := &CurrentMatch{ProviderID: strconv.FormatInt(*providerID, 10), Facts: currentFacts}
		poster := title.poster
		if chosenByHand {
			poster = PictureFile{}
		}
		if chosenByHand || poster.Key == "" {
			var location, key, version string
			picErr := service.Pool.QueryRow(ctx, `SELECT location, key, sha256
				FROM title_provider_pictures
				WHERE item_id = $1::uuid AND kind = 'poster' AND fetched_at > now() - make_interval(days => $2::int)`,
				title.id, ProviderPictureDays).Scan(&location, &key, &version)
			if picErr == nil {
				poster = PictureFile{Location: location, Key: key, Version: version, Immutable: true}
			} else if !errors.Is(picErr, pgx.ErrNoRows) {
				return TitleMatch{}, picErr
			}
		}
		current.PosterDigest = poster.Digest()
		result.Current = current
	}
	return result, nil
}

func splitFilmFileAndFolder(storeKey string, discFolder bool) (*string, *string) {
	cleaned := path.Clean(strings.TrimPrefix(strings.ReplaceAll(storeKey, "\\", "/"), "/"))
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return nil, nil
	}
	if discFolder || !isVideo(cleaned) {
		folder := path.Base(cleaned)
		return nil, &folder
	}
	file := path.Base(cleaned)
	dir := path.Dir(cleaned)
	var folder *string
	if dir != "." && dir != "/" && dir != "" {
		name := path.Base(dir)
		folder = &name
	}
	return &file, folder
}

func showFolderFromKey(storeKey string) *string {
	cleaned := path.Clean(strings.TrimPrefix(strings.ReplaceAll(storeKey, "\\", "/"), "/"))
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return nil
	}
	dir := path.Dir(cleaned)
	if dir == "." || dir == "/" || dir == "" {
		return nil
	}
	name := path.Base(dir)
	_, inSeason := seasonOfFolder(strings.TrimSpace(name))
	if inSeason || strings.EqualFold(strings.TrimSpace(name), "extras") {
		parent := path.Dir(dir)
		if parent != "." && parent != "/" && parent != "" {
			name = path.Base(parent)
		}
	}
	return &name
}

// splitTrailingYear detects a trailing 4-digit year (e.g. "Harbour Mist 1984" or
// "Harbour Mist (1984)") in a user-supplied query without dropping queries that
// are themselves only a year or whose title legitimately ends with a number.
func splitTrailingYear(query string) (stripped string, year int, ok bool) {
	matches := trailingYearRe.FindStringSubmatch(strings.TrimSpace(query))
	if matches == nil {
		return "", 0, false
	}
	stripped = strings.TrimSpace(matches[1])
	if stripped == "" {
		return "", 0, false
	}
	digits := matches[2]
	if digits == "" {
		digits = matches[3]
	}
	parsed, err := strconv.Atoi(digits)
	if err != nil || parsed < minTrailingYear || parsed > maxMatchYear {
		return "", 0, false
	}
	return stripped, parsed, true
}

// ValidateMatchQuery checks an optional user-supplied search query and year.
func ValidateMatchQuery(query string, queryProvided bool, year int, yearProvided bool) (string, error) {
	if yearProvided && (year < minMatchYear || year > maxMatchYear) {
		return "", ErrInvalidMatchRequest
	}
	if !queryProvided {
		return "", nil
	}
	if !utf8.ValidString(query) {
		return "", ErrInvalidMatchRequest
	}
	if strings.IndexFunc(query, unicode.IsControl) >= 0 {
		return "", ErrInvalidMatchRequest
	}
	trimmed := strings.TrimSpace(query)
	count := utf8.RuneCountInString(trimmed)
	if count < 1 || count > maxMatchQueryRunes {
		return "", ErrInvalidMatchRequest
	}
	return trimmed, nil
}

// Suggestions fetches ordered candidate matches from TMDB without writing to
// the database. A year is treated as a ranking hint rather than a hard filter
// so a wrongly named year still finds the right film or show. Once search
// succeeds, detail failures degrade gracefully rather than discarding results.
func (service *MatchService) Suggestions(ctx context.Context, titleID, rawQuery string, queryProvided bool, year int, yearProvided bool) (MatchSuggestions, error) {
	service.prepare()
	trimmedQuery, err := ValidateMatchQuery(rawQuery, queryProvided, year, yearProvided)
	if err != nil {
		return MatchSuggestions{}, err
	}
	title, err := readMatchTitle(ctx, service.Pool, titleID)
	if err != nil {
		return MatchSuggestions{}, err
	}
	if strings.TrimSpace(service.Key) == "" {
		return MatchSuggestions{}, ErrMetadataProviderNotConfigured
	}
	release, ok := tryTake(service.suggestionGate)
	if !ok {
		return MatchSuggestions{}, ErrMatchBusy
	}
	defer release()

	workCtx, cancel := context.WithTimeout(ctx, service.OverallTimeout)
	defer cancel()

	now := service.Now()
	if until, _, err := readProviderCooldown(workCtx, service.Pool); err != nil {
		return MatchSuggestions{}, err
	} else if until.After(now) {
		return MatchSuggestions{}, ErrMetadataProviderUnavailable
	}

	searchQuery := title.name
	searchYear := title.year
	if title.chosenByHand && title.localName != nil && strings.TrimSpace(*title.localName) != "" {
		searchQuery = *title.localName
		searchYear = title.localYear
	}
	strippedQuery := ""
	trailingYear := 0
	hasTrailing := false
	hintYear := 0

	if queryProvided {
		searchQuery = trimmedQuery
		if yearProvided {
			hintYear = year
		} else if stripped, ty, ok := splitTrailingYear(trimmedQuery); ok {
			strippedQuery, trailingYear, hasTrailing = stripped, ty, true
			hintYear = ty
		}
	} else if yearProvided {
		hintYear = year
	} else if searchYear != nil && *searchYear >= minMatchYear && *searchYear <= maxMatchYear {
		hintYear = *searchYear
	}

	var hintYearPtr *int
	if hintYear > 0 {
		copied := hintYear
		hintYearPtr = &copied
	}
	answer := MatchSuggestions{
		TitleID:      title.id,
		Kind:         title.kind,
		ProviderName: tmdbCreditName,
		Query:        searchQuery,
		Year:         hintYearPtr,
		Suggestions:  []MatchSuggestion{},
	}
	if strings.TrimSpace(searchQuery) == "" {
		return answer, nil
	}

	isShow := title.kind == kindShow
	candidates, stopped, err := service.searchCandidates(ctx, workCtx, searchQuery, strippedQuery, trailingYear, hasTrailing, hintYear, isShow)
	if err != nil {
		return MatchSuggestions{}, service.handleProviderError(ctx, workCtx, err)
	}
	ranked := rankMatchCandidates(candidates, searchQuery, strippedQuery, trailingYear, hasTrailing, hintYear, isShow)
	if len(ranked) > service.MaxSuggestions {
		ranked = ranked[:service.MaxSuggestions]
	}
	if stopped {
		for _, candidate := range ranked {
			answer.Suggestions = append(answer.Suggestions, service.suggestionFromSearch(candidate, isShow))
		}
		return answer, nil
	}

	// Upgrade each ranked candidate with detail fields best-effort so slow or
	// failing detail requests degrade gracefully instead of discarding results.
	for i, candidate := range ranked {
		suggestion, found, err := service.fetchSuggestionDetails(workCtx, candidate, isShow)
		if err != nil {
			if ctx.Err() != nil {
				return MatchSuggestions{}, ctx.Err()
			}
			if isRealRateLimit(err) {
				service.recordRateLimit(ctx, err)
			}
			service.Log.Warn("match suggestion detail fetch stopped; returning remaining search results", "reason", err.Error())
			for _, rest := range ranked[i:] {
				answer.Suggestions = append(answer.Suggestions, service.suggestionFromSearch(rest, isShow))
			}
			return answer, nil
		}
		if found {
			answer.Suggestions = append(answer.Suggestions, suggestion)
		}
	}
	return answer, nil
}

func (service *MatchService) suggestionFromSearch(candidate searchResult, isShow bool) MatchSuggestion {
	title, original, date := resultFields(candidate, isShow)
	return MatchSuggestion{
		ID:            strconv.FormatInt(candidate.ID, 10),
		PosterToken:   service.signPosterToken(candidate.PosterPath),
		Title:         title,
		OriginalTitle: boundedText(original, maxNameBytes),
		Year:          yearPtr(releaseYear(date)),
		Description:   textPointer(candidate.Overview),
	}
}

func isRealRateLimit(err error) bool {
	var failed *providerError
	return errors.As(err, &failed) && failed.reason == failureRateLimited && !failed.local
}

func (service *MatchService) searchCandidates(callerCtx, ctx context.Context, query, strippedQuery string, trailingYear int, hasTrailing bool, hintYear int, isShow bool) ([]searchResult, bool, error) {
	endpoint := "/3/search/movie"
	yearParam := "primary_release_year"
	if isShow {
		endpoint = "/3/search/tv"
		yearParam = "first_air_date_year"
	}

	// Always search the full query without a year filter first so titles ending
	// in numbers (like a sequel year) and wrongly named files both match.
	var first searchAnswer
	if err := service.client.getJSON(ctx, endpoint, url.Values{"query": {query}}, &first); err != nil {
		return nil, false, err
	}
	results := mergeSearchResults(nil, first.Results)

	// If q carried a trailing year (e.g. "Harbour Mist 1984"), also search the
	// stripped title so films whose title does not contain the year are found too.
	if hasTrailing {
		var strippedAnswer searchAnswer
		if err := service.client.getJSON(ctx, endpoint, url.Values{"query": {strippedQuery}}, &strippedAnswer); err != nil {
			if callerCtx.Err() != nil {
				return nil, false, callerCtx.Err()
			}
			if isRealRateLimit(err) {
				service.recordRateLimit(callerCtx, err)
				if len(results) > 0 {
					return results, true, nil
				}
				return nil, false, err
			}
			if len(results) > 0 {
				service.Log.Warn("stripped-year match search failed; using full-query results", "reason", err.Error())
				return results, true, nil
			}
			service.Log.Warn("stripped-year match search failed; using full-query results", "reason", err.Error())
		} else {
			results = mergeSearchResults(results, strippedAnswer.Results)
		}
	}

	matchQuery := query
	matchYear := hintYear
	if hasTrailing {
		matchQuery = strippedQuery
		matchYear = trailingYear
	}
	if matchYear == 0 || hasExactTitleAndYear(results, matchQuery, matchYear, isShow) {
		return results, false, nil
	}

	// Supplement with a year-scoped search when the title-only page did not already contain an exact hit.
	withYear := url.Values{"query": {matchQuery}}
	withYear.Set(yearParam, strconv.Itoa(matchYear))
	var yearAnswer searchAnswer
	if err := service.client.getJSON(ctx, endpoint, withYear, &yearAnswer); err != nil {
		if callerCtx.Err() != nil {
			return nil, false, callerCtx.Err()
		}
		if isRealRateLimit(err) {
			service.recordRateLimit(callerCtx, err)
			if len(results) > 0 {
				return results, true, nil
			}
			return nil, false, err
		}
		service.Log.Warn("year-scoped match search failed; using title-only results", "reason", err.Error())
		return results, len(results) > 0, nil
	}
	return mergeSearchResults(results, yearAnswer.Results), false, nil
}

func mergeSearchResults(existing, additions []searchResult) []searchResult {
	seen := make(map[int64]bool, len(existing)+len(additions))
	out := make([]searchResult, 0, len(existing)+len(additions))
	for _, item := range existing {
		if item.ID > 0 && !seen[item.ID] {
			seen[item.ID] = true
			out = append(out, item)
		}
	}
	for _, item := range additions {
		if item.ID > 0 && !seen[item.ID] {
			seen[item.ID] = true
			out = append(out, item)
		}
	}
	return out
}

func resultFields(item searchResult, isShow bool) (title, originalTitle, date string) {
	if isShow {
		return strings.TrimSpace(item.Name), strings.TrimSpace(item.OriginalName), item.FirstAirDate
	}
	return strings.TrimSpace(item.Title), strings.TrimSpace(item.OriginalTitle), item.ReleaseDate
}

func hasExactTitleAndYear(results []searchResult, query string, year int, isShow bool) bool {
	trimmed := strings.TrimSpace(query)
	normalized := normalizeTitle(trimmed)
	for _, item := range results {
		title, original, date := resultFields(item, isShow)
		if releaseYear(date) != year {
			continue
		}
		if strings.EqualFold(title, trimmed) || strings.EqualFold(original, trimmed) {
			return true
		}
		if normalized != "" && (strings.EqualFold(normalizeTitle(title), normalized) || strings.EqualFold(normalizeTitle(original), normalized)) {
			return true
		}
	}
	return false
}

func queryWords(query string) []string {
	normalized := strings.ToLower(normalizeTitle(query))
	if normalized == "" {
		return nil
	}
	return strings.Fields(normalized)
}

func containsAllWords(candidate string, words []string) bool {
	if len(words) == 0 {
		return false
	}
	normalized := strings.ToLower(normalizeTitle(candidate))
	if normalized == "" {
		return false
	}
	have := make(map[string]bool)
	for _, word := range strings.Fields(normalized) {
		have[word] = true
	}
	for _, word := range words {
		if !have[word] {
			return false
		}
	}
	return true
}

func scoreMatchCandidate(item searchResult, query string, hintYear int, isShow bool) int {
	trimmed := strings.TrimSpace(query)
	normalizedQuery := normalizeTitle(trimmed)
	words := queryWords(trimmed)
	title, original, date := resultFields(item, isShow)
	score := 0
	switch {
	case trimmed != "" && strings.EqualFold(title, trimmed):
		score += 400
	case trimmed != "" && strings.EqualFold(original, trimmed):
		score += 380
	case normalizedQuery != "" && strings.EqualFold(normalizeTitle(title), normalizedQuery):
		score += 300
	case normalizedQuery != "" && strings.EqualFold(normalizeTitle(original), normalizedQuery):
		score += 280
	case containsAllWords(title, words) || containsAllWords(original, words):
		score += 150
	}
	if hintYear > 0 {
		if y := releaseYear(date); y > 0 {
			diff := y - hintYear
			if diff < 0 {
				diff = -diff
			}
			switch {
			case diff == 0:
				score += 200
			case diff == 1:
				score += 100
			case diff == 2:
				score += 40
			}
		}
	}
	return score
}

func rankMatchCandidates(results []searchResult, query, strippedQuery string, trailingYear int, hasTrailing bool, hintYear int, isShow bool) []searchResult {
	type scored struct {
		item  searchResult
		score int
		index int
	}
	items := make([]scored, len(results))
	for i, item := range results {
		score := scoreMatchCandidate(item, query, hintYear, isShow)
		if hasTrailing {
			alt := scoreMatchCandidate(item, strippedQuery, trailingYear, isShow)
			// When a query literally matches a title ending in a year, keep an
			// unrelated stripped-title match without a nearby year below it.
			_, _, date := resultFields(item, isShow)
			y := releaseYear(date)
			if alt > 0 && (y == 0 || absInt(y-trailingYear) > 2) {
				alt -= 50
			}
			if alt > score {
				score = alt
			}
		}
		items[i] = scored{item: item, score: score, index: i}
	}
	slices.SortStableFunc(items, func(a, b scored) int {
		if a.score != b.score {
			if a.score > b.score {
				return -1
			}
			return 1
		}
		if a.item.Popularity != b.item.Popularity {
			if a.item.Popularity > b.item.Popularity {
				return -1
			}
			return 1
		}
		if a.index < b.index {
			return -1
		}
		if a.index > b.index {
			return 1
		}
		return 0
	})
	out := make([]searchResult, len(items))
	for i, s := range items {
		out[i] = s.item
	}
	return out
}

func (service *MatchService) fetchSuggestionDetails(ctx context.Context, candidate searchResult, isShow bool) (MatchSuggestion, bool, error) {
	if isShow {
		var details showDetails
		err := service.client.getJSON(ctx, "/3/tv/"+strconv.FormatInt(candidate.ID, 10), url.Values{"append_to_response": {"aggregate_credits"}}, &details)
		if isNotFound(err) {
			return MatchSuggestion{}, false, nil
		}
		if err != nil {
			return MatchSuggestion{}, false, err
		}
		id := candidate.ID
		if details.ID > 0 {
			id = details.ID
		}
		title := strings.TrimSpace(details.Name)
		if title == "" {
			title = strings.TrimSpace(candidate.Name)
		}
		original := strings.TrimSpace(details.OriginalName)
		if original == "" {
			original = strings.TrimSpace(candidate.OriginalName)
		}
		date := details.FirstAirDate
		if date == "" {
			date = candidate.FirstAirDate
		}
		posterPath := details.PosterPath
		if posterPath == "" {
			posterPath = candidate.PosterPath
		}
		overview := details.Overview
		if overview == "" {
			overview = candidate.Overview
		}
		var runtimeMs *int64
		for _, minutes := range details.EpisodeRunTime {
			if minutes > 0 {
				ms := int64(minutes) * maxMatchCandidateDuration
				runtimeMs = &ms
				break
			}
		}
		seasons := max(0, details.NumberOfSeasons)
		episodes := max(0, details.NumberOfEpisodes)
		return MatchSuggestion{
			ID:            strconv.FormatInt(id, 10),
			PosterToken:   service.signPosterToken(posterPath),
			Title:         title,
			OriginalTitle: boundedText(original, maxNameBytes),
			Year:          yearPtr(releaseYear(date)),
			Creator:       creatorOf(details.CreatedBy),
			Cast:          namesOfCast(details.AggregateCredits.Cast, maxCastCount),
			RuntimeMs:     runtimeMs,
			Description:   textPointer(overview),
			SeasonCount:   &seasons,
			EpisodeCount:  &episodes,
		}, true, nil
	}

	var details movieDetails
	err := service.client.getJSON(ctx, "/3/movie/"+strconv.FormatInt(candidate.ID, 10), url.Values{"append_to_response": {"credits"}}, &details)
	if isNotFound(err) {
		return MatchSuggestion{}, false, nil
	}
	if err != nil {
		return MatchSuggestion{}, false, err
	}
	id := candidate.ID
	if details.ID > 0 {
		id = details.ID
	}
	title := strings.TrimSpace(details.Title)
	if title == "" {
		title = strings.TrimSpace(candidate.Title)
	}
	original := strings.TrimSpace(details.OriginalTitle)
	if original == "" {
		original = strings.TrimSpace(candidate.OriginalTitle)
	}
	date := details.ReleaseDate
	if date == "" {
		date = candidate.ReleaseDate
	}
	posterPath := details.PosterPath
	if posterPath == "" {
		posterPath = candidate.PosterPath
	}
	overview := details.Overview
	if overview == "" {
		overview = candidate.Overview
	}
	var runtimeMs *int64
	if details.Runtime > 0 {
		ms := int64(details.Runtime) * maxMatchCandidateDuration
		runtimeMs = &ms
	}
	return MatchSuggestion{
		ID:            strconv.FormatInt(id, 10),
		PosterToken:   service.signPosterToken(posterPath),
		Title:         title,
		OriginalTitle: boundedText(original, maxNameBytes),
		Year:          yearPtr(releaseYear(date)),
		Director:      directorOf(details.Credits.Crew),
		Cast:          namesOfCast(details.Credits.Cast, maxCastCount),
		RuntimeMs:     runtimeMs,
		Description:   textPointer(overview),
	}, true, nil
}

func yearPtr(year int) *int {
	if year <= 0 {
		return nil
	}
	return &year
}

// recordRateLimit writes the shared provider cooldown only when the provider
// itself returned HTTP 429; API-side faults, key rejections, cancellations, and
// local queue backlogs never pause the worker or other replicas.
func (service *MatchService) recordRateLimit(ctx context.Context, err error) {
	if service.Pool == nil {
		return
	}
	var failed *providerError
	if !errors.As(err, &failed) || failed.reason != failureRateLimited || failed.local {
		return
	}
	delay := defaultMatchCooldown
	if failed.hasRetryAfter && failed.retryAfter > 0 {
		delay = failed.retryAfter
	}
	now := service.Now()
	saveCtx := context.WithoutCancel(ctx)
	saveCtx, cancel := context.WithTimeout(saveCtx, 2*time.Second)
	defer cancel()
	if saveErr := writeProviderCooldown(saveCtx, service.Pool, failed.reason, now.Add(delay), now); saveErr != nil {
		service.Log.Warn("metadata provider cooldown could not be saved", "reason", "database-unavailable")
	}
}

func (service *MatchService) handleProviderError(callerCtx, workCtx context.Context, err error) error {
	if callerCtx.Err() != nil {
		return callerCtx.Err()
	}
	if isRealRateLimit(err) {
		service.recordRateLimit(callerCtx, err)
	}
	var failed *providerError
	if errors.As(err, &failed) {
		service.Log.Warn("metadata match suggestions unavailable", "reason", failed.reason)
		return ErrMetadataProviderUnavailable
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(workCtx.Err(), context.DeadlineExceeded) {
		service.Log.Warn("metadata match suggestions unavailable", "reason", failureTimeout)
		return ErrMetadataProviderUnavailable
	}
	return err
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func tryTake(gate chan struct{}) (func(), bool) {
	select {
	case gate <- struct{}{}:
		return func() { <-gate }, true
	default:
		return nil, false
	}
}
