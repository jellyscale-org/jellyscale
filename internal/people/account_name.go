package people

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// AccountName is the display name the provider gave the viewer's account at its
// latest sign-in, or empty when it gave none or none of it shows. It is read by
// the viewer's own account and by nothing a request says, so a device never reads
// another account's.
func (service *Service) AccountName(ctx context.Context, viewer Viewer) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var kept string
	err := service.pool.QueryRow(ctx, `SELECT name FROM accounts WHERE id = $1::uuid`, viewer.AccountID).Scan(&kept)
	if errors.Is(err, pgx.ErrNoRows) {
		// The account was removed after the request was let in.
		return "", NotSignedIn
	}
	if err != nil {
		return "", err
	}
	// Cleaned again when read, as profile names are, and trimmed after the cut,
	// which can leave a space at the end.
	name, _ := profileName(kept)
	return name, nil
}
