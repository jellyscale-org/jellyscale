package collection

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/db"
	"jellyscale/internal/store"
)

const (
	stateDisabled    = "disabled"
	stateEnabled     = "enabled"
	stateUnavailable = "unavailable"

	enrichmentLock = "metadata-enrichment:tmdb"
)

var enrichmentStates = []string{stateDisabled, stateEnabled, stateUnavailable}

var enrichmentStateDesc = prometheus.NewDesc(
	"jellyscale_metadata_enrichment_state",
	"The worker's TMDB metadata enrichment state: 1 for the current state. disabled when JELLYSCALE_TMDB_API_KEY is not set, enabled when it is working, unavailable when the provider is unavailable.",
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
	BackdropBase   string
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
		if enricher.BackdropBase == "" {
			enricher.BackdropBase = defaultBackdropBase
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
			key:          strings.TrimSpace(enricher.Key),
			apiBase:      enricher.APIBase,
			imageBase:    enricher.ImageBase,
			backdropBase: enricher.BackdropBase,
			http:         httpClient,
			minInterval:  enricher.MinInterval,
			timeout:      enricher.RequestTimeout,
			now:          enricher.Now,
		}
		if enricher.Pool != nil {
			enricher.client.sharedReserve = enricher.sharedReserve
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

// Run enriches due titles until ctx ends. One worker at a time holds the
// cluster's session advisory lock; standby workers wait and take it over if the
// leader stops. With no key it stays disabled and makes no calls.
func (enricher *Enricher) Run(ctx context.Context) {
	enricher.prepare()
	if strings.TrimSpace(enricher.Key) == "" {
		enricher.setState(stateDisabled, "")
		<-ctx.Done()
		return
	}
	enricher.setState(stateEnabled, "")
	var lock *db.Lock
	defer func() {
		if lock != nil {
			lock.Release()
		}
	}()
	for {
		if lock == nil {
			acquired, held, err := db.TryLock(ctx, enricher.Pool, enrichmentLock)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				enricher.log().Warn("metadata enrichment could not reach its lock", "reason", "database-unavailable")
				if !sleepContext(ctx, enricher.Poll) {
					return
				}
				continue
			}
			if !held {
				enricher.observeSharedState(ctx)
				if !sleepContext(ctx, enricher.Poll) {
					return
				}
				continue
			}
			lock = acquired
			enricher.observeSharedState(ctx)
			enricher.log().Info("metadata enrichment leads", "provider", "tmdb")
		}
		if err := lock.Conn().Ping(ctx); err != nil {
			lock.Release()
			lock = nil
			if ctx.Err() != nil {
				return
			}
			continue
		}
		worked, err := enricher.runOnceLocked(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			enricher.log().Warn("metadata enrichment could not run", "reason", "database-unavailable")
		}
		if worked {
			continue
		}
		enricher.observeSharedState(ctx)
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

func (enricher *Enricher) observeSharedState(ctx context.Context) {
	if enricher.Pool == nil {
		return
	}
	now := enricher.now()
	var until *time.Time
	var reason *string
	err := enricher.Pool.QueryRow(ctx, `SELECT cooldown_until, last_failure FROM enrichment_provider
		WHERE provider = 'tmdb'`).Scan(&until, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		enricher.setState(stateEnabled, "")
		return
	}
	if err != nil {
		return
	}
	if until != nil && until.After(now) {
		text := failureProvider
		if reason != nil && *reason != "" {
			text = *reason
		}
		enricher.setState(stateUnavailable, text)
		return
	}
	enricher.setState(stateEnabled, "")
}

func (enricher *Enricher) providerCooldown(ctx context.Context) (time.Time, string, error) {
	return readProviderCooldown(ctx, enricher.Pool)
}

func readProviderCooldown(ctx context.Context, pool *pgxpool.Pool) (time.Time, string, error) {
	if pool == nil {
		return time.Time{}, "", nil
	}
	var until *time.Time
	var reason *string
	err := pool.QueryRow(ctx, `SELECT cooldown_until, last_failure FROM enrichment_provider
		WHERE provider = 'tmdb'`).Scan(&until, &reason)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, "", nil
	}
	if err != nil {
		return time.Time{}, "", err
	}
	if until == nil {
		return time.Time{}, "", nil
	}
	text := failureProvider
	if reason != nil && *reason != "" {
		text = *reason
	}
	return *until, text, nil
}

func (enricher *Enricher) runOnce(ctx context.Context) (bool, error) {
	enricher.prepare()
	if strings.TrimSpace(enricher.Key) == "" {
		return false, nil
	}
	if enricher.Pool == nil {
		return enricher.runOnceLocked(ctx)
	}
	lock, held, err := db.TryLock(ctx, enricher.Pool, enrichmentLock)
	if err != nil {
		return false, err
	}
	if !held {
		enricher.observeSharedState(ctx)
		return false, nil
	}
	defer lock.Release()
	return enricher.runOnceLocked(ctx)
}

func (enricher *Enricher) runOnceLocked(ctx context.Context) (bool, error) {
	enricher.prepare()
	now := enricher.now()
	until, reason, err := enricher.providerCooldown(ctx)
	if err != nil {
		return false, err
	}
	if until.After(now) {
		enricher.setState(stateUnavailable, reason)
		return false, nil
	}
	if enricher.inCooldown(now) {
		return false, nil
	}
	enricher.setState(stateEnabled, "")
	item, found, err := enricher.nextDue(ctx, now)
	if err != nil || !found {
		return false, err
	}
	return enricher.enrichItem(ctx, item)
}

func (enricher *Enricher) sharedReserve(ctx context.Context) error {
	return reserveProviderSlot(ctx, enricher.Pool, enricher.now(), enricher.MinInterval, 0)
}

func reserveProviderSlot(ctx context.Context, pool *pgxpool.Pool, now time.Time, minInterval, maxWait time.Duration) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `INSERT INTO enrichment_provider (provider, updated_at)
		VALUES ('tmdb', $1) ON CONFLICT (provider) DO NOTHING`, now); err != nil {
		return err
	}
	var next, cooldown *time.Time
	if err := tx.QueryRow(ctx, `SELECT next_request_at, cooldown_until FROM enrichment_provider
		WHERE provider = 'tmdb' FOR UPDATE`).Scan(&next, &cooldown); err != nil {
		return err
	}
	if cooldown != nil && cooldown.After(now) {
		return &providerError{reason: failureRateLimited, retryAfter: cooldown.Sub(now), local: true}
	}
	at := now
	if next != nil && next.After(at) {
		at = *next
	}
	delay := at.Sub(now)
	if maxWait > 0 && delay > maxWait {
		return &providerError{reason: failureRateLimited, retryAfter: delay, local: true}
	}
	if _, err := tx.Exec(ctx, `UPDATE enrichment_provider SET next_request_at = $1, updated_at = $2
		WHERE provider = 'tmdb'`, at.Add(minInterval), now); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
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

type dueItem struct {
	id, kind, name   string
	year             *int
	tmdbID, imdbID   string
	showID, showName string
	showYear         *int
	showTMDB         string
	showIMDb         string
	showChosenByHand bool
	showProviderID   *int64
	season, episode  *int
	queryFingerprint string
}

const manualEpisodeFingerprintSQL = `encode(sha256(convert_to(
	concat_ws(chr(31), 'manual-ep', g.id::text, ge.provider_id::text,
		COALESCE(i.season::text, ''), COALESCE(i.episode::text, '')),
'UTF8')), 'hex')`

const localFingerprintSQL = `CASE
	WHEN i.kind = 'episode' AND COALESCE(ge.chosen_by_hand, false) AND ge.provider_id IS NOT NULL AND ge.provider_id > 0
		THEN ` + manualEpisodeFingerprintSQL + `
	ELSE encode(sha256(convert_to(
		concat_ws(chr(31),
			i.kind, i.name, COALESCE(i.year::text, ''),
			CASE WHEN i.kind = 'episode' THEN COALESCE(g.name, '') ELSE '' END,
			CASE WHEN i.kind = 'episode' THEN COALESCE(g.year::text, '') ELSE '' END,
			CASE WHEN i.kind = 'episode' THEN COALESCE(i.season::text, '') ELSE '' END,
			CASE WHEN i.kind = 'episode' THEN COALESCE(i.episode::text, '') ELSE '' END
		) || CASE
			WHEN i.kind = 'episode' AND (COALESCE(g.tmdb_id, '') <> '' OR COALESCE(g.imdb_id, '') <> '')
				THEN chr(31) || COALESCE(g.tmdb_id, '') || chr(31) || COALESCE(g.imdb_id, '')
			WHEN i.kind <> 'episode' AND (COALESCE(i.tmdb_id, '') <> '' OR COALESCE(i.imdb_id, '') <> '')
				THEN chr(31) || COALESCE(i.tmdb_id, '') || chr(31) || COALESCE(i.imdb_id, '')
			ELSE ''
		END,
	'UTF8')), 'hex')
END`

func manualEpisodeFingerprint(showID string, showProviderID int64, season, episode *int) string {
	parts := []string{"manual-ep", showID, strconv.FormatInt(showProviderID, 10), intText(season), intText(episode)}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
	return hex.EncodeToString(sum[:])
}

func intText(value *int) string {
	if value == nil {
		return ""
	}
	return strconv.Itoa(*value)
}

func queryFingerprint(kind, name string, year *int, showName string, showYear *int, season, episode *int, tmdbID, imdbID string) string {
	if kind != kindEpisode {
		showName, showYear, season, episode = "", nil, nil, nil
	}
	parts := []string{kind, name, intText(year), showName, intText(showYear), intText(season), intText(episode)}
	if tmdbID != "" || imdbID != "" {
		parts = append(parts, tmdbID, imdbID)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x1f")))
	return hex.EncodeToString(sum[:])
}

func (enricher *Enricher) nextDue(ctx context.Context, now time.Time) (dueItem, bool, error) {
	var item dueItem
	err := enricher.Pool.QueryRow(ctx, `WITH candidates AS (
			SELECT i.id, i.kind, i.name, i.year, i.created,
				COALESCE(i.tmdb_id, '') AS tmdb_id, COALESCE(i.imdb_id, '') AS imdb_id,
				COALESCE(g.id::text, '') AS show_id, COALESCE(g.name, '') AS show_name, g.year AS show_year,
				COALESCE(g.tmdb_id, '') AS show_tmdb_id, COALESCE(g.imdb_id, '') AS show_imdb_id,
				COALESCE(ge.chosen_by_hand, false) AS show_chosen_by_hand, ge.provider_id AS show_provider_id,
				ge.clash_info AS show_clash_info,
				i.season, i.episode,
				`+localFingerprintSQL+` AS fingerprint,
				e.item_id IS NOT NULL AS tried,
				COALESCE(e.chosen_by_hand, false) AS chosen_by_hand,
				e.provider_id, e.clash_info,
				e.retry_at, e.next_refresh_at, e.failure_count, e.query_fingerprint
			FROM items i
			LEFT JOIN items p ON i.kind = 'episode' AND p.id = i.parent_id
			LEFT JOIN items g ON g.id = p.parent_id
			LEFT JOIN title_enrichment ge ON ge.item_id = g.id
			LEFT JOIN title_enrichment e ON e.item_id = i.id
			WHERE i.hidden_since IS NULL AND i.merged_into IS NULL
				AND (
					i.kind = 'film'
					OR (i.kind = 'episode'
						AND p.id IS NOT NULL AND p.kind = 'season' AND p.hidden_since IS NULL AND p.merged_into IS NULL
						AND g.id IS NOT NULL AND g.kind = 'show' AND g.hidden_since IS NULL AND g.merged_into IS NULL)
				)
		)
		SELECT id::text, kind, name, year, tmdb_id, imdb_id, show_id, show_name, show_year, show_tmdb_id, show_imdb_id,
			show_chosen_by_hand, show_provider_id, season, episode, fingerprint
		FROM candidates
		WHERE NOT tried
			OR (retry_at IS NOT NULL AND retry_at <= $1)
			OR (retry_at IS NULL AND (
				next_refresh_at IS NULL OR next_refresh_at <= $1
				OR (NOT chosen_by_hand AND query_fingerprint IS DISTINCT FROM fingerprint)
				OR (kind = 'film' AND chosen_by_hand AND (tmdb_id <> '' OR imdb_id <> '') AND provider_id IS NOT NULL AND provider_id > 0
					AND (clash_info IS NULL
						OR (clash_info->>'forProviderId') IS DISTINCT FROM provider_id::text
						OR COALESCE(clash_info->>'forTmdbId', '') IS DISTINCT FROM tmdb_id
						OR COALESCE(clash_info->>'forImdbId', '') IS DISTINCT FROM imdb_id))
				OR (kind = 'episode' AND show_chosen_by_hand AND (show_tmdb_id <> '' OR show_imdb_id <> '') AND show_provider_id IS NOT NULL AND show_provider_id > 0
					AND (show_clash_info IS NULL
						OR (show_clash_info->>'forProviderId') IS DISTINCT FROM show_provider_id::text
						OR COALESCE(show_clash_info->>'forTmdbId', '') IS DISTINCT FROM show_tmdb_id
						OR COALESCE(show_clash_info->>'forImdbId', '') IS DISTINCT FROM show_imdb_id))
			))
		ORDER BY
			CASE WHEN NOT tried OR retry_at IS NULL THEN 0 ELSE 1 END,
			CASE WHEN tried AND retry_at IS NOT NULL THEN retry_at END ASC NULLS LAST,
			CASE WHEN tried AND retry_at IS NOT NULL THEN failure_count END ASC NULLS LAST,
			created, id
		LIMIT 1`, now).Scan(&item.id, &item.kind, &item.name, &item.year, &item.tmdbID, &item.imdbID,
		&item.showID, &item.showName, &item.showYear, &item.showTMDB, &item.showIMDb,
		&item.showChosenByHand, &item.showProviderID, &item.season, &item.episode, &item.queryFingerprint)
	if errors.Is(err, pgx.ErrNoRows) {
		return dueItem{}, false, nil
	}
	if err != nil {
		return dueItem{}, false, err
	}
	return item, true, nil
}

func (enricher *Enricher) enrichItem(ctx context.Context, item dueItem) (bool, error) {
	switch item.kind {
	case kindFilm:
		existing, exists, err := enricher.readRow(ctx, item.id)
		if err != nil {
			return false, err
		}
		if exists && existing.ChosenByHand && existing.ProviderID != nil && *existing.ProviderID > 0 {
			return enricher.refreshManualFilm(ctx, item, existing)
		}
		result, err := enricher.client.movieFor(ctx, item.name, intValue(item.year), item.tmdbID, item.imdbID)
		if err != nil {
			return enricher.handleFailure(ctx, item.id, err)
		}
		if result.Conflict {
			enricher.logIDNotice(item.id, item.tmdbID, item.imdbID, result.Reason, true)
			if exists && existing.ProviderID != nil && *existing.ProviderID > 0 {
				refreshed, refreshErr := enricher.client.movieByID(ctx, *existing.ProviderID)
				if refreshErr != nil {
					return enricher.handleFailure(ctx, item.id, refreshErr)
				}
				if !refreshed.NoMatch {
					if picErr := enricher.syncPictures(ctx, item.id, refreshed, false); picErr != nil {
						return enricher.handleFailure(ctx, item.id, picErr)
					}
					refreshed.Notice = result.Reason
					return enricher.saveResult(ctx, item.id, refreshed, nil, item.queryFingerprint)
				}
			}
			if err := enricher.saveIDNotice(ctx, item.id, item.queryFingerprint, enricher.now(), result.Reason); err != nil {
				return false, err
			}
			enricher.setState(stateEnabled, "")
			return true, nil
		}
		if result.NoMatch {
			if result.Reason != "" {
				enricher.logIDNotice(item.id, item.tmdbID, item.imdbID, result.Reason, false)
			}
			if err := enricher.saveNoMatchWithReason(ctx, item.id, item.queryFingerprint, enricher.now(), result.Reason); err != nil {
				return false, err
			}
			enricher.setState(stateEnabled, "")
			return true, nil
		}
		recordChanged := exists && existing.ProviderID != nil && result.ProviderID != nil && *existing.ProviderID != *result.ProviderID
		if err := enricher.syncPictures(ctx, item.id, result, recordChanged); err != nil {
			return enricher.handleFailure(ctx, item.id, err)
		}
		return enricher.saveResult(ctx, item.id, result, nil, item.queryFingerprint)
	case kindEpisode:
		if item.season == nil || item.episode == nil {
			if err := enricher.saveNoMatch(ctx, item.id, item.queryFingerprint, enricher.now()); err != nil {
				return false, err
			}
			enricher.setState(stateEnabled, "")
			return true, nil
		}
		show, err := enricher.ensureShow(ctx, item.showID, item.showName, intValue(item.showYear), item.showTMDB, item.showIMDb)
		if err != nil {
			return enricher.handleFailure(ctx, item.id, err)
		}
		if show.Conflict {
			if err := enricher.saveIDNotice(ctx, item.id, item.queryFingerprint, enricher.now(), show.Reason); err != nil {
				return false, err
			}
			enricher.setState(stateEnabled, "")
			return true, nil
		}
		if show.ProviderID == nil {
			if err := enricher.saveNoMatchWithReason(ctx, item.id, item.queryFingerprint, enricher.now(), show.Reason); err != nil {
				return false, err
			}
			enricher.setState(stateEnabled, "")
			return true, nil
		}
		fingerprint := item.queryFingerprint
		if item.showChosenByHand && *show.ProviderID > 0 {
			fingerprint = manualEpisodeFingerprint(item.showID, *show.ProviderID, item.season, item.episode)
		}
		result, err := enricher.client.episode(ctx, *show.ProviderID, *item.season, *item.episode)
		if err != nil {
			return enricher.handleFailure(ctx, item.id, err)
		}
		if result.NoMatch {
			if err := enricher.saveNoMatch(ctx, item.id, fingerprint, enricher.now()); err != nil {
				return false, err
			}
			enricher.setState(stateEnabled, "")
			return true, nil
		}
		result.Facts = mergeShowFacts(result.Facts, show.Facts)
		result.Notice = show.Notice
		var still *stillBytes
		if result.StillPath != "" {
			fetched, imageErr := enricher.client.image(ctx, result.StillPath)
			switch {
			case imageErr == nil:
				prepared := fetched.forItem(item.id)
				still = &prepared
			case imageUnavailable(imageErr):
				enricher.log().Warn("an episode still is unavailable; its facts are kept", "item_id", item.id, "reason", imageErr.Error())
			default:
				return enricher.handleFailure(ctx, item.id, imageErr)
			}
		}
		return enricher.saveResult(ctx, item.id, result, still, fingerprint)
	}
	return false, nil
}

// refreshManualFilm refreshes a manually matched film strictly by its chosen
// provider ID, never replacing it with an automatic or file-ID match. It also
// keeps clash_info current when file/folder IDs change.
func (enricher *Enricher) refreshManualFilm(ctx context.Context, item dueItem, existing enrichmentRow) (bool, error) {
	chosenID := *existing.ProviderID
	now := enricher.now()
	needsRefresh := existing.RetryAt != nil && !existing.RetryAt.After(now) ||
		(existing.RetryAt == nil && (existing.NextRefreshAt == nil || !existing.NextRefreshAt.After(now)))
	clash := existing.ClashInfo
	if clashNeedsRefresh(clash, chosenID, item.tmdbID, item.imdbID) {
		clash = resolveClash(ctx, enricher.client, false, chosenID, item.tmdbID, item.imdbID, nil)
	}
	if !needsRefresh {
		if err := enricher.updateClashInfo(ctx, item.id, existing.MatchRevision, clash, now); err != nil {
			return false, err
		}
		enricher.setState(stateEnabled, "")
		return true, nil
	}
	result, err := enricher.client.movieByID(ctx, chosenID)
	if err != nil {
		return enricher.handleFailure(ctx, item.id, err)
	}
	if result.NoMatch {
		// Keep the administrator's chosen match locked even if the provider no longer returns it.
		enricher.log().Warn("provider did not return the manually chosen film record; keeping the manual match", "item_id", item.id, "provider_id", chosenID)
		if err := enricher.touchManualRefresh(ctx, item.id, existing.MatchRevision, clash, now); err != nil {
			return false, err
		}
		enricher.setState(stateEnabled, "")
		return true, nil
	}
	if err := enricher.syncPictures(ctx, item.id, result, false); err != nil {
		return enricher.handleFailure(ctx, item.id, err)
	}
	if err := enricher.persistManualRefresh(ctx, item.id, existing.MatchRevision, result.Facts, clash, now); err != nil {
		return false, err
	}
	enricher.setState(stateEnabled, "")
	return true, nil
}

func imageUnavailable(err error) bool {
	if isNotFound(err) {
		return true
	}
	var failed *providerError
	return errors.As(err, &failed) && failed.reason == failureBadResponse
}

func intValue(value *int) int {
	if value == nil {
		return 0
	}
	return *value
}

func providerWideFailure(reason string) bool {
	switch reason {
	case failureRejected, failureRateLimited, failureProvider, failureTimeout, failureUnreachable:
		return true
	}
	return false
}

func (enricher *Enricher) handleFailure(ctx context.Context, itemID string, err error) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	var failed *providerError
	if !errors.As(err, &failed) {
		return false, err
	}
	if failed.local {
		enricher.setState(stateUnavailable, failed.reason)
		return false, nil
	}
	now := enricher.now()
	delay, recordErr := enricher.recordFailure(ctx, itemID, failed.reason, failed.retryAfter, now)
	if recordErr != nil {
		return false, recordErr
	}
	if !providerWideFailure(failed.reason) {
		enricher.setState(stateEnabled, "")
		return false, nil
	}
	if err := enricher.setProviderCooldown(ctx, failed.reason, now.Add(delay), now); err != nil {
		return false, err
	}
	enricher.setCooldown(now.Add(delay))
	enricher.setState(stateUnavailable, failed.reason)
	return false, nil
}

func (enricher *Enricher) setProviderCooldown(ctx context.Context, reason string, until, now time.Time) error {
	return writeProviderCooldown(ctx, enricher.Pool, reason, until, now)
}

func writeProviderCooldown(ctx context.Context, pool *pgxpool.Pool, reason string, until, now time.Time) error {
	_, err := pool.Exec(ctx, `INSERT INTO enrichment_provider
			(provider, cooldown_until, last_failure, updated_at)
		VALUES ('tmdb', $1, $2, $3)
		ON CONFLICT (provider) DO UPDATE SET
			cooldown_until = GREATEST(COALESCE(enrichment_provider.cooldown_until, $1), $1),
			last_failure = CASE WHEN $1 >= COALESCE(enrichment_provider.cooldown_until, $1)
				THEN $2 ELSE enrichment_provider.last_failure END,
			updated_at = $3`,
		until, reason, now)
	return err
}

func idReason(lastFailure string) string {
	if isUnknownIDReason(lastFailure) || lastFailure == failureConflictingIDs {
		return lastFailure
	}
	return ""
}

func (enricher *Enricher) logIDNotice(itemID, tmdbID, imdbID, reason string, kept bool) {
	msg := "provider does not know the named identifier; the title stays playable"
	if reason == failureConflictingIDs {
		msg = "named identifiers point to different provider records; keeping the current match"
	} else if kept {
		msg = "a named identifier is unknown to the provider; keeping the current match"
	}
	enricher.log().Warn(msg, "item_id", itemID, "tmdb_id", tmdbID, "imdb_id", imdbID, "reason", reason)
}

func (enricher *Enricher) ensureShow(ctx context.Context, showID, name string, year int, tmdbID, imdbID string) (providerResult, error) {
	if showID == "" || (name == "" && tmdbID == "" && imdbID == "") {
		return providerResult{NoMatch: true}, nil
	}
	var yearValue *int
	if year != 0 {
		yearValue = &year
	}
	fingerprint := queryFingerprint(kindShow, name, yearValue, "", nil, nil, nil, tmdbID, imdbID)
	now := enricher.now()
	row, exists, err := enricher.readRow(ctx, showID)
	if err != nil {
		return providerResult{}, err
	}
	if exists && row.ChosenByHand && row.ProviderID != nil && *row.ProviderID > 0 {
		chosenID := *row.ProviderID
		clash := row.ClashInfo
		if clashNeedsRefresh(clash, chosenID, tmdbID, imdbID) {
			clash = resolveClash(ctx, enricher.client, true, chosenID, tmdbID, imdbID, nil)
		}
		needsRefresh := (row.RetryAt != nil && !row.RetryAt.After(now)) ||
			(row.RetryAt == nil && (row.NextRefreshAt == nil || !row.NextRefreshAt.After(now)))
		if !needsRefresh {
			if clashNeedsRefresh(row.ClashInfo, chosenID, tmdbID, imdbID) {
				if err := enricher.updateClashInfo(ctx, showID, row.MatchRevision, clash, now); err != nil {
					return providerResult{}, err
				}
			}
			return providerResult{Facts: row.Facts, ProviderID: row.ProviderID}, nil
		}
		result, err := enricher.client.showByID(ctx, chosenID)
		if err == nil && !result.NoMatch {
			err = enricher.syncPictures(ctx, showID, result, false)
		}
		if err != nil {
			if ctx.Err() != nil {
				return providerResult{}, ctx.Err()
			}
			var failed *providerError
			if errors.As(err, &failed) && !failed.local {
				if _, recordErr := enricher.recordFailure(ctx, showID, failed.reason, failed.retryAfter, enricher.now()); recordErr != nil {
					return providerResult{}, recordErr
				}
			}
			return providerResult{}, err
		}
		if result.NoMatch {
			enricher.log().Warn("provider did not return the manually chosen show record; keeping the manual match", "item_id", showID, "provider_id", chosenID)
			if err := enricher.touchManualRefresh(ctx, showID, row.MatchRevision, clash, enricher.now()); err != nil {
				return providerResult{}, err
			}
			return providerResult{Facts: row.Facts, ProviderID: row.ProviderID}, nil
		}
		if err := enricher.persistManualRefresh(ctx, showID, row.MatchRevision, result.Facts, clash, enricher.now()); err != nil {
			return providerResult{}, err
		}
		return result, nil
	}
	if exists {
		changed := row.QueryFingerprint != fingerprint
		if !changed && row.RetryAt != nil && row.RetryAt.After(now) {
			if row.FetchedAt != nil {
				return providerResult{Facts: row.Facts, ProviderID: row.ProviderID,
					NoMatch: row.ProviderID == nil && factsEmpty(row.Facts), Reason: idReason(row.LastFailure), Notice: idReason(row.LastFailure)}, nil
			}
			reason := row.LastFailure
			if reason == "" {
				reason = failureUnreachable
			}
			return providerResult{}, &providerError{reason: reason, retryAfter: row.RetryAt.Sub(now)}
		}
		if !changed && row.RetryAt == nil && row.NextRefreshAt != nil && row.NextRefreshAt.After(now) {
			notice := idReason(row.LastFailure)
			if notice != "" && row.ProviderID == nil {
				return providerResult{Conflict: notice == failureConflictingIDs, NoMatch: notice != failureConflictingIDs, Reason: notice}, nil
			}
			return providerResult{Facts: row.Facts, ProviderID: row.ProviderID,
				NoMatch: row.ProviderID == nil && factsEmpty(row.Facts), Reason: notice, Notice: notice}, nil
		}
		if changed && row.RetryAt != nil && row.RetryAt.After(now) {
			reason := row.LastFailure
			if reason == "" {
				reason = failureUnreachable
			}
			return providerResult{}, &providerError{reason: reason, retryAfter: row.RetryAt.Sub(now)}
		}
	}
	result, err := enricher.client.showFor(ctx, name, year, tmdbID, imdbID)
	if err == nil && !result.NoMatch && !result.Conflict {
		recordChanged := exists && row.ProviderID != nil && result.ProviderID != nil && *row.ProviderID != *result.ProviderID
		err = enricher.syncPictures(ctx, showID, result, recordChanged)
	}
	if err != nil {
		if ctx.Err() != nil {
			return providerResult{}, ctx.Err()
		}
		var failed *providerError
		if errors.As(err, &failed) && !failed.local {
			if _, recordErr := enricher.recordFailure(ctx, showID, failed.reason, failed.retryAfter, enricher.now()); recordErr != nil {
				return providerResult{}, recordErr
			}
		}
		return providerResult{}, err
	}
	if result.Conflict {
		enricher.logIDNotice(showID, tmdbID, imdbID, result.Reason, true)
		if exists && row.ProviderID != nil && *row.ProviderID > 0 {
			refreshed, refreshErr := enricher.client.showByID(ctx, *row.ProviderID)
			if refreshErr == nil && !refreshed.NoMatch {
				if picErr := enricher.syncPictures(ctx, showID, refreshed, false); picErr != nil {
					return providerResult{}, picErr
				}
				if err := enricher.persistResultWithNotice(ctx, showID, refreshed.ProviderID, refreshed.Facts, nil, fingerprint, result.Reason); err != nil {
					return providerResult{}, err
				}
				refreshed.Notice = result.Reason
				return refreshed, nil
			}
			if refreshErr != nil {
				if ctx.Err() != nil {
					return providerResult{}, ctx.Err()
				}
				var failed *providerError
				if errors.As(refreshErr, &failed) && !failed.local {
					if _, recordErr := enricher.recordFailure(ctx, showID, failed.reason, failed.retryAfter, enricher.now()); recordErr != nil {
						return providerResult{}, recordErr
					}
				}
				return providerResult{}, refreshErr
			}
		}
		if err := enricher.saveIDNotice(ctx, showID, fingerprint, enricher.now(), result.Reason); err != nil {
			return providerResult{}, err
		}
		return result, nil
	}
	if result.NoMatch {
		if result.Reason != "" {
			enricher.logIDNotice(showID, tmdbID, imdbID, result.Reason, false)
		}
		if err := enricher.saveNoMatchWithReason(ctx, showID, fingerprint, enricher.now(), result.Reason); err != nil {
			return providerResult{}, err
		}
		return result, nil
	}
	if err := enricher.persistResultWithNotice(ctx, showID, result.ProviderID, result.Facts, nil, fingerprint, ""); err != nil {
		return providerResult{}, err
	}
	return result, nil
}

func (enricher *Enricher) saveResult(ctx context.Context, itemID string, result providerResult, still *stillBytes, fingerprint string) (bool, error) {
	if err := enricher.persistResultWithNotice(ctx, itemID, result.ProviderID, result.Facts, still, fingerprint, result.Notice); err != nil {
		var failed *providerError
		if errors.As(err, &failed) {
			return enricher.handleFailure(ctx, itemID, err)
		}
		return false, err
	}
	enricher.setState(stateEnabled, "")
	return true, nil
}

func factsEmpty(facts Facts) bool {
	return facts.Title == nil && facts.OriginalTitle == nil && facts.Year == nil && facts.RuntimeMs == nil &&
		facts.Description == nil && len(facts.Genres) == 0 && facts.Director == nil &&
		facts.Creator == nil && len(facts.Cast) == 0 && facts.Rating == nil && facts.Studio == nil &&
		facts.OriginalLanguage == nil
}

func (enricher *Enricher) saveIDNotice(ctx context.Context, itemID, fingerprint string, now time.Time, reason string) error {
	var reasonValue *string
	if reason != "" {
		reasonValue = &reason
	}
	_, err := enricher.Pool.Exec(ctx, `INSERT INTO title_enrichment
			(item_id, provider, query_fingerprint, fetched_at, next_refresh_at, failure_count, retry_at, last_failure, updated_at)
		VALUES ($1::uuid, 'tmdb', $2, $3, $4, 0, NULL, $5, $3)
		ON CONFLICT (item_id) DO UPDATE SET
			query_fingerprint = EXCLUDED.query_fingerprint,
			next_refresh_at = EXCLUDED.next_refresh_at,
			failure_count = 0,
			retry_at = NULL,
			last_failure = EXCLUDED.last_failure,
			updated_at = EXCLUDED.updated_at
		WHERE NOT title_enrichment.chosen_by_hand`,
		itemID, fingerprint, now, now.Add(enricher.Refresh), reasonValue)
	return err
}

func (enricher *Enricher) saveNoMatch(ctx context.Context, itemID, fingerprint string, now time.Time) error {
	return enricher.saveNoMatchWithReason(ctx, itemID, fingerprint, now, "")
}

func (enricher *Enricher) saveNoMatchWithReason(ctx context.Context, itemID, fingerprint string, now time.Time, reason string) error {
	var reasonValue *string
	if reason != "" {
		reasonValue = &reason
	}
	tx, err := enricher.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('enrichment:' || $1::uuid::text, 0))`, itemID); err != nil {
		return err
	}
	var oldFingerprint, oldLocation, oldKey *string
	var oldChosenByHand bool
	err = tx.QueryRow(ctx, `SELECT query_fingerprint, still_location, still_key, chosen_by_hand
		FROM title_enrichment WHERE item_id = $1::uuid FOR UPDATE`, itemID).Scan(&oldFingerprint, &oldLocation, &oldKey, &oldChosenByHand)
	if oldChosenByHand {
		return nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		if _, err := tx.Exec(ctx, `INSERT INTO title_enrichment
				(item_id, provider, query_fingerprint, fetched_at, next_refresh_at, last_failure, updated_at)
			VALUES ($1::uuid, 'tmdb', $2, $3, $4, $5, $3)`,
			itemID, fingerprint, now, now.Add(enricher.Refresh), reasonValue); err != nil {
			return err
		}
		// A title with no row can still have pictures: a worker stopped after saving them and before recording the title.
		retiredPictures, err := retirePictures(ctx, tx, itemID)
		if err != nil {
			return err
		}
		if err := tx.Commit(ctx); err != nil {
			return err
		}
		for _, key := range retiredPictures {
			enricher.deleteRetiredObject(ctx, key)
		}
		return nil
	}
	if err != nil {
		return err
	}
	cleared := oldFingerprint == nil || *oldFingerprint != fingerprint
	if cleared {
		_, err = tx.Exec(ctx, `UPDATE title_enrichment SET
				query_fingerprint = $2, provider_id = NULL, facts = NULL,
				fetched_at = $3, next_refresh_at = $4, failure_count = 0, retry_at = NULL,
				last_failure = $5, still_location = NULL, still_key = NULL, still_version = NULL,
				still_sha256 = NULL, still_at = NULL, updated_at = $3
			WHERE item_id = $1::uuid`, itemID, fingerprint, now, now.Add(enricher.Refresh), reasonValue)
	} else {
		_, err = tx.Exec(ctx, `UPDATE title_enrichment SET
				query_fingerprint = $2, fetched_at = $3, next_refresh_at = $4,
				failure_count = 0, retry_at = NULL, last_failure = $5, updated_at = $3
			WHERE item_id = $1::uuid`, itemID, fingerprint, now, now.Add(enricher.Refresh), reasonValue)
	}
	if err != nil {
		return err
	}
	var retiredPictures []string
	if cleared {
		if retiredPictures, err = retirePictures(ctx, tx, itemID); err != nil {
			return err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if cleared && oldKey != nil {
		enricher.deleteRetiredObject(ctx, *oldKey)
	}
	for _, key := range retiredPictures {
		enricher.deleteRetiredObject(ctx, key)
	}
	return nil
}

type enrichmentRow struct {
	ProviderID       *int64
	QueryFingerprint string
	Facts            Facts
	FetchedAt        *time.Time
	NextRefreshAt    *time.Time
	FailureCount     int
	RetryAt          *time.Time
	LastFailure      string
	Still            PictureFile
	StillSHA         string
	StillAt          *time.Time
	ChosenByHand     bool
	MatchRevision    int64
	ClashInfo        *storedClash
}

func (enricher *Enricher) readRow(ctx context.Context, itemID string) (enrichmentRow, bool, error) {
	var row enrichmentRow
	var factsText, lastFailure, fingerprint, clashText *string
	var location, key, version, sha *string
	err := enricher.Pool.QueryRow(ctx, `SELECT provider_id, query_fingerprint, facts::text, fetched_at, next_refresh_at,
			failure_count, retry_at, last_failure, still_location, still_key, still_version, still_sha256, still_at,
			chosen_by_hand, match_revision, clash_info::text
		FROM title_enrichment WHERE item_id = $1::uuid`, itemID).Scan(
		&row.ProviderID, &fingerprint, &factsText, &row.FetchedAt, &row.NextRefreshAt,
		&row.FailureCount, &row.RetryAt, &lastFailure, &location, &key, &version, &sha, &row.StillAt,
		&row.ChosenByHand, &row.MatchRevision, &clashText)
	if errors.Is(err, pgx.ErrNoRows) {
		return enrichmentRow{}, false, nil
	}
	if err != nil {
		return enrichmentRow{}, false, err
	}
	if fingerprint != nil {
		row.QueryFingerprint = *fingerprint
	}
	if lastFailure != nil {
		row.LastFailure = *lastFailure
	}
	if factsText != nil && *factsText != "null" {
		if err := json.Unmarshal([]byte(*factsText), &row.Facts); err != nil {
			return enrichmentRow{}, true, errors.New("stored enrichment facts do not decode")
		}
	}
	if clashText != nil && *clashText != "null" {
		var clash storedClash
		if err := json.Unmarshal([]byte(*clashText), &clash); err == nil {
			row.ClashInfo = &clash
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

func (enricher *Enricher) persistManualRefresh(ctx context.Context, itemID string, expectedRevision int64, facts Facts, clash *storedClash, now time.Time) error {
	encoded, err := json.Marshal(facts)
	if err != nil {
		return err
	}
	clashJSON, err := marshalClash(clash)
	if err != nil {
		return err
	}
	_, err = enricher.Pool.Exec(ctx, `UPDATE title_enrichment SET
			facts = $3::jsonb, clash_info = $4::jsonb,
			fetched_at = $5, next_refresh_at = $6,
			failure_count = 0, retry_at = NULL, last_failure = NULL, updated_at = $5
		WHERE item_id = $1::uuid AND chosen_by_hand AND match_revision = $2`,
		itemID, expectedRevision, string(encoded), clashJSON, now, now.Add(enricher.Refresh))
	return err
}

func (enricher *Enricher) touchManualRefresh(ctx context.Context, itemID string, expectedRevision int64, clash *storedClash, now time.Time) error {
	clashJSON, err := marshalClash(clash)
	if err != nil {
		return err
	}
	_, err = enricher.Pool.Exec(ctx, `UPDATE title_enrichment SET
			clash_info = $3::jsonb,
			fetched_at = $4, next_refresh_at = $5,
			failure_count = 0, retry_at = NULL, last_failure = NULL, updated_at = $4
		WHERE item_id = $1::uuid AND chosen_by_hand AND match_revision = $2`,
		itemID, expectedRevision, clashJSON, now, now.Add(enricher.Refresh))
	return err
}

func (enricher *Enricher) updateClashInfo(ctx context.Context, itemID string, expectedRevision int64, clash *storedClash, now time.Time) error {
	clashJSON, err := marshalClash(clash)
	if err != nil {
		return err
	}
	_, err = enricher.Pool.Exec(ctx, `UPDATE title_enrichment SET
			clash_info = $3::jsonb, updated_at = $4
		WHERE item_id = $1::uuid AND chosen_by_hand AND match_revision = $2`,
		itemID, expectedRevision, clashJSON, now)
	return err
}

func (enricher *Enricher) deleteRetiredObject(ctx context.Context, key string) {
	deleteRetiredObject(ctx, enricher.Made, enricher.log(), key)
}

func deleteRetiredObject(ctx context.Context, made store.Store, log *slog.Logger, key string) {
	if made == nil || key == "" {
		return
	}
	if err := made.Delete(ctx, key); err != nil && !errors.Is(err, store.ErrNotFound) {
		if log == nil {
			log = slog.Default()
		}
		log.Warn("a retired made object could not be deleted", "key", key, "error", err)
	}
}

// lockAssetShared holds the shared asset lock of one item on a pooled
// connection, outside any transaction, so the sweep cannot delete a still
// between its Put and the commit that names it.
func (enricher *Enricher) lockAssetShared(ctx context.Context, itemID string) (*pgxpool.Conn, error) {
	return lockAssetShared(ctx, enricher.Pool, itemID)
}

func lockAssetShared(ctx context.Context, pool *pgxpool.Pool, itemID string) (*pgxpool.Conn, error) {
	conn, err := pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock_shared(hashtextextended($1, 0))", "asset:"+itemID); err != nil {
		conn.Release()
		return nil, err
	}
	return conn, nil
}

// unlockAssetShared releases the connection with no session lock held; one that
// cannot unlock is closed, which releases it.
func unlockAssetShared(ctx context.Context, conn *pgxpool.Conn) {
	ctx = context.WithoutCancel(ctx)
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_unlock_all()"); err != nil {
		conn.Conn().Close(ctx) //nolint:errcheck
	}
	conn.Release()
}

func (enricher *Enricher) persistResult(ctx context.Context, itemID string, providerID *int64, facts Facts, still *stillBytes, fingerprint string) error {
	return enricher.persistResultWithNotice(ctx, itemID, providerID, facts, still, fingerprint, "")
}

func (enricher *Enricher) persistResultWithNotice(ctx context.Context, itemID string, providerID *int64, facts Facts, still *stillBytes, fingerprint, notice string) error {
	var noticeValue *string
	if notice != "" {
		noticeValue = &notice
	}
	var factsValue *string
	if providerID != nil || !factsEmpty(facts) {
		encoded, err := json.Marshal(facts)
		if err != nil {
			return err
		}
		value := string(encoded)
		factsValue = &value
	}
	var lockConn *pgxpool.Conn
	if still != nil {
		conn, err := enricher.lockAssetShared(ctx, itemID)
		if err != nil {
			return err
		}
		lockConn = conn
		defer func() {
			if lockConn != nil {
				unlockAssetShared(ctx, lockConn)
			}
		}()
		if err := ensureObject(ctx, enricher.Made, still.key, still.bytes); err != nil {
			return &providerError{reason: failureStore}
		}
	}
	now := enricher.now()
	tx, err := enricher.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('enrichment:' || $1::uuid::text, 0))", itemID); err != nil {
		return err
	}
	var oldFingerprint, oldLocation, oldKey, oldVersion, oldSHA *string
	var oldAt *time.Time
	var oldChosenByHand bool
	err = tx.QueryRow(ctx, `SELECT query_fingerprint, still_location, still_key, still_version, still_sha256, still_at, chosen_by_hand
		FROM title_enrichment WHERE item_id = $1::uuid FOR UPDATE`, itemID).Scan(
		&oldFingerprint, &oldLocation, &oldKey, &oldVersion, &oldSHA, &oldAt, &oldChosenByHand)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if oldChosenByHand {
		// An administrator applied a manual match while this worker was fetching.
		return nil
	}
	newLocation, newKey, newVersion, newSHA, newAt := oldLocation, oldKey, oldVersion, oldSHA, oldAt
	inputsChanged := oldFingerprint == nil || *oldFingerprint != fingerprint
	if still != nil {
		location := enricher.MadeLocation
		key := still.key
		sha := still.sha256
		newLocation, newKey, newVersion, newSHA = &location, &key, &sha, &sha
		if oldKey != nil && *oldKey == key && oldSHA != nil && *oldSHA == sha && oldAt != nil {
			newAt = oldAt
		} else {
			at := now
			newAt = &at
		}
	} else if inputsChanged {
		newLocation, newKey, newVersion, newSHA, newAt = nil, nil, nil, nil, nil
	}
	_, err = tx.Exec(ctx, `INSERT INTO title_enrichment
			(item_id, provider, query_fingerprint, provider_id, facts, fetched_at, next_refresh_at,
			 failure_count, retry_at, last_failure,
			 still_location, still_key, still_version, still_sha256, still_at, updated_at)
		VALUES ($1::uuid, 'tmdb', $2, $3, $4::jsonb, $5, $6, 0, NULL, $12, $7, $8, $9, $10, $11, $5)
		ON CONFLICT (item_id) DO UPDATE SET
			provider = EXCLUDED.provider,
			query_fingerprint = EXCLUDED.query_fingerprint,
			provider_id = EXCLUDED.provider_id,
			facts = EXCLUDED.facts,
			fetched_at = EXCLUDED.fetched_at,
			next_refresh_at = EXCLUDED.next_refresh_at,
			failure_count = 0,
			retry_at = NULL,
			last_failure = EXCLUDED.last_failure,
			still_location = EXCLUDED.still_location,
			still_key = EXCLUDED.still_key,
			still_version = EXCLUDED.still_version,
			still_sha256 = EXCLUDED.still_sha256,
			still_at = EXCLUDED.still_at,
			updated_at = EXCLUDED.updated_at`,
		itemID, fingerprint, providerID, factsValue, now, now.Add(enricher.Refresh),
		newLocation, newKey, newVersion, newSHA, newAt, noticeValue)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if lockConn != nil {
		unlockAssetShared(ctx, lockConn)
		lockConn = nil
	}
	if oldKey != nil && (newKey == nil || *newKey != *oldKey) {
		enricher.deleteRetiredObject(ctx, *oldKey)
	}
	return nil
}

func ensureObject(ctx context.Context, files store.Store, key string, body []byte) error {
	if _, err := files.Stat(ctx, key); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return files.Put(ctx, key, bytes.NewReader(body))
}

func (enricher *Enricher) recordFailure(ctx context.Context, itemID, reason string, retryAfter time.Duration, now time.Time) (time.Duration, error) {
	tx, err := enricher.Pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('enrichment:' || $1::uuid::text, 0))", itemID); err != nil {
		return 0, err
	}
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
