package collection

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/image/webp"
)

const (
	defaultAPIBase          = "https://api.themoviedb.org"
	defaultImageBase        = "https://image.tmdb.org/t/p/w500"
	defaultBackdropBase     = "https://image.tmdb.org/t/p/w1280"
	defaultMetadataLanguage = "en-US"
	tmdbJSONLimit           = 2 << 20
	tmdbImageLimit          = 10 << 20

	maxDescriptionBytes = 2000
	maxNameBytes        = 200
	maxGenreCount       = 32
	maxCastCount        = 10
	maxDirectorCount    = 10
)

// Fixed failure reasons, safe to store or log: never provider text, a URL or a
// key.
const (
	failureUnreachable    = "provider-unreachable"
	failureTimeout        = "timeout"
	failureRateLimited    = "rate-limited"
	failureRejected       = "provider-rejected"
	failureProvider       = "provider-failed"
	failureBadResponse    = "bad-response"
	failureStore          = "made-store-failed"
	failureUnknownID      = "unknown-provider-id"
	failureConflictingIDs = "conflicting-ids"
)

type providerError struct {
	reason        string
	retryAfter    time.Duration
	hasRetryAfter bool
	notFound      bool
	local         bool // Local queue backlog, never reported by the provider itself.
}

func (failed *providerError) Error() string { return failed.reason }

func isNotFound(err error) bool {
	var failed *providerError
	return errors.As(err, &failed) && failed.notFound
}

type tmdbClient struct {
	key           string
	language      string
	apiBase       string
	imageBase     string
	backdropBase  string
	http          *http.Client
	minInterval   time.Duration
	timeout       time.Duration
	now           func() time.Time
	sharedReserve func(context.Context) error
	mu            sync.Mutex
	next          time.Time
}

func bearerToken(key string) bool {
	return strings.HasPrefix(key, "eyJ") && strings.Count(key, ".") == 2
}

// reserve waits for the cluster's next outbound request slot.
func (client *tmdbClient) reserve(ctx context.Context) error {
	if client.sharedReserve != nil {
		return client.sharedReserve(ctx)
	}
	return client.reserveLocal(ctx)
}

func (client *tmdbClient) reserveLocal(ctx context.Context) error {
	client.mu.Lock()
	now := client.now()
	at := client.next
	if at.Before(now) {
		at = now
	}
	next := at
	if client.minInterval > 0 {
		next = at.Add(client.minInterval)
	}
	client.next = next
	client.mu.Unlock()
	delay := at.Sub(now)
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (client *tmdbClient) deferFor(delay time.Duration) {
	if delay <= 0 {
		return
	}
	client.mu.Lock()
	defer client.mu.Unlock()
	at := client.now().Add(delay)
	if at.After(client.next) {
		client.next = at
	}
}

func (client *tmdbClient) request(ctx context.Context, address string, apiCall bool) (*http.Response, context.Context, func(), error) {
	if err := client.reserve(ctx); err != nil {
		return nil, nil, nil, err
	}
	requestCtx, cancel := context.WithTimeout(ctx, client.timeout)
	request, err := http.NewRequestWithContext(requestCtx, http.MethodGet, address, nil)
	if err != nil {
		cancel()
		return nil, nil, nil, &providerError{reason: failureBadResponse}
	}
	// The CDN never sees the credential: a v4 token must not reach image.tmdb.org.
	if apiCall && bearerToken(client.key) {
		request.Header.Set("Authorization", "Bearer "+client.key)
	}
	response, err := client.http.Do(request)
	if err != nil {
		cancel()
		if ctx.Err() != nil {
			return nil, nil, nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(requestCtx.Err(), context.DeadlineExceeded) {
			return nil, nil, nil, &providerError{reason: failureTimeout}
		}
		return nil, nil, nil, &providerError{reason: failureUnreachable}
	}
	cleanup := func() {
		_ = response.Body.Close()
		cancel()
	}
	return response, requestCtx, cleanup, nil
}

func (client *tmdbClient) read(ctx context.Context, body io.Reader, limit int64, requestCtx context.Context) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(requestCtx.Err(), context.DeadlineExceeded) {
			return nil, &providerError{reason: failureTimeout}
		}
		return nil, &providerError{reason: failureUnreachable}
	}
	if int64(len(data)) > limit {
		return nil, &providerError{reason: failureBadResponse}
	}
	return data, nil
}

