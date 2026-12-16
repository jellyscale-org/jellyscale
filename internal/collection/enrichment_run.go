package collection

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/store"
)

const (
	stateDisabled    = "disabled"
	stateEnabled     = "enabled"
	stateUnavailable = "unavailable"
)

var enrichmentStates = []string{stateDisabled, stateEnabled, stateUnavailable}

var enrichmentStateDesc = prometheus.NewDesc(
	"jellyscale_metadata_enrichment_state",
	"The worker's TMDB metadata enrichment state: 1 for the current state. disabled when JELLYSCALE_TMDB_API_KEY is not set, enabled when it is working, unavailable when it is configured but the last attempt failed.",
	[]string{"state"}, nil)

// Enricher fills cached metadata from TMDB for the collection's films and
// episodes, in the worker role and off every viewer path. Settings left zero
// take production defaults; tests inject a client, clock and provider bases.
type Enricher struct {
	Pool           *pgxpool.Pool
	Made           store.Store
	MadeLocation   string
	Key            string
	Log            *slog.Logger
	APIBase        string
	ImageBase      string
	HTTPClient     *http.Client
	Now            func() time.Time
	Poll           time.Duration
	Refresh        time.Duration
	FailureBase    time.Duration
	FailureMax     time.Duration
	MinInterval    time.Duration
	RequestTimeout time.Duration

	prepareOnce sync.Once
	client      *tmdbClient
	mu          sync.Mutex
	state       string
	stateReason string
	cooldown    time.Time
}

func (enricher *Enricher) prepare() {
	enricher.prepareOnce.Do(func() {
		if enricher.Log == nil {
			enricher.Log = slog.Default()
		}
		if enricher.APIBase == "" {
			enricher.APIBase = defaultAPIBase
		}
		if enricher.ImageBase == "" {
			enricher.ImageBase = defaultImageBase
		}
		if enricher.Now == nil {
			enricher.Now = time.Now
		}
		if enricher.Poll <= 0 {
			enricher.Poll = 5 * time.Second
		}
		if enricher.Refresh <= 0 {
			enricher.Refresh = 7 * 24 * time.Hour
		}
		if enricher.FailureBase <= 0 {
			enricher.FailureBase = time.Minute
		}
		if enricher.FailureMax <= 0 {
			enricher.FailureMax = 24 * time.Hour
		}
		if enricher.FailureMax < enricher.FailureBase {
			enricher.FailureMax = enricher.FailureBase
		}
		if enricher.MinInterval <= 0 {
			enricher.MinInterval = 250 * time.Millisecond
		}
		if enricher.RequestTimeout <= 0 {
			enricher.RequestTimeout = 10 * time.Second
		}
		httpClient := &http.Client{}
		if enricher.HTTPClient != nil {
			copied := *enricher.HTTPClient
			httpClient = &copied
		}
		httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		enricher.client = &tmdbClient{
			key:         strings.TrimSpace(enricher.Key),
			apiBase:     enricher.APIBase,
			imageBase:   enricher.ImageBase,
			http:        httpClient,
			minInterval: enricher.MinInterval,
			timeout:     enricher.RequestTimeout,
			now:         enricher.Now,
		}
	})
}

func (enricher *Enricher) now() time.Time { return enricher.Now() }

func (enricher *Enricher) stateName() string {
	enricher.mu.Lock()
	defer enricher.mu.Unlock()
	if enricher.state != "" {
		return enricher.state
	}
	if strings.TrimSpace(enricher.Key) == "" {
		return stateDisabled
	}
	return stateEnabled
}

func (enricher *Enricher) setState(state, reason string) {
	enricher.mu.Lock()
	before := enricher.state
	enricher.state = state
	enricher.stateReason = reason
	enricher.mu.Unlock()
	if before == state {
		return
	}
	switch state {
	case stateDisabled:
		enricher.log().Info("metadata enrichment disabled", "reason", "JELLYSCALE_TMDB_API_KEY is not set")
	case stateEnabled:
		enricher.log().Info("metadata enrichment enabled", "provider", "tmdb")
	case stateUnavailable:
		enricher.log().Warn("metadata enrichment unavailable", "reason", reason)
	}
}

func (enricher *Enricher) log() *slog.Logger {
	if enricher.Log != nil {
		return enricher.Log
	}
	return slog.Default()
}

