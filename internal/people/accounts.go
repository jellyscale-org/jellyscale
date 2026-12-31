package people

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/config"
)

// What an operator does to accounts from the deployment. These write Postgres
// only, need no secret, and work with the provider down.

// ErrNoAccount is an id no account has.
var ErrNoAccount = errors.New("no account has that id")

// Account is one line of the operator's list.
type Account struct {
	ID         string
	Issuer     string
	Subject    string
	Name       string
	Email      string
	State      string
	Approved   bool
	IsOperator bool
	Devices    int
	Check      string // Whether removals and operator status at the provider are confirmed.
}

// Accounts lists every account.
func Accounts(ctx context.Context, pool *pgxpool.Pool, identity config.Identity) ([]Account, error) {
	return accountsIn(ctx, pool, identity)
}

func accountsIn(ctx context.Context, from querier, identity config.Identity) ([]Account, error) {
	// The newest grant the server can check is the one it checks, so it is the
	// one that says how the check goes.
	rows, err := from.Query(ctx, `SELECT accounts.id, accounts.issuer, accounts.subject, accounts.name, accounts.email, accounts.state, accounts.approved, accounts.groups,
			(SELECT count(*) FROM devices WHERE devices.account_id = accounts.id AND `+liveDeviceSQL+`),
			EXISTS (SELECT 1 FROM provider_grants WHERE account_id = accounts.id AND issuer = $1 AND client_id = $2),
			newest.found IS NOT NULL, newest.failing_since, coalesce(newest.groups_unconfirmed, false),
			newest.check_at, coalesce(newest.check_at <= now() - interval '5 minutes', false)
		FROM accounts LEFT JOIN LATERAL (
			SELECT true AS found, failing_since, groups_unconfirmed, check_at FROM provider_grants
			WHERE account_id = accounts.id AND issuer = $1 AND client_id = $2 AND NOT unopened
			ORDER BY created_at DESC, id DESC LIMIT 1
		) AS newest ON true
		ORDER BY accounts.created_at, accounts.id`, identity.Issuer, identity.ClientID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Account, error) {
		var account Account
		var groups []string
		var configured, checkable, groupsUnconfirmed, delayed bool
		var failingSince, checkAt *time.Time
		err := row.Scan(&account.ID, &account.Issuer, &account.Subject, &account.Name, &account.Email, &account.State, &account.Approved, &groups,
			&account.Devices, &configured, &checkable, &failingSince, &groupsUnconfirmed, &checkAt, &delayed)
		account.IsOperator = isOperator(identity, account.Issuer, account.Subject, groups)
		account.Check = checkWords(account.Devices, configured, checkable, failingSince, groupsUnconfirmed, checkAt, delayed)
		return account, err
	})
}

func checkWords(devices int, configured, checkable bool, failingSince *time.Time, groupsUnconfirmed bool, checkAt *time.Time, delayed bool) string {
	switch {
	case devices == 0:
		return "-"
	case !configured:
		return "not checked (other provider or client)"
	case !checkable:
		return "not checked (seal key changed)"
	case failingSince != nil && groupsUnconfirmed:
		return "unconfirmed since " + failingSince.UTC().Format(time.RFC3339) + " (operator status)"
	case failingSince != nil:
		return "failing since " + failingSince.UTC().Format(time.RFC3339)
	case delayed && checkAt != nil:
		return "delayed since " + checkAt.UTC().Format(time.RFC3339)
	}
	return "ok"
}

// TurnOff turns an account off and ends its sign-ins at once.
func TurnOff(ctx context.Context, pool *pgxpool.Pool, accountID string) (int64, error) {
	return changeAccount(ctx, pool, accountID, func(ctx context.Context, tx pgx.Tx, id string) (int64, error) {
		if _, err := tx.Exec(ctx, `UPDATE accounts SET state = 'off', updated_at = now() WHERE id = $1`, id); err != nil {
			return 0, err
		}
		return endSignIns(ctx, tx, id)
	})
}

// TurnOn turns an account on. It signs nobody in.
func TurnOn(ctx context.Context, pool *pgxpool.Pool, accountID string) (int64, error) {
	return changeAccount(ctx, pool, accountID, func(ctx context.Context, tx pgx.Tx, id string) (int64, error) {
		_, err := tx.Exec(ctx, `UPDATE accounts SET state = 'active', updated_at = now() WHERE id = $1`, id)
		return 0, err
	})
}

