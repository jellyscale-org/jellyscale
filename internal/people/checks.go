package people

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"golang.org/x/oauth2"

	"jellyscale/internal/db"
)

// Noticing that the provider no longer lets a person in: one replica at a time
// renews each account's newest provider token, and only the provider's own
// verdict ends anything.

const (
	passEvery      = time.Minute
	checkInterval  = time.Hour
	retryInterval  = 5 * time.Minute
	answerGrace    = 60 * time.Second // The provider accepts a rotated token again this long.
	lostRetryPause = 5 * time.Second
	storePause     = 2 * time.Second
	// shortcut: a pass checks this many accounts at once and ends before the
	// next starts; with a slow provider and thousands of accounts, schedule
	// each check on its own.
	checksAtOnce = 16
)

// checkTiming reads an optional test-only duration override, defaulting to fallback in production.
func checkTiming(env string, fallback time.Duration) time.Duration {
	if raw := os.Getenv(env); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}

// retryLimit reads an optional test-only cap on renewal attempts (0 uses production answerGrace).
func retryLimit() int {
	if raw := os.Getenv("JELLYSCALE_TEST_RETRY_LIMIT"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

// CheckSignIns runs the periodic check until ctx ends.
func (service *Service) CheckSignIns(ctx context.Context) {
	ticker := time.NewTicker(checkTiming("JELLYSCALE_TEST_CHECK_EVERY", passEvery))
	defer ticker.Stop()
	for {
		if err := service.pass(ctx); err != nil {
			report("Could not check the sign-ins", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// report logs a database failure of the check. Postgres being away is already
// logged by the pool.
func report(message string, err error) {
	if !db.IsAway(err) {
		slog.Error(message, "cause", db.Cause(err, "the sign-in check"))
	}
}

func (service *Service) pass(ctx context.Context) error {
	started := time.Now()
	lease, held, err := db.TryLock(ctx, service.pool, "identity-refresh")
	if err != nil || !held {
		return err
	}
	defer lease.Release()
	if err := service.tidy(ctx); err != nil {
		return err
	}
	rows, err := service.pool.Query(ctx, `SELECT DISTINCT account_id FROM provider_grants
		WHERE check_at <= now() AND issuer = $1 AND client_id = $2 AND NOT unopened`, service.settings.Issuer, service.settings.ClientID)
	if err != nil {
		return err
	}
	due, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var running sync.WaitGroup
	slots := make(chan struct{}, checksAtOnce)
	for _, accountID := range due {
		slots <- struct{}{}
		running.Go(func() {
			defer func() { <-slots }()
			if err := service.checkAccount(ctx, accountID); err != nil {
				report("Could not check a sign-in", err)
			}
		})
	}
	running.Wait()
	if time.Since(started) > checkTiming("JELLYSCALE_TEST_CHECK_EVERY", passEvery) {
		slog.Warn("Account checks are delayed", "due", len(due))
	}
	return nil
}

// tidy deletes what is no longer kept, and records which grants the seal key
// doesn't open.
func (service *Service) tidy(ctx context.Context) error {
	if _, err := service.pool.Exec(ctx, `DELETE FROM sign_in_codes WHERE expires_at <= now()`); err != nil {
		return err
	}
	if _, err := service.pool.Exec(ctx, `DELETE FROM used_sign_ins WHERE expires_at <= now()`); err != nil {
		return err
	}
	// An ended code is kept as long as a miss is, so that trying it isn't one.
	if _, err := service.pool.Exec(ctx, `DELETE FROM tv_sign_ins WHERE expires_at <= now() - $1::interval`, tvMissWindow); err != nil {
		return err
	}
	if _, err := service.pool.Exec(ctx, `DELETE FROM tv_code_misses WHERE at <= now() - $1::interval`, tvMissWindow); err != nil {
		return err
	}
	if _, err := service.pool.Exec(ctx, `DELETE FROM devices WHERE app = 'web' AND NOT `+liveDeviceSQL); err != nil {
		return err
	}
	if _, err := service.pool.Exec(ctx, `DELETE FROM provider_grants WHERE NOT EXISTS (SELECT 1 FROM devices WHERE devices.account_id = provider_grants.account_id AND `+liveDeviceSQL+`)`); err != nil {
		return err
	}
	if err := service.markUnopened(ctx); err != nil {
		return err
	}
	// Groups are kept only while something can still check them. The accounts
	// are locked first, so that a sign-in finishing now is seen by the update.
	return pgx.BeginFunc(ctx, service.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT 1 FROM accounts WHERE groups <> '{}' FOR UPDATE`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE accounts SET groups = '{}', groups_recheck = false WHERE groups <> '{}'
			AND NOT EXISTS (SELECT 1 FROM provider_grants WHERE account_id = accounts.id AND issuer = $1 AND client_id = $2 AND NOT unopened)
			AND NOT EXISTS (SELECT 1 FROM sign_in_codes WHERE account_id = accounts.id)`, service.settings.Issuer, service.settings.ClientID)
		return err
	})
}

func (service *Service) markUnopened(ctx context.Context) error {
	rows, err := service.pool.Query(ctx, `SELECT id, account_id, refresh_sealed, unopened FROM provider_grants WHERE issuer = $1 AND client_id = $2`,
		service.settings.Issuer, service.settings.ClientID)
	if err != nil {
		return err
	}
	var changed []int64
	var id int64
	var accountID string
	var sealed []byte
	var unopened bool
	_, err = pgx.ForEachRow(rows, []any{&id, &accountID, &sealed, &unopened}, func() error {
		_, openErr := service.open(sealed, service.grantPurpose(accountID)...)
		if unopened != (openErr != nil) {
			changed = append(changed, id)
		}
		return nil
	})
	if err != nil {
		return err
	}
	_, err = service.pool.Exec(ctx, `UPDATE provider_grants SET unopened = NOT unopened WHERE id = ANY($1)`, changed)
	return err
}

// grant is a provider token the server can renew.
type grant struct {
	id        int64
	accountID string
	token     string
	sealed    []byte // As it was read: storing a renewed token replaces only this.
	due       bool
}

type querier interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// newestGrant is the account's newest grant made by the configured issuer and
// client that the seal key opens.
func (service *Service) newestGrant(ctx context.Context, from querier, accountID string) (grant, bool, error) {
	rows, err := from.Query(ctx, `SELECT id, refresh_sealed, check_at <= now() FROM provider_grants
		WHERE account_id = $1 AND issuer = $2 AND client_id = $3 ORDER BY created_at DESC, id DESC`,
		accountID, service.settings.Issuer, service.settings.ClientID)
	if err != nil {
		return grant{}, false, err
	}
	defer rows.Close()
	for rows.Next() {
		found := grant{accountID: accountID}
		var sealed []byte
		if err := rows.Scan(&found.id, &sealed, &found.due); err != nil {
			return grant{}, false, err
		}
		token, err := service.open(sealed, service.grantPurpose(accountID)...)
		if err != nil {
			continue
		}
		found.token, found.sealed = string(token), sealed
		return found, true, nil
	}
	return grant{}, false, rows.Err()
}

// checkAccount renews the account's newest grant when it is due. A grant the
// provider no longer accepts is followed by the next at once.
func (service *Service) checkAccount(ctx context.Context, accountID string) error {
	newest, found, err := service.newestGrant(ctx, service.pool, accountID)
	if err != nil || !found || !newest.due {
		return err
	}
	for found {
		again, err := service.checkGrant(ctx, newest)
		if err != nil || !again {
			return err
		}
		newest, found, err = service.newestGrant(ctx, service.pool, accountID)
		if err != nil {
			return err
		}
	}
	return nil
}

// checkGrant renews one grant and acts on the answer. again is true when the
// account's newest grant should be checked now.
func (service *Service) checkGrant(ctx context.Context, checked grant) (again bool, err error) {
	fresh, startOrder, orderKnown, err := service.renew(ctx, checked.token)
	if err == nil {
		return false, service.keep(ctx, checked, fresh, startOrder, orderKnown)
	}
	switch verdictCode(err) {
	case "access_denied":
		return service.applyVerdict(ctx, checked, shutOut)
	case "invalid_grant":
		return service.applyVerdict(ctx, checked, service.dropGrant)
	}
	slog.Warn("Could not check a sign-in at the provider", "account", checked.accountID, "cause", failureWords(err))
	return false, service.markRenewalFailed(ctx, checked)
}

// verdictCode is the OAuth error the provider answered a token request with, or
// "" when the failure carries no verdict of the provider's: nothing answered, or
// a broken answer, or a server or gateway failing.
func verdictCode(err error) string {
	var refused *oauth2.RetrieveError
	if errors.As(err, &refused) && refused.Response.StatusCode < 500 {
		return refused.ErrorCode
	}
	return ""
}

// tryGroupsOrder allocates a sequence order without stalling a renewal retry
// during a brief database outage.
func (service *Service) tryGroupsOrder(ctx context.Context) (int64, bool) {
	queryCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var order int64
	if err := service.pool.QueryRow(queryCtx, `SELECT nextval('accounts_groups_order_seq')`).Scan(&order); err != nil {
		return 0, false
	}
	return order, true
}

// renew presents the token to the provider, allocating a fresh start order
// before each attempt so a retry after a lost answer carries its true attempt
// interval. A brief database outage does not prevent retrying within the
// provider's rotation grace; when the start order could not be allocated,
// orderKnown is false so groups are treated as unconfirmed.
func (service *Service) renew(ctx context.Context, token string) (*oauth2.Token, int64, bool, error) {
	provider, err := service.discover(ctx)
	if err != nil {
		return nil, 0, false, err
	}
	oauth := service.oauth(provider)
	pause := checkTiming("JELLYSCALE_TEST_RETRY_PAUSE", lostRetryPause)
	grace := checkTiming("JELLYSCALE_TEST_ANSWER_GRACE", answerGrace)
	limit := retryLimit()
	started := time.Now()
	for attempts := 1; ; attempts++ {
		var startOrder int64
		var orderKnown bool
		if service.settings.OperatorGroup != "" {
			startOrder, orderKnown = service.tryGroupsOrder(ctx)
		}
		fresh, err := oauth.TokenSource(service.withClient(ctx), &oauth2.Token{RefreshToken: token}).Token()
		if err == nil || verdictCode(err) != "" {
			return fresh, startOrder, orderKnown, err
		}
		if limit > 0 && attempts >= limit {
			return fresh, startOrder, orderKnown, err
		}
		if limit == 0 && time.Since(started)+pause >= grace {
			return fresh, startOrder, orderKnown, err
		}
		select {
		case <-ctx.Done():
			return nil, startOrder, orderKnown, ctx.Err()
		case <-time.After(pause):
		}
	}
}

// failureWords names a failed request to the provider without its text or a
// library's.
func failureWords(err error) string {
	if cause, ok := transportCause(err); ok {
		return cause
	}
	var failure Failure
	if errors.As(err, &failure) {
		return failure.Cause
	}
	var refused *oauth2.RetrieveError
	if errors.As(err, &refused) {
		return fmt.Sprintf("the provider answered status %d with %s", refused.Response.StatusCode, codeWords(refused.ErrorCode))
	}
	var lost *url.Error
	if errors.As(err, &lost) {
		return "the provider did not answer"
	}
	return "the provider's answer could not be read"
}

// keep stores the token the provider gave, before anything else: the one sent
// is spent. Then it confirms and applies the groups the provider says now. The
// token replaces only the one sent, or itself stored by an attempt whose answer
// was lost: a replica that resumes after another renewed the grant writes none.
func (service *Service) keep(ctx context.Context, checked grant, fresh *oauth2.Token, startOrder int64, orderKnown bool) error {
	sealed := service.seal([]byte(fresh.RefreshToken), service.grantPurpose(checked.accountID)...)
	grantPresent := true
	for {
		attempt, cancel := context.WithTimeout(ctx, databaseWait)
		stored, err := service.pool.Exec(attempt, `UPDATE provider_grants SET refresh_sealed = $2 WHERE id = $1 AND refresh_sealed IN ($2, $3)`,
			checked.id, sealed, checked.sealed)
		cancel()
		if err == nil && stored.RowsAffected() == 0 {
			// The grant row ended, or another replica renewed it, meanwhile; still
			// apply learned groups below in case another sign-in code is pending
			// for the account.
			grantPresent = false
			break
		}
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return err
		}
		report("Could not store a renewed sign-in; trying again", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(checkTiming("JELLYSCALE_TEST_STORE_PAUSE", storePause)):
		}
	}

	if service.settings.OperatorGroup == "" {
		if !grantPresent {
			return nil
		}
		return saveAgain(ctx, func() error { return service.clearNoOperatorGroupRenewal(ctx, checked) })
	}
	if !orderKnown {
		if !grantPresent {
			return nil
		}
		slog.Warn("Could not confirm operator status at the provider; keeping the last known answer",
			"account", checked.accountID, "cause", "the database could not order the check")
		endOrder, endOrderKnown := service.tryGroupsOrder(ctx)
		return saveAgain(ctx, func() error { return service.markRenewalUnconfirmed(ctx, checked, endOrder, endOrderKnown) })
	}

	var subject string
	err := service.pool.QueryRow(ctx, `SELECT subject FROM accounts WHERE id = $1`, checked.accountID).Scan(&subject)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	groups, confirmed, confirmErr := service.readRenewalGroups(ctx, subject, fresh)
	if !confirmed {
		if !grantPresent {
			return nil
		}
		slog.Warn("Could not confirm operator status at the provider; keeping the last known answer",
			"account", checked.accountID, "cause", renewalGroupsCause(confirmErr))
		endOrder, endOrderKnown := service.tryGroupsOrder(ctx)
		return saveAgain(ctx, func() error { return service.markRenewalUnconfirmed(ctx, checked, endOrder, endOrderKnown) })
	}

	endOrder, err := service.nextGroupsOrder(ctx)
	if err != nil {
		return err
	}
	return saveAgain(ctx, func() error { return service.applyRenewalGroups(ctx, checked, groups, startOrder, endOrder) })
}

// saveAgain runs a save of what a renewal learned again for as long as its
// transaction is ended under it: by Postgres, when the process paused inside it
// past the idle-in-transaction limit (25P03), or with its connection, which is
// how a pooler passes that on. Each save is ordered against newer answers, so
// one run twice changes nothing more.
func saveAgain(ctx context.Context, save func() error) error {
	for {
		err := save()
		if err == nil || !transactionEnded(err) || ctx.Err() != nil {
			return err
		}
		report("Could not store what a sign-in check learned; trying again", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(checkTiming("JELLYSCALE_TEST_STORE_PAUSE", storePause)):
		}
	}
}

func transactionEnded(err error) bool {
	var pgErr *pgconn.PgError
	return db.IsAway(err) || (errors.As(err, &pgErr) && pgErr.Code == "25P03")
}

// markRenewalFailed schedules a retry under the account lock so a concurrent
// disagreement's groups_recheck flag is never overwritten as "failing since".
func (service *Service) markRenewalFailed(ctx context.Context, checked grant) error {
	return pgx.BeginFunc(ctx, service.pool, func(tx pgx.Tx) error {
		if err := lockAccount(ctx, tx, checked.accountID); err != nil {
			return err
		}
		var groupsRecheck bool
		err := tx.QueryRow(ctx, `SELECT groups_recheck FROM accounts WHERE id = $1`, checked.accountID).Scan(&groupsRecheck)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE provider_grants
			SET check_at = now() + $2::interval, failing_since = coalesce(failing_since, now()), groups_unconfirmed = $3
			WHERE id = $1`, checked.id, retryInterval, groupsRecheck)
		return err
	})
}

// markRenewalUnconfirmed records an unconfirmed renewal under the account lock
// unless a strictly newer clear answer already settled operator status.
func (service *Service) markRenewalUnconfirmed(ctx context.Context, checked grant, endOrder int64, endOrderKnown bool) error {
	return pgx.BeginFunc(ctx, service.pool, func(tx pgx.Tx) error {
		if err := lockAccount(ctx, tx, checked.accountID); err != nil {
			return err
		}
		var curStart int64
		var groupsRecheck bool
		err := tx.QueryRow(ctx, `SELECT groups_start_order, groups_recheck FROM accounts WHERE id = $1`,
			checked.accountID).Scan(&curStart, &groupsRecheck)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if endOrderKnown && endOrder < curStart {
			return scheduleAfterUnchangedGroups(ctx, tx, checked.id, groupsRecheck)
		}
		_, err = tx.Exec(ctx, `UPDATE provider_grants
			SET check_at = now() + $2::interval, failing_since = coalesce(failing_since, now()), groups_unconfirmed = true
			WHERE id = $1`, checked.id, retryInterval)
		return err
	})
}

// clearNoOperatorGroupRenewal schedules the next check and clears any prior
// recheck or unconfirmed marks under the account lock when no operatorGroup is
// configured.
func (service *Service) clearNoOperatorGroupRenewal(ctx context.Context, checked grant) error {
	return pgx.BeginFunc(ctx, service.pool, func(tx pgx.Tx) error {
		if err := lockAccount(ctx, tx, checked.accountID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE accounts SET groups_recheck = false WHERE id = $1`, checked.accountID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE provider_grants
			SET check_at = now() + $2::interval, failing_since = NULL, groups_unconfirmed = false
			WHERE id = $1`, checked.id, checkInterval)
		return err
	})
}

func renewalGroupsCause(err error) string {
	if cause, ok := transportCause(err); ok {
		return cause
	}
	var failure Failure
	if errors.As(err, &failure) {
		return failure.Cause
	}
	return "the provider's userinfo could not be read"
}

// readRenewalGroups verifies any renewed ID token and reads the person's
// groups when operatorGroup is configured.
func (service *Service) readRenewalGroups(ctx context.Context, subject string, fresh *oauth2.Token) ([]string, bool, error) {
	provider, err := service.discover(ctx)
	if err != nil {
		return nil, false, err
	}
	claims := map[string]any{}
	if raw, ok := fresh.Extra("id_token").(string); ok {
		idToken, err := service.verify(ctx, provider, raw)
		if err != nil {
			return nil, false, err
		}
		if idToken.Subject != subject {
			return nil, false, Failure{Refusal: ProviderRefused, Cause: "the renewed ID token names another person"}
		}
		if err := idToken.Claims(&claims); err != nil {
			return nil, false, unavailable("the ID token could not be read")
		}
	}
	groups, known, err := service.groups(ctx, provider, claims, fresh, subject)
	if err != nil {
		return nil, false, err
	}
	if !known {
		return nil, false, unavailable("the provider gave no groups and has no userinfo endpoint")
	}
	return normalizeGroups(groups), true, nil
}

// applyRenewalGroups applies the renewal's learned [startOrder, endOrder]
// interval under the account lock.
func (service *Service) applyRenewalGroups(ctx context.Context, checked grant, groups []string, startOrder, endOrder int64) error {
	return pgx.BeginFunc(ctx, service.pool, func(tx pgx.Tx) error {
		if err := lockAccount(ctx, tx, checked.accountID); err != nil {
			return err
		}
		var curGroups []string
		var curStart, curEnd int64
		var groupsRecheck bool
		err := tx.QueryRow(ctx, `SELECT groups, groups_start_order, groups_end_order, groups_recheck FROM accounts WHERE id = $1`,
			checked.accountID).Scan(&curGroups, &curStart, &curEnd, &groupsRecheck)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		switch {
		case startOrder > curEnd:
			if _, err := tx.Exec(ctx, `UPDATE accounts
				SET groups = $2, groups_start_order = $3, groups_end_order = $4, groups_recheck = false, updated_at = now()
				WHERE id = $1`, checked.accountID, groups, startOrder, endOrder); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE provider_grants
				SET failing_since = NULL, groups_unconfirmed = false
				WHERE account_id = $1 AND issuer = $2 AND client_id = $3 AND NOT unopened AND groups_unconfirmed`,
				checked.accountID, service.settings.Issuer, service.settings.ClientID); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE provider_grants
				SET check_at = now() + $2::interval, failing_since = NULL, groups_unconfirmed = false
				WHERE id = $1`, checked.id, checkInterval)
			return err
		case endOrder < curStart:
			return scheduleAfterUnchangedGroups(ctx, tx, checked.id, groupsRecheck)
		case slices.Equal(normalizeGroups(curGroups), groups):
			if _, err := tx.Exec(ctx, `UPDATE accounts
				SET groups_start_order = GREATEST(groups_start_order, $2), groups_end_order = GREATEST(groups_end_order, $3), updated_at = now()
				WHERE id = $1`, checked.accountID, startOrder, endOrder); err != nil {
				return err
			}
			return scheduleAfterUnchangedGroups(ctx, tx, checked.id, groupsRecheck)
		default:
			if _, err := tx.Exec(ctx, `UPDATE accounts
				SET groups_end_order = GREATEST(groups_end_order, $2), groups_recheck = true, updated_at = now()
				WHERE id = $1`, checked.accountID, endOrder); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `UPDATE provider_grants
				SET check_at = now(), failing_since = coalesce(failing_since, now()), groups_unconfirmed = true
				WHERE account_id = $1 AND issuer = $2 AND client_id = $3 AND NOT unopened`,
				checked.accountID, service.settings.Issuer, service.settings.ClientID)
			return err
		}
	})
}

func scheduleAfterUnchangedGroups(ctx context.Context, tx pgx.Tx, grantID int64, groupsRecheck bool) error {
	if groupsRecheck {
		_, err := tx.Exec(ctx, `UPDATE provider_grants
			SET check_at = now(), failing_since = coalesce(failing_since, now()), groups_unconfirmed = true
			WHERE id = $1`, grantID)
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE provider_grants
		SET check_at = now() + $2::interval, failing_since = NULL, groups_unconfirmed = false
		WHERE id = $1`, grantID, checkInterval)
	return err
}

// applyVerdict acts on a removal only while the grant it is about is still the
// account's newest; otherwise the account is checked again.
func (service *Service) applyVerdict(ctx context.Context, checked grant, verdict func(context.Context, pgx.Tx, grant) (bool, error)) (again bool, err error) {
	err = inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAccount(ctx, tx, checked.accountID); err != nil {
			return err
		}
		newest, found, err := service.newestGrant(ctx, tx, checked.accountID)
		if err != nil {
			return err
		}
		if !found || newest.id != checked.id {
			again = true
			return nil
		}
		again, err = verdict(ctx, tx, checked)
		return err
	})
	return again && err == nil, err
}

// shutOut ends every sign-in of a person the provider refuses.
func shutOut(ctx context.Context, tx pgx.Tx, checked grant) (bool, error) {
	ended, err := endSignIns(ctx, tx, checked.accountID)
	if err != nil {
		return false, err
	}
	slog.Info("The provider no longer lets a person in; their devices are signed out", "account", checked.accountID, "devices", ended)
	return false, nil
}

// dropGrant drops a grant the provider no longer accepts. With none left to
// check, the person is shut out.
func (service *Service) dropGrant(ctx context.Context, tx pgx.Tx, checked grant) (bool, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM provider_grants WHERE id = $1`, checked.id); err != nil {
		return false, err
	}
	_, found, err := service.newestGrant(ctx, tx, checked.accountID)
	if err != nil || found {
		return found, err
	}
	return shutOut(ctx, tx, checked)
}
