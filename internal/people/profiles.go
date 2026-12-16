package people

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// ErrProfileNotAvailable is a profile id that is not one of the viewer's
// account's profiles. It names neither the account's nor any other's profiles,
// so an unknown id and another account's id answer alike.
var ErrProfileNotAvailable = errors.New("the account holds no profile with that id")

// Profile is one profile a signed-in account holds, as its devices list it:
// an opaque id, a display name and whether this device is signed in as it.
type Profile struct {
	ID      string
	Name    string
	Current bool
}

// Profiles lists only the profiles the viewer's credential account holds.
func (service *Service) Profiles(ctx context.Context, viewer Viewer) ([]Profile, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	rows, err := service.pool.Query(ctx, `SELECT id::text, name, id = $2::uuid
		FROM profiles WHERE account_id = $1::uuid ORDER BY created_at, id`,
		viewer.AccountID, viewer.ProfileID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Profile, error) {
		var profile Profile
		err := row.Scan(&profile.ID, &profile.Name, &profile.Current)
		return profile, err
	})
}

// SelectProfile makes the viewer's device act as profileID for later requests
// from this credential or web session. Only a profile of the credential's own
// account is accepted; every other id, or a profile of another account, is
// refused without saying which. The selection is written to the device row so
// every replica resolves it, and a free pick needs no fresh sign-in.
func (service *Service) SelectProfile(ctx context.Context, viewer Viewer, profileID string) error {
	if !idShape.MatchString(profileID) {
		return ErrProfileNotAvailable
	}
	return inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAccount(ctx, tx, viewer.AccountID); err != nil {
			return err
		}
		signedIn, err := deviceSignedIn(ctx, tx, viewer.DeviceID)
		if err != nil {
			return err
		}
		if !signedIn {
			return NotSignedIn
		}
		changed, err := tx.Exec(ctx, `UPDATE devices SET profile_id = profiles.id
			FROM profiles
			WHERE devices.id = $1::uuid AND devices.account_id = $2::uuid
				AND profiles.id = $3::uuid AND profiles.account_id = $2::uuid`,
			viewer.DeviceID, viewer.AccountID, profileID)
		if err != nil {
			return err
		}
		if changed.RowsAffected() != 1 {
			return ErrProfileNotAvailable
		}
		return nil
	})
}