func (client *tmdbClient) statusError(response *http.Response) error {
	switch {
	case response.StatusCode == http.StatusOK:
		return nil
	case response.StatusCode == http.StatusTooManyRequests:
		rawRetry := strings.TrimSpace(response.Header.Get("Retry-After"))
		delay := parseRetryAfter(rawRetry, client.now())
		client.deferFor(delay)
		return &providerError{reason: failureRateLimited, retryAfter: delay, hasRetryAfter: rawRetry != ""}
	case response.StatusCode == http.StatusUnauthorized, response.StatusCode == http.StatusForbidden:
		return &providerError{reason: failureRejected}
	case response.StatusCode == http.StatusNotFound:
		return &providerError{reason: "not-found", notFound: true}
	case response.StatusCode >= http.StatusInternalServerError:
		return &providerError{reason: failureProvider}
	}
	return &providerError{reason: failureBadResponse}
}

func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	delay := time.Second
	if seconds, err := strconv.Atoi(value); err == nil {
		delay = time.Duration(seconds) * time.Second
	} else if at, err := http.ParseTime(value); err == nil {
		delay = at.Sub(now)
	}
	if delay < time.Second {
		delay = time.Second
	}
	if delay > 24*time.Hour {
		delay = 24 * time.Hour
	}
	return delay
}

func (client *tmdbClient) getJSON(ctx context.Context, path string, query url.Values, into any) error {
	endpoint, err := url.Parse(strings.TrimRight(client.apiBase, "/") + path)
	if err != nil {
		return &providerError{reason: failureBadResponse}
	}
	values := url.Values{}
	for name, given := range query {
		values[name] = append([]string(nil), given...)
	}
	if client.language != "" && !values.Has("language") {
		values.Set("language", client.language)
	}
	if !bearerToken(client.key) {
		values.Set("api_key", client.key)
	}
	endpoint.RawQuery = values.Encode()
	response, requestCtx, cleanup, err := client.request(ctx, endpoint.String(), true)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := client.statusError(response); err != nil {
		return err
	}
	data, err := client.read(ctx, response.Body, tmdbJSONLimit, requestCtx)
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return &providerError{reason: failureBadResponse}
	}
	if err := json.Unmarshal(trimmed, into); err != nil {
		return &providerError{reason: failureBadResponse}
	}
	return nil
}

func validImagePath(path string) bool {
	if len(path) < 2 || len(path) > 512 || path[0] != '/' || strings.Contains(path, "//") || strings.Contains(path, "..") {
		return false
	}
	for _, char := range path {
		switch {
		case char == '/' || char == '.' || char == '_' || char == '-':
		case char >= '0' && char <= '9':
		case char >= 'a' && char <= 'z':
		case char >= 'A' && char <= 'Z':
		default:
			return false
		}
	}
	return true
}

// imageFormat names the extension and size of a PNG, JPEG or WebP picture, as it
// is shown.
func imageFormat(data []byte) (extension string, width, height int, ok bool) {
	var config image.Config
	var err error
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte("\x89PNG\r\n\x1a\n")):
		extension = ".png"
		config, err = png.DecodeConfig(bytes.NewReader(data))
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		extension = ".jpg"
		config, err = jpeg.DecodeConfig(bytes.NewReader(data))
		if jpegOrientation(data) >= 5 { // EXIF orientations 5 to 8 turn the picture a quarter.
			config.Width, config.Height = config.Height, config.Width
		}
	case len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		extension = ".webp"
		config, err = webp.DecodeConfig(bytes.NewReader(data))
	default:
		return "", 0, 0, false
	}
	if err != nil || config.Width <= 0 || config.Height <= 0 {
		return "", 0, 0, false
	}
	return extension, config.Width, config.Height, true
}

// image downloads a still or a poster; neither request carries the key.
func (client *tmdbClient) image(ctx context.Context, path string) (stillBytes, error) {
	return client.download(ctx, client.imageBase, path)
}

// backdrop downloads a title's wide picture. One that is not wider than tall
// is unusable, as it is beside the films, so a provider's tall one is refused.
func (client *tmdbClient) backdrop(ctx context.Context, path string) (stillBytes, error) {
	picture, err := client.download(ctx, client.backdropBase, path)
	if err == nil && picture.width <= picture.height {
		return stillBytes{}, &providerError{reason: failureBadResponse}
	}
	return picture, err
}

