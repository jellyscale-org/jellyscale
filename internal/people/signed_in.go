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
	var profileID string
	err := tx.QueryRow(ctx, `SELECT (`+actingProfileSQL+`)::text FROM devices JOIN accounts ON `+signedInPredicate+`
		WHERE devices.id = $1::uuid FOR SHARE OF devices`, deviceID).Scan(&profileID)
	return profileID, err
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
