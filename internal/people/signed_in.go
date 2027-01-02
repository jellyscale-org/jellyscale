package people

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// DeviceSignedIn is Service.DeviceSignedIn for a role that signs nobody in and
// holds only the database: the same predicate, asked the same way.
func DeviceSignedIn(ctx context.Context, pool *pgxpool.Pool, deviceID string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	return deviceSignedIn(ctx, pool, deviceID)
}

// DevicePinRequiredIn reports whether deviceID currently requires the household
// PIN before starting playback or performing protected actions.
func DevicePinRequiredIn(ctx context.Context, tx pgx.Tx, deviceID string) (bool, error) {
	var required bool
	err := tx.QueryRow(ctx, `SELECT (devices.pin_required AND accounts.pin_hash IS NOT NULL)
		FROM devices JOIN accounts ON `+signedInPredicate+`
		WHERE devices.id = $1::uuid`, deviceID).Scan(&required)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, NotSignedIn
	}
	return required, err
}

// DevicePlaybackAllowed reports whether a playback started under
// playbackProfileID may continue streaming on deviceID, and the app of a device
// that may. It refuses signed-out devices, unapproved accounts, devices awaiting
// the household PIN, and playbacks from another profile once the device is
// acting as a limited profile.
func DevicePlaybackAllowed(ctx context.Context, pool *pgxpool.Pool, deviceID, playbackProfileID string) (bool, string, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	return devicePlayback(ctx, pool, deviceID, playbackProfileID)
}

// DevicePlaybackAllowedIn is DevicePlaybackAllowed over any pool or
// transaction, without the app.
func DevicePlaybackAllowedIn(ctx context.Context, q RowQuerier, deviceID, playbackProfileID string) (bool, error) {
	allowed, _, err := devicePlayback(ctx, q, deviceID, playbackProfileID)
	return allowed, err
}

func devicePlayback(ctx context.Context, q RowQuerier, deviceID, playbackProfileID string) (bool, string, error) {
	var app string
	err := q.QueryRow(ctx, `SELECT devices.app FROM devices JOIN accounts ON `+signedInPredicate+`
		JOIN profiles ON profiles.id = (`+actingProfileSQL+`)
		WHERE devices.id = $1::uuid
			AND accounts.approved
			AND NOT (accounts.pin_hash IS NOT NULL AND devices.pin_required)
			AND (NOT profiles.limited OR profiles.id = $2::uuid)`, deviceID, playbackProfileID).Scan(&app)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, "", nil
	}
	return err == nil, app, err
}

// AccountDevicesIn is the ids of the account's signed-in devices, read in the
// caller's transaction: a device that signed out is no longer the account's.
func AccountDevicesIn(ctx context.Context, tx pgx.Tx, accountID string) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT devices.id::text FROM devices JOIN accounts ON `+signedInPredicate+`
		WHERE devices.account_id = $1::uuid`, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// DeviceProfileIn is the profile a signed-in device currently acts as, read in
// the caller's transaction and locking the device row shared so a concurrent
// profile selection orders before or after the caller.
func DeviceProfileIn(ctx context.Context, tx pgx.Tx, deviceID string) (string, error) {
	profileID, _, err := DeviceProfileAppIn(ctx, tx, deviceID)
	return profileID, err
}

// DeviceProfileAppIn is DeviceProfileIn with the device's app.
func DeviceProfileAppIn(ctx context.Context, tx pgx.Tx, deviceID string) (profileID, app string, err error) {
	err = tx.QueryRow(ctx, `SELECT (`+actingProfileSQL+`)::text, devices.app FROM devices JOIN accounts ON `+signedInPredicate+`
		WHERE devices.id = $1::uuid FOR SHARE OF devices`, deviceID).Scan(&profileID, &app)
	return profileID, app, err
}

// ActingProfile returns the profile a signed-in device currently acts as,
// returning NotSignedIn if the device or account is no longer signed in.
func ActingProfile(ctx context.Context, pool *pgxpool.Pool, deviceID string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var profileID string
	err := pool.QueryRow(ctx, `SELECT (`+actingProfileSQL+`)::text FROM devices JOIN accounts ON `+signedInPredicate+`
		WHERE devices.id = $1::uuid`, deviceID).Scan(&profileID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", NotSignedIn
	}
	return profileID, err
}

// LockActingProfile locks the account, checks that the device is still signed
// in, and returns the profile it currently acts as in the caller's transaction.
func LockActingProfile(ctx context.Context, tx pgx.Tx, accountID, deviceID string) (string, error) {
	if err := lockAccount(ctx, tx, accountID); err != nil {
		return "", err
	}
	profileID, err := DeviceProfileIn(ctx, tx, deviceID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", NotSignedIn
	}
	return profileID, err
}

// ProfileRemovedIn says whether a person was removed from their account, read
// in the caller's transaction. A removed person cannot be selected back, so a
// playback started under them has no later moment at which to be theirs again.
func ProfileRemovedIn(ctx context.Context, tx pgx.Tx, profileID string) (bool, error) {
	var removed bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM profiles WHERE id = $1::uuid AND hidden_at IS NOT NULL)`, profileID).Scan(&removed)
	return removed, err
}
