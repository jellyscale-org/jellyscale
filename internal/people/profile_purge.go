package people

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// purgeWait bounds a purge, which deletes a person's whole history: it is the
// operator's command, not an app's request, so it waits longer than databaseWait.
const purgeWait = time.Minute

var (
	// ErrNoPerson is an id that no person has, or that is no id.
	ErrNoPerson = errors.New("no person has that id")
	// ErrNotRemoved is a person their account still lists: only a removed person is purged.
	ErrNotRemoved = errors.New("that person is not removed")
)

// RemovedPerson is a person taken off an account, with what they kept still held.
type RemovedPerson struct {
	ID, AccountID, Name string
	RemovedAt           time.Time
}

// RemovedPeople lists the people removed from any account and not yet purged,
// the earliest removal first. It names nothing they kept.
func RemovedPeople(ctx context.Context, pool *pgxpool.Pool) ([]RemovedPerson, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	rows, err := pool.Query(ctx, `SELECT id::text, account_id::text, name, hidden_at FROM profiles
		WHERE hidden_at IS NOT NULL ORDER BY hidden_at, id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[RemovedPerson])
}

// Forget deletes what another domain kept of a person, in the transaction of the
// purge that is deleting them.
type Forget func(ctx context.Context, tx pgx.Tx, profileID string) error

// Purge deletes a removed person and what was kept of them: their language
// choices and name with them, their track picks with their row, and what the
// other domains forget. Devices still on them move to the earliest person their
// account lists, and the TV sign-ins they approved go. It is one transaction
// under the account's lock, so a removal or a selection that runs together
// finds the person either whole or gone. A person who is not removed, or that
// no one is, is refused, and a forget can refuse too; then nothing is deleted.
func Purge(ctx context.Context, pool *pgxpool.Pool, profileID string, forget ...Forget) error {
	if !idShape.MatchString(profileID) {
		return ErrNoPerson
	}
	ctx, cancel := context.WithTimeout(ctx, purgeWait)
	defer cancel()
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		var accountID string
		err := tx.QueryRow(ctx, `SELECT account_id::text FROM profiles WHERE id = $1::uuid`, profileID).Scan(&accountID)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoPerson
		}
		if err != nil {
			return err
		}
		if err := lockAccount(ctx, tx, accountID); err != nil {
			return err
		}
		// Read again once the account is held: a purge that waited for another finds the person gone.
		var removed bool
		err = tx.QueryRow(ctx, `SELECT hidden_at IS NOT NULL FROM profiles WHERE id = $1::uuid`, profileID).Scan(&removed)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoPerson
		}
		if err != nil {
			return err
		}
		if !removed {
			return ErrNotRemoved
		}
		for _, forgetting := range forget {
			if err := forgetting(ctx, tx, profileID); err != nil {
				return err
			}
		}
		// The devices move after what the other domains forget, not before: a
		// report holds its playback and then its device, so a purge that held a
		// device first could wait on a report that waits on it. When PIN
		// protection is enabled, prefer a limited profile or mark pin_required.
		var pinEnabled bool
		if err := tx.QueryRow(ctx, `SELECT pin_hash IS NOT NULL FROM accounts WHERE id = $1::uuid`, accountID).Scan(&pinEnabled); err != nil {
			return err
		}
		var fallbackID string
		var fallbackLimited bool
		if err := tx.QueryRow(ctx, `SELECT id::text, limited FROM profiles
			WHERE account_id = $1::uuid AND hidden_at IS NULL
			ORDER BY (CASE WHEN $2 THEN limited ELSE false END) DESC, created_at, id LIMIT 1`,
			accountID, pinEnabled).Scan(&fallbackID, &fallbackLimited); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE devices SET profile_id = $2::uuid,
				management_until = NULL,
				pin_required = CASE WHEN $3 THEN true ELSE pin_required END
			WHERE profile_id = $1::uuid`, profileID, fallbackID, pinEnabled && !fallbackLimited); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `DELETE FROM tv_sign_ins WHERE approved_profile = $1::uuid`, profileID); err != nil {
			return err
		}
		// The person's track picks go with the row (ON DELETE CASCADE).
		_, err = tx.Exec(ctx, `DELETE FROM profiles WHERE id = $1::uuid`, profileID)
		return err
	})
}
