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
	// Removed is a person taken off the account: no device lists or selects
	// them, and they stay stored until the operator purges them.
	Removed bool
}

// Profiles lists only the people the viewer's credential account holds and has
// not removed, and marks the one the device acts as. The viewer's was read before
// this request ran, and a removal, a purge or a selection since can leave it
// unlisted or not the device's, so the device's person is found in the statement
// that lists them.
func (service *Service) Profiles(ctx context.Context, viewer Viewer) ([]Profile, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	rows, err := service.pool.Query(ctx, `SELECT profiles.id::text, profiles.name, profiles.id = (`+actingProfileSQL+`)
		FROM devices JOIN accounts ON `+signedInPredicate+`
		JOIN profiles ON profiles.account_id = devices.account_id AND profiles.hidden_at IS NULL
		WHERE devices.id = $1::uuid ORDER BY profiles.created_at, profiles.id`, viewer.DeviceID)
	if err != nil {
		return nil, err
	}
	listed, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Profile, error) {
		var profile Profile
		if err := row.Scan(&profile.ID, &profile.Name, &profile.Current); err != nil {
			return Profile{}, err
		}
		profile.Name = cleanAccountText(profile.Name, maxAccountNameRunes)
		return profile, nil
	})
	if err == nil && len(listed) == 0 {
		// An account always lists a person, so no row at all is a device that signed out.
		return nil, NotSignedIn
	}
	return listed, err
}

// accountProfiles lists an account's profiles, removed ones included, in the
// order it made them.
func accountProfiles(ctx context.Context, from querier, accountID string) ([]Profile, error) {
	rows, err := from.Query(ctx, `SELECT id::text, name, hidden_at IS NOT NULL FROM profiles WHERE account_id = $1::uuid ORDER BY created_at, id`, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Profile, error) {
		var profile Profile
		if err := row.Scan(&profile.ID, &profile.Name, &profile.Removed); err != nil {
			return Profile{}, err
		}
		profile.Name = cleanAccountText(profile.Name, maxAccountNameRunes)
		return profile, nil
	})
}

// SelectProfile makes the viewer's device act as profileID for later requests
// from this credential or web session. Only a person of the credential's own
// account who was not removed is accepted; every other id, a profile of another
// account and a removed person are refused without saying which. The selection
// is written to the device row so every replica resolves it, and a free pick
// needs no fresh sign-in.
func (service *Service) SelectProfile(ctx context.Context, viewer Viewer, profileID string) error {
	if !idShape.MatchString(profileID) {
		return ErrProfileNotAvailable
	}
	return inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAccount(ctx, tx, viewer.AccountID); err != nil {
			return err
		}
		// Lock the device after its account, as sign-out does, so a delete
		// before the update answers not-signed-in instead of an unknown profile.
		var lockedDevice string
		err := tx.QueryRow(ctx, `SELECT devices.id FROM devices JOIN accounts ON `+signedInPredicate+`
			WHERE devices.id = $1::uuid AND devices.account_id = $2::uuid
			FOR UPDATE OF devices`, viewer.DeviceID, viewer.AccountID).Scan(&lockedDevice)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotSignedIn
		}
		if err != nil {
			return err
		}
		changed, err := tx.Exec(ctx, `UPDATE devices SET profile_id = profiles.id
			FROM profiles
			WHERE devices.id = $1::uuid AND devices.account_id = $2::uuid
				AND profiles.id = $3::uuid AND profiles.account_id = $2::uuid AND profiles.hidden_at IS NULL`,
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
