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
)

const (
	defaultMatchMinInterval   = 250 * time.Millisecond
	defaultMatchRequestLimit  = 5 * time.Second
	defaultMatchOverallLimit  = 10 * time.Second
	defaultMatchMaxResults    = 8
	defaultMatchConcurrency   = 4
	defaultMatchPosterConns   = 16
	defaultMatchCooldown      = 30 * time.Second
	defaultMatchPosterTTL     = 24 * time.Hour
	maxMatchPosterTTL         = ProviderPictureDays * 24 * time.Hour
	matchPosterKeyPurpose     = "jellyscale:match-suggestion-poster:v1"
	maxMatchQueryRunes        = 100
	minMatchYear              = 1870
	maxMatchYear              = 2100
	tmdbProviderName          = "tmdb"
	tmdbCreditName            = "TMDB"
	maxMatchCandidateDuration = 60 * 1000
)

var (
	// ErrMatchTitleNotFound is an id that names no listed film or show.
	ErrMatchTitleNotFound = errors.New("title not found")
	// ErrInvalidMatchRequest is a malformed suggestion query or year.
	ErrInvalidMatchRequest = errors.New("invalid match request")
	// ErrMetadataProviderNotConfigured means no metadata provider credential is configured on the server.
	ErrMetadataProviderNotConfigured = errors.New("metadata provider not configured")
	// ErrMetadataProviderUnavailable means the metadata provider could not be reached, refused the request, rate-limited it, or answered badly.
	ErrMetadataProviderUnavailable = errors.New("metadata provider unavailable")
	// ErrMatchBusy means too many suggestion or poster requests are already running.
	ErrMatchBusy = errors.New("match service busy")
	// ErrNoMatchPoster means a poster token is invalid, expired, or the provider has no poster for it.
	ErrNoMatchPoster = errors.New("match poster not found")
)

var (
	matchUUIDRe     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	showSubfolderRe = regexp.MustCompile(`(?i)^(season|series|specials|extras)(\s*[-_.]?\s*\d+)?$`)
)

// MatchService reads a title's stored match state, requests ordered TMDB
// alternatives without modifying stored titles, and serves signed suggestion
// posters. Zero optional fields use production defaults.
type MatchService struct {
	Pool           *pgxpool.Pool
	Key            string
	SealKey        []byte
	APIBase        string
	ImageBase      string
	HTTPClient     *http.Client
	Now            func() time.Time
	MinInterval    time.Duration
	RequestTimeout time.Duration
	OverallTimeout time.Duration
	MaxSuggestions int
	MaxConcurrent  int
	MaxPosterConns int
	PosterTokenTTL time.Duration
	Log            *slog.Logger

	prepareOnce    sync.Once
	client         *tmdbClient
	posterKey      []byte
	suggestionGate chan struct{}
	posterGate     chan struct{}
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
	RuntimeMs    *int64
	ProviderName string
	ChosenByHand bool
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
		if service.MaxSuggestions <= 0 {
			service.MaxSuggestions = defaultMatchMaxResults
		}
		if service.MaxConcurrent <= 0 {
			service.MaxConcurrent = defaultMatchConcurrency
		}
		if service.MaxPosterConns <= 0 {
			service.MaxPosterConns = defaultMatchPosterConns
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
		service.client = &tmdbClient{
			key:          strings.TrimSpace(service.Key),
			apiBase:      service.APIBase,
			imageBase:    service.ImageBase,
			backdropBase: defaultBackdropBase,
			http:         httpClient,
			minInterval:  service.MinInterval,
			timeout:      service.RequestTimeout,
			now:          service.Now,
		}
		if service.Pool != nil {
			service.client.sharedReserve = func(ctx context.Context) error {
				return reserveProviderSlot(ctx, service.Pool, service.Now(), service.MinInterval, service.RequestTimeout)
			}
		}
		service.suggestionGate = make(chan struct{}, service.MaxConcurrent)
		service.posterGate = make(chan struct{}, service.MaxPosterConns)
	})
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
	poster         PictureFile
}

