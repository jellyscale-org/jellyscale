package people

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

// ErrProfileNotAvailable is a profile id that is not one of the viewer's
// account's profiles. It names neither the account's nor any other's profiles,
// so an unknown id and another account's id answer alike.
var ErrProfileNotAvailable = errors.New("the account holds no profile with that id")

// Profile is one profile a signed-in account holds, as its devices list it:
// an opaque id, a display name, whether this device is signed in as it, and its
// household guard state.
type Profile struct {
	ID      string
	Name    string
	Current bool
	// Limited profiles have restricted catalog access and never carry operator
	// or account-holder management powers.
	Limited bool
	// Protected is true when the account has a household PIN enabled and this
	// profile is unrestricted.
	Protected bool
	// PinRequired is true when selecting or unlocking this profile from this
	// device requires the household PIN.
	PinRequired bool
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
	rows, err := service.pool.Query(ctx, `SELECT profiles.id::text, profiles.name,
			profiles.id = (`+actingProfileSQL+`),
			profiles.limited,
			(accounts.pin_hash IS NOT NULL AND NOT profiles.limited),
			(accounts.pin_hash IS NOT NULL AND NOT profiles.limited AND (profiles.id <> (`+actingProfileSQL+`) OR devices.pin_required))
		FROM devices JOIN accounts ON `+signedInPredicate+`
		JOIN profiles ON profiles.account_id = devices.account_id AND profiles.hidden_at IS NULL
		WHERE devices.id = $1::uuid ORDER BY profiles.created_at, profiles.id`, viewer.DeviceID)
	if err != nil {
		return nil, err
	}
	listed, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Profile, error) {
		var profile Profile
		if err := row.Scan(&profile.ID, &profile.Name, &profile.Current, &profile.Limited, &profile.Protected, &profile.PinRequired); err != nil {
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
	rows, err := from.Query(ctx, `SELECT id::text, name, limited, hidden_at IS NOT NULL FROM profiles WHERE account_id = $1::uuid ORDER BY created_at, id`, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Profile, error) {
		var profile Profile
		if err := row.Scan(&profile.ID, &profile.Name, &profile.Limited, &profile.Removed); err != nil {
			return Profile{}, err
		}
		profile.Name = cleanAccountText(profile.Name, maxAccountNameRunes)
		return profile, nil
	})
}

// SelectProfile makes the viewer's device act as profileID without a household PIN.
func (service *Service) SelectProfile(ctx context.Context, viewer Viewer, profileID string) error {
	return service.SelectProfileWithPin(ctx, viewer, profileID, "")
}

// SelectProfileWithPin makes the viewer's device act as profileID for later
// requests from this credential or web session. Only a person of the
// credential's own account who was not removed is accepted; every other id, a
// profile of another account and a removed person are refused without saying
// which. When household PIN protection is enabled, selecting a protected profile
// (or unlocking one while pin_required is set) requires the PIN. Every profile
// switch ends any open browser management period, and switching to a limited
// profile ends disallowed live playbacks on this device.
func (service *Service) SelectProfileWithPin(ctx context.Context, viewer Viewer, profileID, pin string) error {
	if !idShape.MatchString(profileID) {
		return ErrProfileNotAvailable
	}
	var refusal error
	var stopDevice bool
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAccount(ctx, tx, viewer.AccountID); err != nil {
			return err
		}
		// Lock the device after its account, as sign-out does, so a delete
		// before the update answers not-signed-in instead of an unknown profile.
		var pinEnabled, prevPinRequired bool
		var prevProfileID string
		err := tx.QueryRow(ctx, `SELECT (`+actingProfileSQL+`)::text, accounts.pin_hash IS NOT NULL, devices.pin_required
			FROM devices JOIN accounts ON `+signedInPredicate+`
			WHERE devices.id = $1::uuid AND devices.account_id = $2::uuid
			FOR UPDATE OF devices`, viewer.DeviceID, viewer.AccountID).Scan(&prevProfileID, &pinEnabled, &prevPinRequired)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotSignedIn
		}
		if err != nil {
			return err
		}
		var targetID string
		var targetLimited bool
		err = tx.QueryRow(ctx, `SELECT id::text, limited FROM profiles
			WHERE id = $1::uuid AND account_id = $2::uuid AND hidden_at IS NULL`,
			profileID, viewer.AccountID).Scan(&targetID, &targetLimited)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrProfileNotAvailable
		}
		if err != nil {
			return err
		}
		needsPin := pinEnabled && !targetLimited && (prevPinRequired || !strings.EqualFold(prevProfileID, targetID))
		if needsPin {
			refusal, err = verifyAccountPin(ctx, tx, viewer.AccountID, pin)
			if err != nil || refusal != nil {
				return err
			}
		}
		// A switch clears the browser management window. Staying on the same
		// unlocked profile with no change leaves it alone.
		switched := !strings.EqualFold(prevProfileID, targetID)
		if _, err := tx.Exec(ctx, `UPDATE devices SET profile_id = $2::uuid,
				pin_required = false,
				management_until = CASE WHEN $3 THEN NULL ELSE management_until END,
				last_active_at = now()
			WHERE id = $1::uuid AND account_id = $4::uuid`,
			viewer.DeviceID, targetID, switched || prevPinRequired, viewer.AccountID); err != nil {
			return err
		}
		if targetLimited && switched {
			stopDevice = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if refusal != nil {
		return refusal
	}
	if stopDevice {
		service.endDevicePlaybacks(ctx, viewer.DeviceID, accessChangedReason)
	}
	return nil
}
