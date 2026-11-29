package people

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// Viewer is who a request's credential names.
type Viewer struct {
	AccountID  string
	ProfileID  string
	DeviceID   string
	IsOperator bool
}

// ViewerOf reads the device a credential belongs to. It is read with every
// request, so ending a device acts at once on every replica.
func (service *Service) ViewerOf(ctx context.Context, credential string) (Viewer, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var viewer Viewer
	var issuer, subject string
	var groups []string
	err := service.pool.QueryRow(ctx, `SELECT devices.id, devices.account_id, devices.profile_id, accounts.issuer, accounts.subject, accounts.groups
		FROM devices JOIN accounts ON accounts.id = devices.account_id
		WHERE devices.credential_hash = $1 AND accounts.state = 'active'`, hashOf(credential)).
		Scan(&viewer.DeviceID, &viewer.AccountID, &viewer.ProfileID, &issuer, &subject, &groups)
	if errors.Is(err, pgx.ErrNoRows) {
		return Viewer{}, NotSignedIn
	}
	if err != nil {
		return Viewer{}, err
	}
	viewer.IsOperator = isOperator(service.settings.Identity, issuer, subject, groups)
	return viewer, nil
}

// SignOut ends the viewer's device. The provider tokens go with the last one.
func (service *Service) SignOut(ctx context.Context, viewer Viewer) error {
	return inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAccount(ctx, tx, viewer.AccountID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM devices WHERE id = $1`, viewer.DeviceID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `DELETE FROM provider_grants WHERE account_id = $1 AND NOT EXISTS (SELECT 1 FROM devices WHERE account_id = $1)`, viewer.AccountID)
		return err
	})
}

// lockAccount holds the account until the transaction ends. Everything that
// adds or ends an account's sign-ins takes it first.
func lockAccount(ctx context.Context, tx pgx.Tx, accountID string) error {
	_, err := tx.Exec(ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE`, accountID)
	return err
}

// endSignIns ends every device of a locked account, with its provider tokens
// and pending codes, and says how many devices ended.
func endSignIns(ctx context.Context, tx pgx.Tx, accountID string) (int64, error) {
	ended, err := tx.Exec(ctx, `DELETE FROM devices WHERE account_id = $1`, accountID)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM provider_grants WHERE account_id = $1`, accountID); err != nil {
		return 0, err
	}
	_, err = tx.Exec(ctx, `DELETE FROM sign_in_codes WHERE account_id = $1`, accountID)
	return ended.RowsAffected(), err
}
