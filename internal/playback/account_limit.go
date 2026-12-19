package playback

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/people"
)

// lockAccount serialises the Plays of one account, so that two of them, on
// whatever devices, cannot count the same live playbacks and both start. It is
// taken before the device's lock and never after one: lockDevice, in makeRoom
// and in a report, is the last advisory lock a transaction takes, and the
// device's playbacks and then its row follow it.
func lockAccount(ctx context.Context, tx pgx.Tx, accountID string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('playbacks of account ' || $1::uuid::text, 0))`, accountID)
	return err
}

// checkAccountLimit refuses a Play with AccountStreamLimit when the account
// already holds AccountLimit live playbacks: those of every profile and every
// signed-in device, a paused one included, live by the same silence as any
// other. It ends nothing: the refusal comes before makeRoom, so a device at its
// cap replaces no playback for a Play the account refuses. A device that is not
// among the signed-in ones has signed out, and is told so, not that the account
// is full. With no limit set it reads and locks nothing.
func (service *Service) checkAccountLimit(ctx context.Context, tx pgx.Tx, who Who) error {
	if service.AccountLimit <= 0 {
		return nil
	}
	if err := lockAccount(ctx, tx, who.AccountID); err != nil {
		return err
	}
	devices, err := people.AccountDevicesIn(ctx, tx, who.AccountID)
	if err != nil {
		return err
	}
	if !slices.Contains(devices, who.DeviceID) {
		return people.NotSignedIn
	}
	// The clock is read after the lock, as makeRoom reads its own: a transaction that waited judges the playbacks at the
	// time it got the lock.
	var clock time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&clock); err != nil {
		return err
	}
	var live int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM playbacks WHERE device_id = ANY($1::uuid[]) AND `+liveAtSQL(2, 3),
		devices, clock, service.silenceMs()).Scan(&live); err != nil {
		return err
	}
	if live >= service.AccountLimit {
		return AccountStreamLimit
	}
	return nil
}