func (client *tmdbClient) download(ctx context.Context, base, path string) (stillBytes, error) {
	if !validImagePath(path) {
		return stillBytes{}, &providerError{reason: failureBadResponse}
	}
	response, requestCtx, cleanup, err := client.request(ctx, strings.TrimRight(base, "/")+path, false)
	if err != nil {
		return stillBytes{}, err
	}
	defer cleanup()
	if err := client.statusError(response); err != nil {
		return stillBytes{}, err
	}
	data, err := client.read(ctx, response.Body, tmdbImageLimit, requestCtx)
	if err != nil {
		return stillBytes{}, err
	}
	extension, width, height, ok := imageFormat(data)
	if !ok {
		return stillBytes{}, &providerError{reason: failureBadResponse}
	}
	return makeStill(data, extension, width, height), nil
}

type stillBytes struct {
	bytes     []byte
	key       string
	sha256    string
	extension string
	width     int
	height    int
}

func makeStill(data []byte, extension string, width, height int) stillBytes {
	sum := sha256.Sum256(data)
	return stillBytes{bytes: data, sha256: hex.EncodeToString(sum[:]), extension: extension, width: width, height: height}
}

// forItem names the still by its episode's id and its content, so one title
// can never take another's file and an unchanged still keeps its key.
func (still stillBytes) forItem(itemID string) stillBytes {
	return still.under("stills", itemID)
}

// under names a picture in a folder of the made location by its title's id
// and its content, so a changed picture is a new object.
func (still stillBytes) under(folder, itemID string) stillBytes {
	still.key = "metadata/" + folder + "/" + itemID + "/" + still.sha256 + still.extension
	return still
}

type named struct {
	Name string `json:"name"`
}

type castMember struct {
	Name string `json:"name"`
}

type crewMember struct {
	Job  string `json:"job"`
	Name string `json:"name"`
}

type searchResult struct {
	ID            int64   `json:"id"`
	Title         string  `json:"title"`
	OriginalTitle string  `json:"original_title"`
	Name          string  `json:"name"`
	OriginalName  string  `json:"original_name"`
	Overview      string  `json:"overview"`
	ReleaseDate   string  `json:"release_date"`
	FirstAirDate  string  `json:"first_air_date"`
	PosterPath    string  `json:"poster_path"`
	Popularity    float64 `json:"popularity"`
}

type searchAnswer struct {
	Results []searchResult `json:"results"`
}

type findAnswer struct {
	MovieResults []searchResult `json:"movie_results"`
	TVResults    []searchResult `json:"tv_results"`
}

type movieDetails struct {
	ID                  int64        `json:"id"`
	Title               string       `json:"title"`
	OriginalTitle       string       `json:"original_title"`
	ReleaseDate         string       `json:"release_date"`
	Runtime             int          `json:"runtime"`
	Overview            string       `json:"overview"`
	OriginalLanguage    string       `json:"original_language"`
	PosterPath          string       `json:"poster_path"`
	BackdropPath        string       `json:"backdrop_path"`
	Genres              []named      `json:"genres"`
	ProductionCompanies []named      `json:"production_companies"`
	VoteAverage         *float64     `json:"vote_average"`
	Credits             movieCredits `json:"credits"`
}

type movieCredits struct {
	Cast []castMember `json:"cast"`
	Crew []crewMember `json:"crew"`
}

type showDetails struct {
	ID                  int64       `json:"id"`
	Name                string      `json:"name"`
	OriginalName        string      `json:"original_name"`
	FirstAirDate        string      `json:"first_air_date"`
	EpisodeRunTime      []int       `json:"episode_run_time"`
	NumberOfSeasons     int         `json:"number_of_seasons"`
	NumberOfEpisodes    int         `json:"number_of_episodes"`
	Overview            string      `json:"overview"`
	OriginalLanguage    string      `json:"original_language"`
	PosterPath          string      `json:"poster_path"`
	BackdropPath        string      `json:"backdrop_path"`
	Genres              []named     `json:"genres"`
	CreatedBy           []named     `json:"created_by"`
	ProductionCompanies []named     `json:"production_companies"`
	Networks            []named     `json:"networks"`
	VoteAverage         *float64    `json:"vote_average"`
	AggregateCredits    showCredits `json:"aggregate_credits"`
}