// ApproveAccount marks an account approved so its profiles may browse and play
// according to their profile limits.
func ApproveAccount(ctx context.Context, pool *pgxpool.Pool, accountID string) (int64, error) {
	return changeAccount(ctx, pool, accountID, func(ctx context.Context, tx pgx.Tx, id string) (int64, error) {
		_, err := tx.Exec(ctx, `UPDATE accounts SET approved = true, updated_at = now() WHERE id = $1`, id)
		return 0, err
	})
}

// UnapproveAccount marks an account unapproved so its profiles see nothing
// until the operator approves it again. Callers must also end active playbacks
// belonging to the account.
func UnapproveAccount(ctx context.Context, pool *pgxpool.Pool, accountID string) (int64, error) {
	return changeAccount(ctx, pool, accountID, func(ctx context.Context, tx pgx.Tx, id string) (int64, error) {
		_, err := tx.Exec(ctx, `UPDATE accounts SET approved = false, updated_at = now() WHERE id = $1`, id)
		return 0, err
	})
}

// SignedIn is one account with at least one signed-in device, its profiles and
// its devices, for the operator's view.
type SignedIn struct {
	Account  Account
	Profiles []Profile
	Devices  []Device
}

// SignedInAccounts lists every account with a signed-in device, with every
// person it lists and each of its signed-in devices, in one snapshot.
func SignedInAccounts(ctx context.Context, pool *pgxpool.Pool, identity config.Identity) ([]SignedIn, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var signedIn []SignedIn
	err := pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		accounts, err := accountsIn(ctx, tx, identity)
		if err != nil {
			return err
		}
		for _, account := range accounts {
			if account.Devices == 0 || account.State != "active" {
				continue
			}
			profiles, err := accountProfiles(ctx, tx, account.ID)
			if err != nil {
				return err
			}
			devices, err := listDevices(ctx, tx, account.ID, "")
			if err != nil {
				return err
			}
			signedIn = append(signedIn, SignedIn{Account: account, Profiles: listed(profiles), Devices: devices})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return signedIn, nil
}

// AccountDevices lists one account's devices, newest sign-in first.
func AccountDevices(ctx context.Context, pool *pgxpool.Pool, accountID string) ([]Device, error) {
	if !idShape.MatchString(accountID) {
		return nil, ErrNoAccount
	}
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var id string
	err := pool.QueryRow(ctx, `SELECT id FROM accounts WHERE id = $1::uuid`, accountID).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNoAccount
	}
	if err != nil {
		return nil, err
	}
	return listDevices(ctx, pool, id, "")
}

// SignOutOne ends one device of an account and leaves the account on.
func SignOutOne(ctx context.Context, pool *pgxpool.Pool, accountID, deviceID string) error {
	if !idShape.MatchString(deviceID) {
		return DeviceNotFound
	}
	_, err := changeAccount(ctx, pool, accountID, func(ctx context.Context, tx pgx.Tx, id string) (int64, error) {
		ended, err := endDevice(ctx, tx, id, deviceID)
		if err != nil {
			return 0, err
		}
		if !ended {
			return 0, DeviceNotFound
		}
		return 0, nil
	})
	return err
}

// SignOutAll ends an account's sign-ins and leaves it on.
func SignOutAll(ctx context.Context, pool *pgxpool.Pool, accountID string) (int64, error) {
	return changeAccount(ctx, pool, accountID, func(ctx context.Context, tx pgx.Tx, id string) (int64, error) {
		return endSignIns(ctx, tx, id)
	})
}

// changeAccount runs change with the account locked, and returns how many
// devices it ended.
func changeAccount(ctx context.Context, pool *pgxpool.Pool, accountID string, change func(context.Context, pgx.Tx, string) (int64, error)) (int64, error) {
	if !idShape.MatchString(accountID) {
		return 0, ErrNoAccount
	}
	var ended int64
	err := inTransaction(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var id string
		err := tx.QueryRow(ctx, `SELECT id FROM accounts WHERE id = $1::uuid FOR UPDATE`, accountID).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoAccount
		}
		if err != nil {
			return err
		}
		ended, err = change(ctx, tx, id)
		return err
	})
	return ended, err
}