func (enricher *Enricher) setCooldown(at time.Time) {
	enricher.mu.Lock()
	defer enricher.mu.Unlock()
	if at.After(enricher.cooldown) {
		enricher.cooldown = at
	}
}

func (enricher *Enricher) inCooldown(now time.Time) bool {
	enricher.mu.Lock()
	defer enricher.mu.Unlock()
	return now.Before(enricher.cooldown)
}

// Describe implements prometheus.Collector.
func (enricher *Enricher) Describe(ch chan<- *prometheus.Desc) {
	ch <- enrichmentStateDesc
}

// Collect implements prometheus.Collector: one state has value 1, the others 0.
func (enricher *Enricher) Collect(ch chan<- prometheus.Metric) {
	current := enricher.stateName()
	for _, state := range enrichmentStates {
		value := 0.0
		if state == current {
			value = 1
		}
		ch <- prometheus.MustNewConstMetric(enrichmentStateDesc, prometheus.GaugeValue, value, state)
	}
}

// Run enriches due titles until ctx ends. With no key it stays disabled and
// makes no calls.
func (enricher *Enricher) Run(ctx context.Context) {
	enricher.prepare()
	if strings.TrimSpace(enricher.Key) == "" {
		enricher.setState(stateDisabled, "")
		<-ctx.Done()
		return
	}
	enricher.setState(stateEnabled, "")
	for {
		worked, err := enricher.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			enricher.log().Warn("metadata enrichment could not run", "reason", "database-unavailable")
		}
		if worked {
			continue
		}
		if !sleepContext(ctx, enricher.Poll) {
			return
		}
	}
}