type showCredits struct {
	Cast []castMember `json:"cast"`
}

type episodeDetails struct {
	ID          int64        `json:"id"`
	Overview    string       `json:"overview"`
	StillPath   string       `json:"still_path"`
	VoteAverage *float64     `json:"vote_average"`
	Crew        []crewMember `json:"crew"`
	GuestStars  []castMember `json:"guest_stars"`
}

type providerResult struct {
	Facts        Facts
	ProviderID   *int64
	NoMatch      bool
	Conflict     bool
	Reason       string
	Notice       string // Preserved notice when refreshing a conflicted title's current match.
	StillPath    string
	PosterPath   string
	BackdropPath string
}

func releaseYear(date string) int {
	date = strings.TrimSpace(date)
	if len(date) < 4 {
		return 0
	}
	year, err := strconv.Atoi(date[:4])
	if err != nil || year < 1000 {
		return 0
	}
	return year
}

// isTitleSeparator treats title punctuation and whitespace as word breaks, but
// keeps symbols that can distinguish a title (%, #, @, *) as part of it.
func isTitleSeparator(symbol rune) bool {
	if unicode.IsSpace(symbol) {
		return true
	}
	switch symbol {
	case '%', '#', '@', '*':
		return false
	}
	return unicode.IsPunct(symbol)
}

// normalizeTitle collapses title separators to single spaces. Separators only
// break the same words apart; they never delete letters, digits or join words.
func normalizeTitle(name string) string {
	var normalized strings.Builder
	pendingSpace := false
	for _, symbol := range name {
		if isTitleSeparator(symbol) {
			pendingSpace = normalized.Len() > 0
			continue
		}
		if pendingSpace {
			normalized.WriteByte(' ')
			pendingSpace = false
		}
		normalized.WriteRune(symbol)
	}
	return normalized.String()
}

func matchIDs(results []searchResult, name string, year int, show, normalized bool) []int64 {
	var ids []int64
	for _, result := range results {
		title, original, date := resultFields(result, show)
		if normalized {
			title = normalizeTitle(title)
			original = normalizeTitle(original)
		}
		if !strings.EqualFold(title, name) && !strings.EqualFold(original, name) {
			continue
		}
		if year != 0 && releaseYear(date) != year {
			continue
		}
		if result.ID <= 0 || slices.Contains(ids, result.ID) {
			continue
		}
		ids = append(ids, result.ID)
	}
	return ids
}

type alternativeTitlesAnswer struct {
	Titles []struct {
		Title string `json:"title"`
	} `json:"titles"`
	Results []struct {
		Title string `json:"title"`
	} `json:"results"`
}

type translationsAnswer struct {
	Translations []struct {
		Data struct {
			Title string `json:"title"`
			Name  string `json:"name"`
		} `json:"data"`
	} `json:"translations"`
}

// singleYearCandidate returns the lone positive ID matching year, or (0, false)
// when year is unset or multiple distinct IDs share that year.
func singleYearCandidate(results []searchResult, year int, show bool) (int64, bool) {
	if year == 0 {
		return 0, false
	}
	var ids []int64
	for _, result := range results {
		_, _, date := resultFields(result, show)
		if releaseYear(date) != year || result.ID <= 0 || slices.Contains(ids, result.ID) {
			continue
		}
		ids = append(ids, result.ID)
	}
	if len(ids) != 1 {
		return 0, false
	}
	return ids[0], true
}

func titleMatchesAny(query string, candidates []string) bool {
	query = strings.TrimSpace(query)
	normalizedQuery := normalizeTitle(query)
	if query == "" || normalizedQuery == "" {
		return false
	}
	for _, raw := range candidates {
		candidate := strings.TrimSpace(raw)
		if candidate == "" {
			continue
		}
		if strings.EqualFold(candidate, query) || strings.EqualFold(normalizeTitle(candidate), normalizedQuery) {
			return true
		}
	}
	return false
}