const matchTitleSQL = `WITH RECURSIVE joined AS (
		SELECT id, merged_into FROM items WHERE id = $1::uuid
		UNION
		SELECT i.id, i.merged_into FROM items i JOIN joined j ON i.id = j.merged_into
	)
	SELECT t.id::text, t.kind, t.name, t.year,
		COALESCE(t.picture_location, ''), COALESCE(t.picture_key, ''), COALESCE(t.picture_version, '')
	FROM joined j JOIN items t ON t.id = j.id
	WHERE j.merged_into IS NULL AND t.hidden_since IS NULL AND t.kind IN ('film', 'show')`

func readMatchTitle(ctx context.Context, pool *pgxpool.Pool, titleID string) (matchTitleRow, error) {
	if !matchUUIDRe.MatchString(titleID) {
		return matchTitleRow{}, ErrMatchTitleNotFound
	}
	var found matchTitleRow
	err := pool.QueryRow(ctx, matchTitleSQL, titleID).Scan(
		&found.id, &found.kind, &found.name, &found.year,
		&found.poster.Location, &found.poster.Key, &found.poster.Version,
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
		err := service.Pool.QueryRow(ctx, `SELECT store_key FROM media_sources
			WHERE item_id = $1::uuid AND state IN ('present', 'held')
			ORDER BY (state = 'present') DESC, added_at, id LIMIT 1`, title.id).Scan(&storeKey)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return TitleMatch{}, err
		}
		if err == nil {
			result.FileName, result.FolderName = splitFilmFileAndFolder(storeKey)
		}
		var lengthMs *int64
		err = service.Pool.QueryRow(ctx, `SELECT length_ms FROM checked_sources
			WHERE item_id = $1::uuid AND state IN ('present', 'held') AND reading_state = 'read'
			ORDER BY added_at, id LIMIT 1`, title.id).Scan(&lengthMs)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return TitleMatch{}, err
		}
		result.RuntimeMs = lengthMs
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
	var providerID *int64
	var factsText *string
	err = service.Pool.QueryRow(ctx, `SELECT provider, provider_id, facts::text
		FROM title_enrichment WHERE item_id = $1::uuid`, title.id).Scan(&provider, &providerID, &factsText)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return TitleMatch{}, err
	}
	if err == nil && provider != "" {
		result.ProviderName = providerDisplayName(provider)
	}
	if err == nil && providerID != nil && *providerID > 0 {
		current := &CurrentMatch{ProviderID: strconv.FormatInt(*providerID, 10)}
		if factsText != nil && *factsText != "null" {
			if unmarshalErr := json.Unmarshal([]byte(*factsText), &current.Facts); unmarshalErr != nil {
				service.Log.Warn("a title's stored enrichment facts do not decode", "error", unmarshalErr)
				current.Facts = Facts{}
			}
		}
		poster := title.poster
		if poster.Key == "" {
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

func splitFilmFileAndFolder(storeKey string) (*string, *string) {
	cleaned := path.Clean(strings.TrimPrefix(strings.ReplaceAll(storeKey, "\\", "/"), "/"))
	if cleaned == "" || cleaned == "." || cleaned == "/" {
		return nil, nil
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
	if showSubfolderRe.MatchString(strings.TrimSpace(name)) {
		parent := path.Dir(dir)
		if parent != "." && parent != "/" && parent != "" {
			name = path.Base(parent)
		}
	}
	return &name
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
// so a wrongly named year still finds the right film or show.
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
	hintYear := 0
	if queryProvided {
		searchQuery = trimmedQuery
		if yearProvided {
			hintYear = year
		}
	} else if yearProvided {
		hintYear = year
	} else if title.year != nil && *title.year >= minMatchYear && *title.year <= maxMatchYear {
		hintYear = *title.year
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
	candidates, err := service.searchCandidates(workCtx, searchQuery, hintYear, isShow)
	if err != nil {
		return MatchSuggestions{}, service.handleProviderError(ctx, workCtx, err)
	}
	ranked := rankMatchCandidates(candidates, searchQuery, hintYear, isShow)
	if len(ranked) > service.MaxSuggestions {
		ranked = ranked[:service.MaxSuggestions]
	}

	for _, candidate := range ranked {
		suggestion, found, err := service.fetchSuggestionDetails(workCtx, candidate, isShow)
		if err != nil {
			return MatchSuggestions{}, service.handleProviderError(ctx, workCtx, err)
		}
		if found {
			answer.Suggestions = append(answer.Suggestions, suggestion)
		}
	}
	return answer, nil
}

func (service *MatchService) searchCandidates(ctx context.Context, query string, hintYear int, isShow bool) ([]searchResult, error) {
	endpoint := "/3/search/movie"
	yearParam := "primary_release_year"
	if isShow {
		endpoint = "/3/search/tv"
		yearParam = "first_air_date_year"
	}

	// Always search without the year first so a wrong year on the file never hides the right title.
	var unyear searchAnswer
	if err := service.client.getJSON(ctx, endpoint, url.Values{"query": {query}}, &unyear); err != nil {
		return nil, err
	}
	results := mergeSearchResults(nil, unyear.Results)
	if hintYear == 0 || hasExactTitleAndYear(results, query, hintYear, isShow) {
		return results, nil
	}

	// Supplement with a year-scoped search when the title-only page did not already contain an exact hit.
	withYear := url.Values{"query": {query}}
	withYear.Set(yearParam, strconv.Itoa(hintYear))
	var yearAnswer searchAnswer
	if err := service.client.getJSON(ctx, endpoint, withYear, &yearAnswer); err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		var failed *providerError
		if errors.As(err, &failed) && providerWideFailure(failed.reason) {
			service.recordCooldown(ctx, failed)
		}
		service.Log.Warn("year-scoped match search failed; using title-only results", "reason", err.Error())
		return results, nil
	}
	return mergeSearchResults(results, yearAnswer.Results), nil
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

func rankMatchCandidates(results []searchResult, query string, hintYear int, isShow bool) []searchResult {
	type scored struct {
		item  searchResult
		score int
		index int
	}
	items := make([]scored, len(results))
	for i, item := range results {
		items[i] = scored{item: item, score: scoreMatchCandidate(item, query, hintYear, isShow), index: i}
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
			Description:   textPointer(details.Overview),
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
		Description:   textPointer(details.Overview),
	}, true, nil
}

func yearPtr(year int) *int {
	if year <= 0 {
		return nil
	}
	return &year
}

func (service *MatchService) recordCooldown(ctx context.Context, failed *providerError) {
	if service.Pool == nil {
		return
	}
	delay := defaultMatchCooldown
	if failed.retryAfter > delay {
		delay = failed.retryAfter
	}
	now := service.Now()
	saveCtx := context.WithoutCancel(ctx)
	saveCtx, cancel := context.WithTimeout(saveCtx, 2*time.Second)
	defer cancel()
	if err := writeProviderCooldown(saveCtx, service.Pool, failed.reason, now.Add(delay), now); err != nil {
		service.Log.Warn("metadata provider cooldown could not be saved", "reason", "database-unavailable")
	}
}

func (service *MatchService) handleProviderError(callerCtx, workCtx context.Context, err error) error {
	if callerCtx.Err() != nil {
		return callerCtx.Err()
	}
	var failed *providerError
	if errors.As(err, &failed) {
		if providerWideFailure(failed.reason) {
			service.recordCooldown(callerCtx, failed)
		}
		service.Log.Warn("metadata match suggestions unavailable", "reason", failed.reason)
		return ErrMetadataProviderUnavailable
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(workCtx.Err(), context.DeadlineExceeded) {
		service.recordCooldown(callerCtx, &providerError{reason: failureTimeout})
		service.Log.Warn("metadata match suggestions unavailable", "reason", failureTimeout)
		return ErrMetadataProviderUnavailable
	}
	return err
}

func tryTake(gate chan struct{}) (func(), bool) {
	select {
	case gate <- struct{}{}:
		return func() { <-gate }, true
	default:
		return nil, false
	}
}