func sleepContext(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (enricher *Enricher) runOnce(ctx context.Context) (bool, error) {
	enricher.prepare()
	now := enricher.now()
	if enricher.inCooldown(now) {
		return false, nil
	}
	item, found, err := enricher.nextDue(ctx, now)
	if err != nil || !found {
		return false, err
	}
	return enricher.enrichItem(ctx, item, now)
}

type dueItem struct {
	id, kind, name   string
	year             *int
	showID, showName string
	showYear         *int
	season, episode  *int
}

func (enricher *Enricher) nextDue(ctx context.Context, now time.Time) (dueItem, bool, error) {
	var item dueItem
	err := enricher.Pool.QueryRow(ctx, `SELECT i.id::text, i.kind, i.name, i.year,
			COALESCE(g.id::text, ''), COALESCE(g.name, ''), g.year, i.season, i.episode
		FROM items i
		LEFT JOIN items p ON i.kind = 'episode' AND p.id = i.parent_id
		LEFT JOIN items g ON g.id = p.parent_id
		LEFT JOIN title_enrichment e ON e.item_id = i.id
		WHERE i.hidden_since IS NULL AND i.merged_into IS NULL
			AND (
				i.kind = 'film'
				OR (i.kind = 'episode'
					AND p.id IS NOT NULL AND p.kind = 'season' AND p.hidden_since IS NULL AND p.merged_into IS NULL
					AND g.id IS NOT NULL AND g.kind = 'show' AND g.hidden_since IS NULL AND g.merged_into IS NULL)
			)
			AND (
				e.item_id IS NULL
				OR (e.retry_at IS NOT NULL AND e.retry_at <= $1)
				OR (e.retry_at IS NULL AND (e.next_refresh_at IS NULL OR e.next_refresh_at <= $1))
			)
		ORDER BY i.created, i.id
		LIMIT 1`, now).Scan(&item.id, &item.kind, &item.name, &item.year,
		&item.showID, &item.showName, &item.showYear, &item.season, &item.episode)
	if errors.Is(err, pgx.ErrNoRows) {
		return dueItem{}, false, nil
	}
	if err != nil {
		return dueItem{}, false, err
	}
	return item, true, nil
}

func (enricher *Enricher) enrichItem(ctx context.Context, item dueItem, now time.Time) (bool, error) {
	switch item.kind {
	case kindFilm:
		result, err := enricher.client.movie(ctx, item.name, intValue(item.year))
		if err != nil {
			return enricher.handleFailure(ctx, item.id, err, now)
		}
		if result.NoMatch {
			if err := enricher.saveNoMatch(ctx, item.id, now); err != nil {
				return false, err
			}
			enricher.setState(stateEnabled, "")
			return true, nil
		}
		return enricher.saveResult(ctx, item.id, result, nil, now)
	case kindEpisode:
		if item.season == nil || item.episode == nil {
			if err := enricher.saveNoMatch(ctx, item.id, now); err != nil {
				return false, err
			}
			enricher.setState(stateEnabled, "")
			return true, nil
		}
		show, err := enricher.ensureShow(ctx, item.showID, item.showName, intValue(item.showYear), now)
		if err != nil {
			return enricher.handleFailure(ctx, item.id, err, now)
		}
		if show.ProviderID == nil {
			if err := enricher.saveNoMatch(ctx, item.id, now); err != nil {
				return false, err
			}
			enricher.setState(stateEnabled, "")
			return true, nil
		}
		result, err := enricher.client.episode(ctx, *show.ProviderID, *item.season, *item.episode)
		if err != nil {
			return enricher.handleFailure(ctx, item.id, err, now)
		}
		if result.NoMatch {
			if err := enricher.saveNoMatch(ctx, item.id, now); err != nil {
				return false, err
			}
			enricher.setState(stateEnabled, "")
			return true, nil
		}
		result.Facts = mergeShowFacts(result.Facts, show.Facts)
		var still *stillBytes
		if result.StillPath != "" {
			fetched, err := enricher.client.image(ctx, result.StillPath)
			if err != nil {
				return enricher.handleFailure(ctx, item.id, err, now)
			}
			prepared := fetched.forItem(item.id)
			still = &prepared
		}
		return enricher.saveResult(ctx, item.id, result, still, now)
	}
	return false, nil
}

func intValue(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

func (enricher *Enricher) handleFailure(ctx context.Context, itemID string, err error, now time.Time) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var failed *providerError
	if !errors.As(err, &failed) {
		return false, err
	}
	delay, recordErr := enricher.recordFailure(ctx, itemID, failed.reason, failed.retryAfter, now)
	if recordErr != nil {
		return false, recordErr
	}
	enricher.setCooldown(now.Add(delay))
	enricher.setState(stateUnavailable, failed.reason)
	return false, nil
}

func (enricher *Enricher) ensureShow(ctx context.Context, showID, name string, year int, now time.Time) (providerResult, error) {
	if showID == "" || name == "" {
		return providerResult{NoMatch: true}, nil
	}
	row, exists, err := enricher.readRow(ctx, showID)
	if err != nil {
		return providerResult{}, err
	}
	if exists {
		if row.RetryAt != nil && row.RetryAt.After(now) {
			if row.FetchedAt != nil {
				return providerResult{Facts: row.Facts, ProviderID: row.ProviderID,
					NoMatch: row.ProviderID == nil && factsEmpty(row.Facts)}, nil
			}
			reason := row.LastFailure
			if reason == "" {
				reason = failureUnreachable
			}
			return providerResult{}, &providerError{reason: reason, retryAfter: row.RetryAt.Sub(now)}
		}
		if row.RetryAt == nil && row.NextRefreshAt != nil && row.NextRefreshAt.After(now) {
			return providerResult{Facts: row.Facts, ProviderID: row.ProviderID,
				NoMatch: row.ProviderID == nil && factsEmpty(row.Facts)}, nil
		}
	}
	result, err := enricher.client.show(ctx, name, year)
	if err != nil {
		if ctx.Err() != nil {
			return providerResult{}, ctx.Err()
		}
		var failed *providerError
		if errors.As(err, &failed) {
			if _, recordErr := enricher.recordFailure(ctx, showID, failed.reason, failed.retryAfter, now); recordErr != nil {
				return providerResult{}, recordErr
			}
		}
		return providerResult{}, err
	}
	if result.NoMatch {
		if err := enricher.saveNoMatch(ctx, showID, now); err != nil {
			return providerResult{}, err
		}
		return result, nil
	}
	if _, err := enricher.saveResult(ctx, showID, result, nil, now); err != nil {
		return providerResult{}, err
	}
	return result, nil
}

func (enricher *Enricher) saveResult(ctx context.Context, itemID string, result providerResult, still *stillBytes, now time.Time) (bool, error) {
	if err := enricher.persistResult(ctx, itemID, result.ProviderID, result.Facts, still, now); err != nil {
		var failed *providerError
		if errors.As(err, &failed) {
			return enricher.handleFailure(ctx, itemID, err, now)
		}
		return false, err
	}
	enricher.setState(stateEnabled, "")
	return true, nil
}

func factsEmpty(facts Facts) bool {
	return facts.Description == nil && len(facts.Genres) == 0 && facts.Director == nil &&
		len(facts.Cast) == 0 && facts.Rating == nil && facts.Studio == nil
}

func (enricher *Enricher) saveNoMatch(ctx context.Context, itemID string, now time.Time) error {
	_, err := enricher.Pool.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, fetched_at, next_refresh_at, updated_at)
		VALUES ($1::uuid, 'tmdb', $2, $3, $2)
		ON CONFLICT (item_id) DO UPDATE SET
			fetched_at = EXCLUDED.fetched_at,
			next_refresh_at = EXCLUDED.next_refresh_at,
			failure_count = 0,
			retry_at = NULL,
			last_failure = NULL,
			updated_at = EXCLUDED.updated_at`,
		itemID, now, now.Add(enricher.Refresh))
	return err
}

type enrichmentRow struct {
	ProviderID    *int64
	Facts         Facts
	FetchedAt     *time.Time
	NextRefreshAt *time.Time
	FailureCount  int
	RetryAt       *time.Time
	LastFailure   string
	Still         PictureFile
	StillSHA      string
	StillAt       *time.Time
}

func (enricher *Enricher) readRow(ctx context.Context, itemID string) (enrichmentRow, bool, error) {
	var row enrichmentRow
	var factsText, lastFailure *string
	var location, key, version, sha *string
	err := enricher.Pool.QueryRow(ctx, `SELECT provider_id, facts::text, fetched_at, next_refresh_at,
			failure_count, retry_at, last_failure, still_location, still_key, still_version, still_sha256, still_at
		FROM title_enrichment WHERE item_id = $1::uuid`, itemID).Scan(
		&row.ProviderID, &factsText, &row.FetchedAt, &row.NextRefreshAt,
		&row.FailureCount, &row.RetryAt, &lastFailure, &location, &key, &version, &sha, &row.StillAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return enrichmentRow{}, false, nil
	}
	if err != nil {
		return enrichmentRow{}, false, err
	}
	if lastFailure != nil {
		row.LastFailure = *lastFailure
	}
	if factsText != nil && *factsText != "null" {
		if err := json.Unmarshal([]byte(*factsText), &row.Facts); err != nil {
			return enrichmentRow{}, true, errors.New("stored enrichment facts do not decode")
		}
	}
	if location != nil && key != nil && version != nil {
		row.Still = PictureFile{Location: *location, Key: *key, Version: *version}
	}
	if sha != nil {
		row.StillSHA = *sha
	}
	return row, true, nil
}

func (enricher *Enricher) persistResult(ctx context.Context, itemID string, providerID *int64, facts Facts, still *stillBytes, now time.Time) error {
	var factsValue *string
	if providerID != nil {
		encoded, err := json.Marshal(facts)
		if err != nil {
			return err
		}
		value := string(encoded)
		factsValue = &value
	}
	tx, err := enricher.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext($1))", itemID); err != nil {
		return err
	}
	var oldLocation, oldKey, oldVersion, oldSHA *string
	var oldAt *time.Time
	err = tx.QueryRow(ctx, `SELECT still_location, still_key, still_version, still_sha256, still_at
		FROM title_enrichment WHERE item_id = $1::uuid FOR UPDATE`, itemID).Scan(
		&oldLocation, &oldKey, &oldVersion, &oldSHA, &oldAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	newLocation, newKey, newVersion, newSHA, newAt := oldLocation, oldKey, oldVersion, oldSHA, oldAt
	if still != nil {
		key := still.key
		if oldKey != nil && *oldKey == key && oldVersion != nil && *oldVersion != "" {
			object, statErr := enricher.Made.Stat(ctx, key)
			switch {
			case statErr == nil && object.ETag != "":
				location := enricher.MadeLocation
				if oldLocation != nil {
					location = *oldLocation
				}
				newLocation, newKey, newVersion, newSHA = &location, &key, &object.ETag, &still.sha256
				if oldVersion != nil && *oldVersion == object.ETag && oldAt != nil {
					newAt = oldAt
				} else {
					newAt = &now
				}
			case errors.Is(statErr, store.ErrNotFound):
				version, putErr := putIfAbsent(ctx, enricher.Made, key, still.bytes)
				if putErr != nil {
					return &providerError{reason: failureStore}
				}
				location := enricher.MadeLocation
				newLocation, newKey, newVersion, newSHA, newAt = &location, &key, &version, &still.sha256, &now
			default:
				return &providerError{reason: failureStore}
			}
		} else {
			version, putErr := putIfAbsent(ctx, enricher.Made, key, still.bytes)
			if putErr != nil {
				return &providerError{reason: failureStore}
			}
			location := enricher.MadeLocation
			newLocation, newKey, newVersion, newSHA, newAt = &location, &key, &version, &still.sha256, &now
		}
	}
	_, err = tx.Exec(ctx, `INSERT INTO title_enrichment
			(item_id, provider, provider_id, facts, fetched_at, next_refresh_at, failure_count, retry_at, last_failure,
			 still_location, still_key, still_version, still_sha256, still_at, updated_at)
		VALUES ($1::uuid, 'tmdb', $2, $3::jsonb, $4, $5, 0, NULL, NULL, $6, $7, $8, $9, $10, $4)
		ON CONFLICT (item_id) DO UPDATE SET
			provider = EXCLUDED.provider,
			provider_id = EXCLUDED.provider_id,
			facts = EXCLUDED.facts,
			fetched_at = EXCLUDED.fetched_at,
			next_refresh_at = EXCLUDED.next_refresh_at,
			failure_count = 0,
			retry_at = NULL,
			last_failure = NULL,
			still_location = EXCLUDED.still_location,
			still_key = EXCLUDED.still_key,
			still_version = EXCLUDED.still_version,
			still_sha256 = EXCLUDED.still_sha256,
			still_at = EXCLUDED.still_at,
			updated_at = EXCLUDED.updated_at`,
		itemID, providerID, factsValue, now, now.Add(enricher.Refresh),
		newLocation, newKey, newVersion, newSHA, newAt)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if oldKey != nil && oldLocation != nil && *oldLocation == enricher.MadeLocation &&
		(newKey == nil || *newKey != *oldKey) {
		_ = enricher.Made.Delete(ctx, *oldKey)
	}
	return nil
}

func putIfAbsent(ctx context.Context, files store.Store, key string, body []byte) (string, error) {
	if object, err := files.Stat(ctx, key); err == nil {
		if object.ETag == "" {
			return "", errors.New("made store gave no version")
		}
		return object.ETag, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if err := files.Put(ctx, key, bytes.NewReader(body)); err != nil {
		return "", err
	}
	object, err := files.Stat(ctx, key)
	if err != nil {
		return "", err
	}
	if object.ETag == "" {
		return "", errors.New("made store gave no version")
	}
	return object.ETag, nil
}

func (enricher *Enricher) recordFailure(ctx context.Context, itemID, reason string, retryAfter time.Duration, now time.Time) (time.Duration, error) {
	tx, err := enricher.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `INSERT INTO title_enrichment (item_id, provider, updated_at)
		VALUES ($1::uuid, 'tmdb', $2) ON CONFLICT (item_id) DO NOTHING`, itemID, now); err != nil {
		return 0, err
	}
	var previous int
	if err := tx.QueryRow(ctx, "SELECT failure_count FROM title_enrichment WHERE item_id = $1::uuid FOR UPDATE", itemID).Scan(&previous); err != nil {
		return 0, err
	}
	delay := enricher.FailureBase
	for step := 0; step < previous && delay < enricher.FailureMax; step++ {
		delay *= 2
	}
	if delay > enricher.FailureMax || delay <= 0 {
		delay = enricher.FailureMax
	}
	if retryAfter > delay {
		delay = retryAfter
		if delay > enricher.FailureMax {
			delay = enricher.FailureMax
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE title_enrichment SET failure_count = $2, retry_at = $3,
			last_failure = $4, updated_at = $5 WHERE item_id = $1::uuid`,
		itemID, previous+1, now.Add(delay), reason, now); err != nil {
		return 0, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return delay, nil
}
