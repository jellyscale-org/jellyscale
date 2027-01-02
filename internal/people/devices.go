package people

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/db"
)

const (
	// A request is answered on its accepted read even when this write stalls.
	lastUsedWriteWait = time.Second
	// Hours, not calendar days, so daylight saving changes in Postgres's session
	// timezone never shift the 14-day idle or 30-day maximum limit by an hour.
	liveDeviceSQL     = `(devices.app <> 'web' OR (devices.last_used_at > now() - interval '336 hours' AND devices.created_at > now() - interval '720 hours'))`
	signedInPredicate = `accounts.id = devices.account_id AND accounts.state = 'active' AND ` + liveDeviceSQL
)

var idShape = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// OtherApp is the kind of an app that is none of the kinds AppKinds names.
const OtherApp = "other"

// AppKinds is the closed list of kinds of app: each one a device signs in as,
// and other.
func AppKinds() []string {
	return slices.Concat([]string{WebApp}, tvApps, phoneApps, []string{OtherApp})
}

// AppKind is the kind in AppKinds of a device's app value.
func AppKind(app string) string {
	if slices.Contains(AppKinds(), app) {
		return app
	}
	return OtherApp
}

// DeviceApps is the app of each of the devices, by id. A device that has signed
// out is gone, and left out.
func DeviceApps(ctx context.Context, pool *pgxpool.Pool, deviceIDs []string) (map[string]string, error) {
	rows, err := pool.Query(ctx, `SELECT id::text, app FROM devices WHERE id = ANY($1::uuid[])`, deviceIDs)
	if err != nil {
		return nil, err
	}
	apps := map[string]string{}
	var id, app string
	_, err = pgx.ForEachRow(rows, []any{&id, &app}, func() error {
		apps[id] = app
		return nil
	})
	return apps, err
}

// Viewer is who a request's credential names.
type Viewer struct {
	AccountID       string
	ProfileID       string
	DeviceID        string
	App             string
	IsOperator      bool
	Web             bool
	AccountApproved bool
	Limited         bool
	PinEnabled      bool
	PinRequired     bool
	Shared          bool
	LastActiveAt    time.Time
}

// Device is one signed-in app on one device.
type Device struct {
	ID          string
	App         string
	Name        *string
	SignedInAt  time.Time
	LastUsedAt  time.Time
	Current     bool
	Shared      bool
	PinRequired bool
	ProfileID   string // The profile this device currently acts as.
}

// ViewerOf reads the device a credential belongs to. It is read with every
// request, so ending a device acts at once on every replica.
func (service *Service) ViewerOf(ctx context.Context, credential string) (Viewer, error) {
	viewer, shouldDrop, err := service.readNativeViewer(ctx, credential)
	if err != nil {
		return Viewer{}, err
	}
	if shouldDrop && service.maybeDropIdleSharedDevice(ctx, viewer.AccountID, viewer.DeviceID) {
		viewer, _, err = service.readNativeViewer(ctx, credential)
		if err != nil {
			return Viewer{}, err
		}
	}
	return viewer, nil
}

func (service *Service) readNativeViewer(ctx context.Context, credential string) (Viewer, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var viewer Viewer
	var issuer, subject string
	var groups []string
	var recordUse, shouldDrop bool
	err := service.pool.QueryRow(ctx, `SELECT devices.id, devices.account_id, a.id, devices.app, accounts.issuer, accounts.subject, accounts.groups,
		devices.last_used_at < now() - interval '5 minutes',
		accounts.approved, accounts.pin_hash IS NOT NULL, p.limited, devices.pin_required, devices.shared, devices.last_active_at,
		(devices.shared AND accounts.pin_hash IS NOT NULL AND NOT p.limited AND NOT devices.pin_required AND devices.last_active_at <= clock_timestamp() - $2::interval)
		FROM (SELECT * FROM devices WHERE credential_hash = $1 AND app <> 'web') devices
		JOIN accounts ON `+signedInPredicate+`
		JOIN LATERAL (SELECT `+actingProfileSQL+` AS id) a ON true
		JOIN profiles p ON p.id = a.id`, hashOf(credential), service.settings.sharedIdleLimit()).
		Scan(&viewer.DeviceID, &viewer.AccountID, &viewer.ProfileID, &viewer.App, &issuer, &subject, &groups, &recordUse,
			&viewer.AccountApproved, &viewer.PinEnabled, &viewer.Limited, &viewer.PinRequired, &viewer.Shared, &viewer.LastActiveAt, &shouldDrop)
	if errors.Is(err, pgx.ErrNoRows) {
		return Viewer{}, false, NotSignedIn
	}
	if err != nil {
		return Viewer{}, false, err
	}
	viewer.PinRequired = viewer.PinEnabled && viewer.PinRequired
	viewer.IsOperator = isOperator(service.settings.Identity, issuer, subject, groups) && !viewer.Limited && !viewer.PinRequired
	if recordUse {
		service.recordLastUse(viewer.DeviceID)
	}
	return viewer, shouldDrop, nil
}

func (service *Service) recordLastUse(deviceID string) {
	ctx, cancel := context.WithTimeout(context.Background(), lastUsedWriteWait)
	defer cancel()
	_, err := service.pool.Exec(ctx, `UPDATE devices SET last_used_at = now()
		WHERE id = $1 AND last_used_at < now() - interval '5 minutes'`, deviceID)
	if err != nil {
		service.log().Error("Failed " + db.Cause(err, "the last-use write") + " in ViewerOf")
	}
}