// confirmCandidateTitle confirms that an unambiguous single exact-year TMDB
// candidate matches query via its alternative titles or localized translations.
// This resolves third-language filenames when metadata.language differs from
// both the filename language and original_title without relaxing ambiguity or
// wrong-year refusals.
func (client *tmdbClient) confirmCandidateTitle(ctx context.Context, id int64, query string, show bool) (bool, error) {
	if normalizeTitle(strings.TrimSpace(query)) == "" {
		return false, nil
	}
	base := "/3/movie/" + strconv.FormatInt(id, 10)
	if show {
		base = "/3/tv/" + strconv.FormatInt(id, 10)
	}
	var alt alternativeTitlesAnswer
	err := client.getJSON(ctx, base+"/alternative_titles", nil, &alt)
	if err != nil && !isNotFound(err) {
		return false, err
	}
	if err == nil {
		titles := make([]string, 0, len(alt.Titles)+len(alt.Results))
		for _, entry := range alt.Titles {
			titles = append(titles, entry.Title)
		}
		for _, entry := range alt.Results {
			titles = append(titles, entry.Title)
		}
		if titleMatchesAny(query, titles) {
			return true, nil
		}
	}
	var trans translationsAnswer
	err = client.getJSON(ctx, base+"/translations", nil, &trans)
	if err != nil && !isNotFound(err) {
		return false, err
	}
	if err == nil {
		titles := make([]string, 0, len(trans.Translations))
		for _, entry := range trans.Translations {
			if show {
				titles = append(titles, entry.Data.Name)
			} else {
				titles = append(titles, entry.Data.Title)
			}
		}
		if titleMatchesAny(query, titles) {
			return true, nil
		}
	}
	return false, nil
}

// uniqueMatch prefers one exact name and year; only when exact names match
// nothing does it accept one punctuation-normalized name match.
func uniqueMatch(results []searchResult, name string, year int, show bool) (int64, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return 0, false
	}
	exact := matchIDs(results, name, year, show, false)
	if len(exact) > 1 {
		return 0, false
	}
	if len(exact) == 1 {
		return exact[0], true
	}
	normalized := normalizeTitle(name)
	if normalized == "" {
		return 0, false
	}
	if ids := matchIDs(results, normalized, year, show, true); len(ids) == 1 {
		return ids[0], true
	}
	return 0, false
}

func textPointer(value string) *string {
	return boundedText(value, maxDescriptionBytes)
}

func boundedText(value string, limit int) *string {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil
	}
	if len(value) > limit {
		cut := limit
		for cut > 0 && value[cut]&0xc0 == 0x80 {
			cut--
		}
		value = strings.TrimSpace(value[:cut])
		if value == "" {
			return nil
		}
	}
	return &value
}

func clipName(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit {
		cut := limit
		for cut > 0 && value[cut]&0xc0 == 0x80 {
			cut--
		}
		value = strings.TrimSpace(value[:cut])
	}
	return value
}

func namesOf(values []named, limit int) []string {
	var names []string
	seen := map[string]bool{}
	for _, value := range values {
		name := clipName(value.Name, maxNameBytes)
		key := strings.ToLower(name)
		if name == "" || seen[key] {
			continue
		}
		seen[key] = true
		names = append(names, name)
		if limit > 0 && len(names) == limit {
			break
		}
	}
	return names
}

func namesOfCast(values []castMember, limit int) []string {
	var names []string
	seen := map[string]bool{}
	for _, value := range values {
		name := clipName(value.Name, maxNameBytes)
		key := strings.ToLower(name)
		if name == "" || seen[key] {
			continue
		}
		seen[key] = true
		names = append(names, name)
		if limit > 0 && len(names) == limit {
			break
		}
	}
	return names
}

func directorOf(crew []crewMember) *string {
	var names []string
	seen := map[string]bool{}
	for _, member := range crew {
		if !strings.EqualFold(strings.TrimSpace(member.Job), "Director") {
			continue
		}
		name := clipName(member.Name, maxNameBytes)
		key := strings.ToLower(name)
		if name == "" || seen[key] {
			continue
		}
		seen[key] = true
		names = append(names, name)
		if len(names) == maxDirectorCount {
			break
		}
	}
	if len(names) == 0 {
		return nil
	}
	joined := strings.Join(names, ", ")
	return boundedText(joined, maxDescriptionBytes)
}

func creatorOf(values []named) *string {
	names := namesOf(values, maxDirectorCount)
	if len(names) == 0 {
		return nil
	}
	return boundedText(strings.Join(names, ", "), maxDescriptionBytes)
}

