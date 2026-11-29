package people

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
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

// CheckSignIns runs the periodic check until ctx ends.
func (service *Service) CheckSignIns(ctx context.Context) {
	ticker := time.NewTicker(passEvery)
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
	return nil
}

// tidy deletes what is no longer kept, and records which grants the seal key
// doesn't open.
func (service *Service) tidy(ctx context.Context) error {
	if _, err := service.pool.Exec(ctx, `DELETE FROM sign_in_codes WHERE expires_at <= now()`); err != nil {
		return err
	}
	if _, err := service.pool.Exec(ctx, `DELETE FROM provider_grants WHERE NOT EXISTS (SELECT 1 FROM devices WHERE devices.account_id = provider_grants.account_id)`); err != nil {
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
		_, err := tx.Exec(ctx, `UPDATE accounts SET groups = '{}' WHERE groups <> '{}'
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
		found.token = string(token)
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
	fresh, err := service.renew(ctx, checked.token)
	if err == nil {
		return false, service.keep(ctx, checked, fresh)
	}
	switch verdictCode(err) {
	case "access_denied":
		return service.applyVerdict(ctx, checked, shutOut)
	case "invalid_grant":
		return service.applyVerdict(ctx, checked, service.dropGrant)
	}
	slog.Warn("Could not check a sign-in at the provider", "account", checked.accountID, "cause", failureWords(err))
	_, err = service.pool.Exec(ctx, `UPDATE provider_grants SET check_at = now() + $2::interval, failing_since = coalesce(failing_since, now()) WHERE id = $1`,
		checked.id, retryInterval)
	return false, err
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

// renew presents the token to the provider. Without its verdict, the provider
// may have rotated the token and the answer been lost, so the same token is sent
// again while the provider still takes it.
func (service *Service) renew(ctx context.Context, token string) (*oauth2.Token, error) {
	provider, err := service.discover()
	if err != nil {
		return nil, err
	}
	oauth := service.oauth(provider)
	started := time.Now()
	for {
		fresh, err := oauth.TokenSource(service.withClient(ctx), &oauth2.Token{RefreshToken: token}).Token()
		if err == nil || verdictCode(err) != "" || time.Since(started)+lostRetryPause >= answerGrace {
			return fresh, err
		}
		time.Sleep(lostRetryPause)
	}
}

// failureWords names a failed request to the provider without its text or a
// library's.
func failureWords(err error) string {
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
// is spent. Then it takes the groups the provider says now.
func (service *Service) keep(ctx context.Context, checked grant, fresh *oauth2.Token) error {
	sealed := service.seal([]byte(fresh.RefreshToken), service.grantPurpose(checked.accountID)...)
	for {
		attempt, cancel := context.WithTimeout(ctx, databaseWait)
		stored, err := service.pool.Exec(attempt, `UPDATE provider_grants SET refresh_sealed = $2 WHERE id = $1`, checked.id, sealed)
		cancel()
		if err == nil && stored.RowsAffected() == 0 {
			return nil // The sign-in has ended meanwhile.
		}
		if err == nil {
			break
		}
		if ctx.Err() != nil {
			return err
		}
		report("Could not store a renewed sign-in; trying again", err)
		time.Sleep(storePause)
	}
	if err := service.takeGroups(ctx, checked.accountID, fresh); err != nil {
		slog.Warn("Could not read a person's groups; they are left as they were", "account", checked.accountID)
	}
	_, err := service.pool.Exec(ctx, `UPDATE provider_grants SET check_at = now() + $2::interval, failing_since = NULL WHERE id = $1`,
		checked.id, checkInterval)
	return err
}

// takeGroups records the groups of a renewal, only when it is about the same
// person. A renewal need not carry an ID token.
func (service *Service) takeGroups(ctx context.Context, accountID string, fresh *oauth2.Token) error {
	var subject string
	if err := service.pool.QueryRow(ctx, `SELECT subject FROM accounts WHERE id = $1`, accountID).Scan(&subject); err != nil {
		return err
	}
	provider, err := service.discover()
	if err != nil {
		return err
	}
	claims := map[string]any{}
	if raw, ok := fresh.Extra("id_token").(string); ok {
		idToken, err := service.verify(ctx, provider, raw)
		if err != nil {
			return err
		}
		if idToken.Subject != subject {
			return errors.New("the renewed ID token names another person")
		}
		if err := idToken.Claims(&claims); err != nil {
			return err
		}
	}
	groups, known, err := service.groups(ctx, provider, claims, fresh, subject)
	if err != nil || !known {
		return err
	}
	_, err = service.pool.Exec(ctx, `UPDATE accounts SET groups = $2, updated_at = now() WHERE id = $1`, accountID, groups)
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