// DeviceSignedIn says whether the device still exists and its account is active.
func (service *Service) DeviceSignedIn(ctx context.Context, deviceID string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	return deviceSignedIn(ctx, service.pool, deviceID)
}

type rowQuerier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func deviceSignedIn(ctx context.Context, from rowQuerier, deviceID string) (bool, error) {
	var signedIn bool
	err := from.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM devices JOIN accounts ON `+signedInPredicate+`
		WHERE devices.id = $1)`, deviceID).Scan(&signedIn)
	return signedIn, err
}

// ListDevices lists every device of the viewer's account, newest sign-in first.
// Limited profiles cannot list other household devices.
func (service *Service) ListDevices(ctx context.Context, viewer Viewer) ([]Device, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var limited, pinRequired bool
	err := service.pool.QueryRow(ctx, `SELECT p.limited, (devices.pin_required AND accounts.pin_hash IS NOT NULL)
		FROM devices
		JOIN accounts ON `+signedInPredicate+`
		JOIN LATERAL (SELECT `+actingProfileSQL+` AS id) a ON true
		JOIN profiles p ON p.id = a.id
		WHERE devices.id = $1::uuid AND devices.account_id = $2::uuid`,
		viewer.DeviceID, viewer.AccountID).Scan(&limited, &pinRequired)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, NotSignedIn
	}
	if err != nil {
		return nil, err
	}
	if limited {
		return nil, LimitedProfile
	}
	if pinRequired {
		return nil, PinRequired
	}
	return listDevices(ctx, service.pool, viewer.AccountID, viewer.DeviceID)
}

func listDevices(ctx context.Context, from querier, accountID, currentDeviceID string) ([]Device, error) {
	rows, err := from.Query(ctx, `SELECT devices.id, devices.app, devices.name, devices.created_at, devices.last_used_at,
			devices.shared, (devices.pin_required AND accounts.pin_hash IS NOT NULL), (`+actingProfileSQL+`)::text
		FROM devices JOIN accounts ON accounts.id = devices.account_id
		WHERE devices.account_id = $1 AND `+liveDeviceSQL+` ORDER BY devices.created_at DESC, devices.id`, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (Device, error) {
		var device Device
		err := row.Scan(&device.ID, &device.App, &device.Name, &device.SignedInAt, &device.LastUsedAt,
			&device.Shared, &device.PinRequired, &device.ProfileID)
		device.Current = device.ID == currentDeviceID
		return device, err
	})
}

// SignOut ends the viewer's device. The provider tokens go with the last one.
func (service *Service) SignOut(ctx context.Context, viewer Viewer) error {
	return service.signOut(ctx, viewer, viewer.DeviceID, NotSignedIn, false)
}

// SignOutDevice ends one device of the viewer's account.
func (service *Service) SignOutDevice(ctx context.Context, viewer Viewer, deviceID string) error {
	if !idShape.MatchString(deviceID) {
		return DeviceNotFound
	}
	return service.signOut(ctx, viewer, deviceID, DeviceNotFound, true)
}

func (service *Service) signOut(ctx context.Context, viewer Viewer, deviceID string, missing Refusal, manageOther bool) error {
	return inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		if manageOther {
			if _, err := service.requireManagement(ctx, tx, viewer, false); err != nil {
				return err
			}
		} else {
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
		}
		ended, err := endDevice(ctx, tx, viewer.AccountID, deviceID)
		if err != nil {
			return err
		}
		if !ended {
			return missing
		}
		return nil
	})
}

// endDevice ends one device of a locked account. Its provider grants go only
// when no device of the account remains.
func endDevice(ctx context.Context, tx pgx.Tx, accountID, deviceID string) (bool, error) {
	ended, err := tx.Exec(ctx, `DELETE FROM devices WHERE id = $1 AND account_id = $2 AND `+liveDeviceSQL, deviceID, accountID)
	if err != nil || ended.RowsAffected() == 0 {
		return false, err
	}
	_, err = tx.Exec(ctx, `DELETE FROM provider_grants WHERE account_id = $1 AND NOT EXISTS (SELECT 1 FROM devices WHERE account_id = $1 AND `+liveDeviceSQL+`)`, accountID)
	return true, err
}

// lockAccount holds the account until the transaction ends. Everything that
// adds or ends an account's sign-ins takes it first.
func lockAccount(ctx context.Context, tx pgx.Tx, accountID string) error {
	_, err := tx.Exec(ctx, `SELECT 1 FROM accounts WHERE id = $1 FOR UPDATE`, accountID)
	return err
}

// endSignIns ends every device of a locked account, with its provider tokens
// and pending codes, and says how many live devices ended.
func endSignIns(ctx context.Context, tx pgx.Tx, accountID string) (int64, error) {
	var ended int64
	err := tx.QueryRow(ctx, `WITH deleted AS (DELETE FROM devices WHERE account_id = $1 RETURNING app, created_at, last_used_at)
		SELECT count(*) FROM deleted AS devices WHERE `+liveDeviceSQL, accountID).Scan(&ended)
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM provider_grants WHERE account_id = $1`, accountID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM tv_sign_ins WHERE approved_account = $1`, accountID); err != nil {
		return 0, err
	}
	_, err = tx.Exec(ctx, `DELETE FROM sign_in_codes WHERE account_id = $1`, accountID)
	return ended, err
}