func studioOf(companies ...[]named) *string {
	for _, group := range companies {
		for _, company := range group {
			name := clipName(company.Name, maxNameBytes)
			if name != "" {
				return &name
			}
		}
	}
	return nil
}

func ratingOf(value *float64) *float64 {
	if value == nil || math.IsNaN(*value) || math.IsInf(*value, 0) || *value <= 0 || *value > 10 {
		return nil
	}
	rounded := math.Round(*value*10) / 10
	if rounded <= 0 {
		return nil
	}
	return &rounded
}

func originalLanguagePointer(raw string) *string {
	code := normalizedOriginalLanguage(raw)
	if code == "" {
		return nil
	}
	return &code
}

func parseTMDBID(raw string) (int64, bool) {
	id, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	return id, err == nil && id > 0
}

func validIMDbID(raw string) (string, bool) {
	id := strings.ToLower(strings.TrimSpace(raw))
	if len(id) < 3 || !strings.HasPrefix(id, "tt") {
		return "", false
	}
	for _, char := range id[2:] {
		if char < '0' || char > '9' {
			return "", false
		}
	}
	return id, true
}

func (client *tmdbClient) findByIMDb(ctx context.Context, imdbID string, isShow bool) (int64, bool, error) {
	var answer findAnswer
	err := client.getJSON(ctx, "/3/find/"+url.PathEscape(imdbID), url.Values{"external_source": {"imdb_id"}}, &answer)
	if isNotFound(err) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	results := answer.MovieResults
	if isShow {
		results = answer.TVResults
	}
	var ids []int64
	for _, result := range results {
		if result.ID > 0 && !slices.Contains(ids, result.ID) {
			ids = append(ids, result.ID)
		}
	}
	if len(ids) != 1 {
		return 0, false, nil
	}
	return ids[0], true, nil
}

func unknownIDReason(ids ...string) string {
	var clean []string
	for _, id := range ids {
		if id != "" {
			clean = append(clean, id)
		}
	}
	if len(clean) == 0 {
		return failureUnknownID
	}
	slices.Sort(clean)
	return failureUnknownID + ":" + strings.Join(slices.Compact(clean), ", ")
}

func isUnknownIDReason(reason string) bool {
	return reason == failureUnknownID || strings.HasPrefix(reason, failureUnknownID+":")
}

func unknownIDsFromReason(reason, tmdbID, imdbID string) string {
	if ids, ok := strings.CutPrefix(reason, failureUnknownID+":"); ok && ids != "" {
		return ids
	}
	return formatIDs([]string{tmdbID}, []string{imdbID})
}

func (client *tmdbClient) resolveByIDs(ctx context.Context, tmdbRaw, imdbRaw string, byID func(context.Context, int64) (providerResult, error), isShow bool) (providerResult, error) {
	tmdbRaw = strings.TrimSpace(tmdbRaw)
	imdbRaw = strings.TrimSpace(imdbRaw)
	var tmdbResult providerResult
	var tmdbFound, tmdbUnknown bool
	var tmdbResolvedID int64
	if tmdbRaw != "" {
		if id, ok := parseTMDBID(tmdbRaw); ok {
			result, err := byID(ctx, id)
			if err != nil {
				return providerResult{}, err
			}
			if result.NoMatch {
				tmdbUnknown = true
			} else {
				tmdbFound = true
				tmdbResult = result
				if result.ProviderID != nil {
					tmdbResolvedID = *result.ProviderID
				} else {
					tmdbResolvedID = id
				}
			}
		} else {
			tmdbUnknown = true
		}
	}
	var imdbFound, imdbUnknown bool
	var imdbResolvedID int64
	if imdbRaw != "" {
		if imdbID, ok := validIMDbID(imdbRaw); ok {
			id, found, err := client.findByIMDb(ctx, imdbID, isShow)
			if err != nil {
				return providerResult{}, err
			}
			if found {
				imdbFound = true
				imdbResolvedID = id
			} else {
				imdbUnknown = true
			}
		} else {
			imdbUnknown = true
		}
	}
	switch {
	case tmdbRaw != "" && imdbRaw != "":
		if tmdbFound && imdbFound && tmdbResolvedID == imdbResolvedID {
			return tmdbResult, nil
		}
		if tmdbFound && imdbFound {
			return providerResult{Conflict: true, Reason: failureConflictingIDs}, nil
		}
		if tmdbUnknown && imdbUnknown {
			return providerResult{NoMatch: true, Reason: failureUnknownID}, nil
		}
		if tmdbUnknown {
			return providerResult{Conflict: true, Reason: unknownIDReason("tmdb-" + tmdbRaw)}, nil
		}
		return providerResult{Conflict: true, Reason: unknownIDReason("imdb-" + strings.ToLower(imdbRaw))}, nil
	case tmdbRaw != "":
		if tmdbFound {
			return tmdbResult, nil
		}
		return providerResult{NoMatch: true, Reason: failureUnknownID}, nil
	default:
		if !imdbFound {
			return providerResult{NoMatch: true, Reason: failureUnknownID}, nil
		}
		return byID(ctx, imdbResolvedID)
	}
}

func (client *tmdbClient) movieFor(ctx context.Context, name string, year int, tmdbID, imdbID string) (providerResult, error) {
	if strings.TrimSpace(tmdbID) != "" || strings.TrimSpace(imdbID) != "" {
		return client.resolveByIDs(ctx, tmdbID, imdbID, client.movieByID, false)
	}
	return client.movie(ctx, name, year)
}

func (client *tmdbClient) movie(ctx context.Context, name string, year int) (providerResult, error) {
	if strings.TrimSpace(name) == "" {
		return providerResult{NoMatch: true}, nil
	}
	query := url.Values{"query": {name}}
	if year != 0 {
		query.Set("primary_release_year", strconv.Itoa(year))
	}
	var answer searchAnswer
	if err := client.getJSON(ctx, "/3/search/movie", query, &answer); err != nil {
		return providerResult{}, err
	}
	id, matched := uniqueMatch(answer.Results, name, year, false)
	if !matched {
		candidateID, single := singleYearCandidate(answer.Results, year, false)
		if !single {
			return providerResult{NoMatch: true}, nil
		}
		confirmed, err := client.confirmCandidateTitle(ctx, candidateID, name, false)
		if err != nil {
			return providerResult{}, err
		}
		if !confirmed {
			return providerResult{NoMatch: true}, nil
		}
		id = candidateID
	}
	res, err := client.movieByID(ctx, id)
	if err == nil && res.NoMatch {
		// Name+year search had no named ID, so a 404 is just no match.
		res.Reason = ""
	}
	return res, err
}

func (client *tmdbClient) movieByID(ctx context.Context, id int64) (providerResult, error) {
	var details movieDetails
	err := client.getJSON(ctx, "/3/movie/"+strconv.FormatInt(id, 10), url.Values{"append_to_response": {"credits"}}, &details)
	if isNotFound(err) {
		return providerResult{NoMatch: true, Reason: failureUnknownID}, nil
	}
	if err != nil {
		return providerResult{}, err
	}
	providerID := id
	if details.ID > 0 {
		providerID = details.ID
	}
	var runtimeMs *int64
	if details.Runtime > 0 {
		ms := int64(details.Runtime) * 60 * 1000
		runtimeMs = &ms
	}
	return providerResult{
		Facts: Facts{
			Title:            boundedText(details.Title, maxNameBytes),
			OriginalTitle:    boundedText(details.OriginalTitle, maxNameBytes),
			Year:             yearPtr(releaseYear(details.ReleaseDate)),
			RuntimeMs:        runtimeMs,
			Description:      textPointer(details.Overview),
			Genres:           namesOf(details.Genres, maxGenreCount),
			Director:         directorOf(details.Credits.Crew),
			Cast:             namesOfCast(details.Credits.Cast, maxCastCount),
			Rating:           ratingOf(details.VoteAverage),
			Studio:           studioOf(details.ProductionCompanies),
			OriginalLanguage: originalLanguagePointer(details.OriginalLanguage),
		},
		ProviderID:   &providerID,
		PosterPath:   details.PosterPath,
		BackdropPath: details.BackdropPath,
	}, nil
}

func (client *tmdbClient) showFor(ctx context.Context, name string, year int, tmdbID, imdbID string) (providerResult, error) {
	if strings.TrimSpace(tmdbID) != "" || strings.TrimSpace(imdbID) != "" {
		return client.resolveByIDs(ctx, tmdbID, imdbID, client.showByID, true)
	}
	return client.show(ctx, name, year)
}

func (client *tmdbClient) show(ctx context.Context, name string, year int) (providerResult, error) {
	query := url.Values{"query": {name}}
	if year != 0 {
		query.Set("first_air_date_year", strconv.Itoa(year))
	}
	var answer searchAnswer
	if err := client.getJSON(ctx, "/3/search/tv", query, &answer); err != nil {
		return providerResult{}, err
	}
	id, matched := uniqueMatch(answer.Results, name, year, true)
	if !matched {
		candidateID, single := singleYearCandidate(answer.Results, year, true)
		if !single {
			return providerResult{NoMatch: true}, nil
		}
		confirmed, err := client.confirmCandidateTitle(ctx, candidateID, name, true)
		if err != nil {
			return providerResult{}, err
		}
		if !confirmed {
			return providerResult{NoMatch: true}, nil
		}
		id = candidateID
	}
	res, err := client.showByID(ctx, id)
	if err == nil && res.NoMatch {
		res.Reason = ""
	}
	return res, err
}

func (client *tmdbClient) showByID(ctx context.Context, id int64) (providerResult, error) {
	var details showDetails
	err := client.getJSON(ctx, "/3/tv/"+strconv.FormatInt(id, 10), url.Values{"append_to_response": {"aggregate_credits"}}, &details)
	if isNotFound(err) {
		return providerResult{NoMatch: true, Reason: failureUnknownID}, nil
	}
	if err != nil {
		return providerResult{}, err
	}
	providerID := id
	if details.ID > 0 {
		providerID = details.ID
	}
	var runtimeMs *int64
	for _, minutes := range details.EpisodeRunTime {
		if minutes > 0 {
			ms := int64(minutes) * 60 * 1000
			runtimeMs = &ms
			break
		}
	}
	return providerResult{
		Facts: Facts{
			Title:            boundedText(details.Name, maxNameBytes),
			OriginalTitle:    boundedText(details.OriginalName, maxNameBytes),
			Year:             yearPtr(releaseYear(details.FirstAirDate)),
			RuntimeMs:        runtimeMs,
			Description:      textPointer(details.Overview),
			Genres:           namesOf(details.Genres, maxGenreCount),
			Creator:          creatorOf(details.CreatedBy),
			Cast:             namesOfCast(details.AggregateCredits.Cast, maxCastCount),
			Rating:           ratingOf(details.VoteAverage),
			Studio:           studioOf(details.ProductionCompanies, details.Networks),
			OriginalLanguage: originalLanguagePointer(details.OriginalLanguage),
		},
		ProviderID:   &providerID,
		PosterPath:   details.PosterPath,
		BackdropPath: details.BackdropPath,
	}, nil
}

func (client *tmdbClient) episode(ctx context.Context, seriesID int64, season, number int) (providerResult, error) {
	path := "/3/tv/" + strconv.FormatInt(seriesID, 10) + "/season/" + strconv.Itoa(season) + "/episode/" + strconv.Itoa(number)
	var details episodeDetails
	err := client.getJSON(ctx, path, nil, &details)
	if isNotFound(err) {
		return providerResult{NoMatch: true}, nil
	}
	if err != nil {
		return providerResult{}, err
	}
	var providerID *int64
	if details.ID > 0 {
		id := details.ID
		providerID = &id
	}
	return providerResult{
		Facts: Facts{
			Description: textPointer(details.Overview),
			Director:    directorOf(details.Crew),
			Cast:        namesOfCast(details.GuestStars, maxCastCount),
			Rating:      ratingOf(details.VoteAverage),
		},
		ProviderID: providerID,
		StillPath:  details.StillPath,
	}, nil
}

func mergeShowFacts(episode, show Facts) Facts {
	if len(episode.Genres) == 0 {
		episode.Genres = slices.Clone(show.Genres)
	}
	if episode.Studio == nil && show.Studio != nil {
		value := *show.Studio
		episode.Studio = &value
	}
	if episode.OriginalLanguage == nil && show.OriginalLanguage != nil {
		value := *show.OriginalLanguage
		episode.OriginalLanguage = &value
	}
	seen := map[string]bool{}
	var cast []string
	for _, name := range slices.Concat(show.Cast, episode.Cast) {
		key := strings.ToLower(name)
		if name == "" || seen[key] {
			continue
		}
		seen[key] = true
		cast = append(cast, name)
		if len(cast) == maxCastCount {
			break
		}
	}
	episode.Cast = cast
	return episode
}
