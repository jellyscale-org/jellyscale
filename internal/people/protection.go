package people

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/argon2"

	"jellyscale/internal/db"
)

const (
	// PinRequired refuses an action or selection until the household PIN is entered.
	PinRequired Refusal = "pin-required"
	// PinInvalid refuses a household PIN that does not match.
	PinInvalid Refusal = "pin-invalid"
	// PinNotValid refuses a PIN outside 4 to 8 ASCII digits.
	PinNotValid Refusal = "pin-not-valid"
	// PinRateLimited refuses PIN verification while the bounded delay is active.
	PinRateLimited Refusal = "pin-rate-limited"
	// ManagementRequired refuses a management action without a fresh Web OIDC management period.
	ManagementRequired Refusal = "management-required"
	// LimitedProfile refuses an operator or account-holder management action from a limited profile.
	LimitedProfile Refusal = "limited-profile"
)

const (
	// ManagementApp is the app value of a browser's fresh OIDC proof for management.
	ManagementApp = "management"
	// DefaultManagementPeriod is how long a fresh Web OIDC sign-in opens management
	// in that browser session.
	DefaultManagementPeriod = 15 * time.Minute
	// DefaultSharedIdleLimit is how long a shared device may sit idle on a protected
	// profile before automatically dropping to a limited profile.
	DefaultSharedIdleLimit = 30 * time.Minute
	// MaxPinLockout caps the exponential delay for repeated wrong PIN attempts so a
	// child cannot permanently lock the parent out.
	MaxPinLockout = 5 * time.Minute
	// HouseholdGuardNotice states explicitly what the PIN is and is not.
	HouseholdGuardNotice = "The PIN is a household guard, not authentication. External OIDC sign-in remains authentication."

	pinFreeAttempts       = 3
	pinBaseDelay          = 15 * time.Second
	pinSaltBytes          = 16
	argonVersion          = argon2.Version
	argonTime             = 2
	argonMemoryKiB        = 19456 // 19 MiB (OWASP minimum for Argon2id with t=2, p=1)
	argonThreads          = 1
	argonKeyLen           = 32
	activityWriteInterval = time.Minute
	accessChangedReason   = "access-changed"
)

var pinShape = regexp.MustCompile(`^[0-9]{4,8}$`)

// ProtectionStatus describes the account's and current device's household PIN
// guard state. It never contains a PIN or hash.
type ProtectionStatus struct {
	PinEnabled              bool
	PinRequired             bool
	Limited                 bool
	Shared                  bool
	ManagementPeriodSeconds int
	SharedIdleSeconds       int
	MaxPinDelaySeconds      int
	ManagementUntil         *time.Time
	LockedUntil             *time.Time
	HouseholdGuard          string
}

// ManagementSession is the result of redeeming a fresh Web OIDC management proof.
type ManagementSession struct {
	ManagementUntil *time.Time
	PinLockoutReset bool
}

func (settings Settings) managementPeriod() time.Duration {
	if settings.ManagementPeriod <= 0 {
		return DefaultManagementPeriod
	}
	return settings.ManagementPeriod
}

func (settings Settings) sharedIdleLimit() time.Duration {
	if settings.SharedIdleLimit <= 0 {
		return DefaultSharedIdleLimit
	}
	return settings.SharedIdleLimit
}

// ValidatePin reports whether pin is 4 to 8 ASCII digits.
func ValidatePin(pin string) bool {
	return pinShape.MatchString(pin)
}

// HashPin hashes a validated household PIN with Argon2id and a fresh random
// per-PIN salt, returning a self-describing PHC string.
func HashPin(pin string) (string, error) {
	if !ValidatePin(pin) {
		return "", PinNotValid
	}
	salt := make([]byte, pinSaltBytes)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	derived := argon2.IDKey([]byte(pin), salt, argonTime, argonMemoryKiB, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argonVersion, argonMemoryKiB, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(derived)), nil
}

// VerifyPinHash checks pin against an Argon2id PHC string in constant time.
func VerifyPinHash(pin, encoded string) bool {
	if !ValidatePin(pin) || encoded == "" {
		return false
	}
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false
	}
	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false
	}
	var memory uint32
	var iterations uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &iterations, &threads); err != nil {
		return false
	}
	if memory == 0 || iterations == 0 || threads == 0 {
		return false
	}
	// Guard against corrupted DB values asking Argon2id for excessive resources.
	if memory > 256*1024 || iterations > 16 || threads > 16 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) == 0 {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) == 0 {
		return false
	}
	derived := argon2.IDKey([]byte(pin), salt, iterations, memory, threads, uint32(len(expected)))
	return subtle.ConstantTimeCompare(derived, expected) == 1
}

// pinLockoutDelay returns the bounded backoff delay after failedAttempts wrong
// PIN attempts: zero for the first three misses, then doubling from 15 s up to
// MaxPinLockout (5 minutes).
func pinLockoutDelay(failedAttempts int) time.Duration {
	if failedAttempts <= pinFreeAttempts {
		return 0
	}
	shift := failedAttempts - pinFreeAttempts - 1
	if shift > 10 {
		return MaxPinLockout
	}
	delay := pinBaseDelay << shift
	if delay > MaxPinLockout || delay <= 0 {
		return MaxPinLockout
	}
	return delay
}

func pinRateLimited(lockedUntil time.Time, now time.Time) Failure {
	wait := lockedUntil.Sub(now)
	if wait < time.Second {
		wait = time.Second
	}
	if wait > MaxPinLockout {
		wait = MaxPinLockout
	}
	return Failure{
		Refusal:    PinRateLimited,
		Cause:      "too many wrong household PIN attempts",
		RetryAfter: time.Duration(math.Ceil(wait.Seconds())) * time.Second,
	}
}

// verifyAccountPin verifies pin against an account's stored hash while the
// account row is locked. Refusals are returned in refusal (not err) so the
// surrounding transaction commits failed-attempt counters and lockouts.
func verifyAccountPin(ctx context.Context, tx pgx.Tx, accountID, pin string) (refusal error, err error) {
	var pinHash *string
	var failed int
	var lockedUntil *time.Time
	var now time.Time
	err = tx.QueryRow(ctx, `SELECT pin_hash, pin_failed_attempts, pin_locked_until, clock_timestamp()
		FROM accounts WHERE id = $1::uuid`, accountID).Scan(&pinHash, &failed, &lockedUntil, &now)
	if err != nil {
		return nil, err
	}
	if pinHash == nil || *pinHash == "" {
		return nil, nil
	}
	if lockedUntil != nil && lockedUntil.After(now) {
		return pinRateLimited(*lockedUntil, now), nil
	}
	if pin == "" {
		return PinRequired, nil
	}
	if VerifyPinHash(pin, *pinHash) {
		_, err = tx.Exec(ctx, `UPDATE accounts SET pin_failed_attempts = 0, pin_locked_until = NULL WHERE id = $1::uuid`, accountID)
		return nil, err
	}
	nextFailed := failed + 1
	delay := pinLockoutDelay(nextFailed)
	var nextLock *time.Time
	if delay > 0 {
		until := now.Add(delay)
		nextLock = &until
	}
	if _, err := tx.Exec(ctx, `UPDATE accounts SET pin_failed_attempts = $2, pin_locked_until = $3 WHERE id = $1::uuid`,
		accountID, nextFailed, nextLock); err != nil {
		return nil, err
	}
	return PinInvalid, nil
}

func resetPinLockout(ctx context.Context, tx pgx.Tx, accountID string) error {
	_, err := tx.Exec(ctx, `UPDATE accounts SET pin_failed_attempts = 0, pin_locked_until = NULL WHERE id = $1::uuid`, accountID)
	return err
}

// requireManagement locks the account and checks whether viewer may perform a
// management operation. Limited profiles are always refused; pin_required
// devices are refused when a PIN is enabled; and when a PIN is enabled (or
// alwaysRequireWindow is true), only a web session with an active fresh OIDC
// management period is allowed.
func (service *Service) requireManagement(ctx context.Context, tx pgx.Tx, viewer Viewer, alwaysRequireWindow bool) (bool, error) {
	if err := lockAccount(ctx, tx, viewer.AccountID); err != nil {
		return false, err
	}
	var pinEnabled, limited, pinRequired bool
	var managementUntil *time.Time
	var app string
	var now time.Time
	err := tx.QueryRow(ctx, `SELECT accounts.pin_hash IS NOT NULL, profiles.limited, devices.pin_required,
			devices.management_until, devices.app, clock_timestamp()
		FROM devices
		JOIN accounts ON `+signedInPredicate+`
		JOIN profiles ON profiles.id = (`+actingProfileSQL+`)
		WHERE devices.id = $1::uuid AND devices.account_id = $2::uuid`,
		viewer.DeviceID, viewer.AccountID).Scan(&pinEnabled, &limited, &pinRequired, &managementUntil, &app, &now)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, NotSignedIn
	}
	if err != nil {
		return false, err
	}
	if limited {
		return pinEnabled, LimitedProfile
	}
	if pinEnabled && pinRequired {
		return pinEnabled, PinRequired
	}
	if pinEnabled || alwaysRequireWindow {
		if app != WebApp || managementUntil == nil || !managementUntil.After(now) {
			return pinEnabled, ManagementRequired
		}
	}
	return pinEnabled, nil
}

// ShouldRecordActivity reports whether recording user activity for viewer
// requires a database write. Non-shared, non-PIN, limited, pinRequired, or
// recently active devices short-circuit in memory with no database round-trip.
func ShouldRecordActivity(viewer Viewer) bool {
	if !viewer.Shared || !viewer.PinEnabled || viewer.Limited || viewer.PinRequired {
		return false
	}
	return viewer.LastActiveAt.IsZero() || time.Since(viewer.LastActiveAt) >= activityWriteInterval
}

// RecordActivity records non-passive user activity on a shared device so the
// idle fallback clock advances. Passive polling and playback reports must not
// call this.
func (service *Service) RecordActivity(viewer Viewer) {
	if service.pool == nil || !ShouldRecordActivity(viewer) || !idShape.MatchString(viewer.DeviceID) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), lastUsedWriteWait)
	defer cancel()
	_, err := service.pool.Exec(ctx, `UPDATE devices SET last_active_at = now()
		WHERE id = $1::uuid AND shared AND last_active_at < now() - $2::interval`,
		viewer.DeviceID, activityWriteInterval)
	if err != nil {
		service.log().Error("Failed " + db.Cause(err, "the activity write") + " in RecordActivity")
	}
}

// TouchDeviceActivity updates last_active_at for a shared device when a
// playback starts or is actively playing (unpaused).
func TouchDeviceActivity(ctx context.Context, tx pgx.Tx, deviceID string) error {
	if !idShape.MatchString(deviceID) {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE devices SET last_active_at = now()
		WHERE id = $1::uuid AND shared AND last_active_at < now() - $2::interval`,
		deviceID, activityWriteInterval)
	return err
}

// maybeDropIdleSharedDevice drops a shared device from a protected profile to
// the earliest listed limited profile (or marks it pin_required when no limited
// profile exists) if it has been idle longer than SharedIdleLimit with no active
// (live, unpaused) playback. Returns true if the device state changed.
func (service *Service) maybeDropIdleSharedDevice(ctx context.Context, accountID, deviceID string) bool {
	if service.settings.ActivePlayback != nil {
		playing, err := service.settings.ActivePlayback(ctx, deviceID)
		if err != nil {
			// Do not drop on a transient playback-check error.
			service.log().Error("Failed " + db.Cause(err, "the active playback check") + " for shared device idle fallback")
			return false
		}
		if playing {
			refreshCtx, cancel := context.WithTimeout(ctx, lastUsedWriteWait)
			defer cancel()
			_, _ = service.pool.Exec(refreshCtx, `UPDATE devices SET last_active_at = now() WHERE id = $1::uuid AND shared`, deviceID)
			return false
		}
	}
	idleLimit := service.settings.sharedIdleLimit()
	dropped := false
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAccount(ctx, tx, accountID); err != nil {
			return err
		}
		var stillIdle bool
		err := tx.QueryRow(ctx, `SELECT devices.shared AND NOT devices.pin_required AND accounts.pin_hash IS NOT NULL
				AND NOT profiles.limited AND devices.last_active_at <= clock_timestamp() - $2::interval
			FROM devices
			JOIN accounts ON `+signedInPredicate+`
			JOIN profiles ON profiles.id = (`+actingProfileSQL+`)
			WHERE devices.id = $1::uuid AND devices.account_id = $3::uuid
			FOR UPDATE OF devices`,
			deviceID, idleLimit, accountID).Scan(&stillIdle)
		if errors.Is(err, pgx.ErrNoRows) || !stillIdle {
			return err
		}
		if err != nil {
			return err
		}
		var fallbackID string
		err = tx.QueryRow(ctx, `SELECT id::text FROM profiles
			WHERE account_id = $1::uuid AND hidden_at IS NULL AND limited
			ORDER BY created_at, id LIMIT 1`, accountID).Scan(&fallbackID)
		if errors.Is(err, pgx.ErrNoRows) {
			_, err = tx.Exec(ctx, `UPDATE devices SET pin_required = true, management_until = NULL WHERE id = $1::uuid`, deviceID)
		} else if err == nil {
			_, err = tx.Exec(ctx, `UPDATE devices SET profile_id = $2::uuid, management_until = NULL, last_active_at = now() WHERE id = $1::uuid`,
				deviceID, fallbackID)
		}
		if err == nil {
			dropped = true
		}
		return err
	})
	if err != nil {
		service.log().Error("Failed " + db.Cause(err, "the shared device idle drop"))
		return false
	}
	if dropped {
		service.endDevicePlaybacks(ctx, deviceID, accessChangedReason)
	}
	return dropped
}

func (service *Service) endDevicePlaybacks(ctx context.Context, deviceID, reason string) {
	if service.settings.EndDevicePlaybacks == nil {
		return
	}
	if err := service.settings.EndDevicePlaybacks(ctx, deviceID, reason); err != nil {
		service.log().Error("Failed " + db.Cause(err, "ending disallowed device playbacks"))
	}
}

func (service *Service) endProfilePlaybacks(ctx context.Context, profileID, reason string) {
	if service.settings.EndProfilePlaybacks == nil {
		return
	}
	if err := service.settings.EndProfilePlaybacks(ctx, profileID, reason); err != nil {
		service.log().Error("Failed " + db.Cause(err, "ending disallowed profile playbacks"))
	}
}

// Protection reads the household PIN guard status for the viewer's account and device.
func (service *Service) Protection(ctx context.Context, viewer Viewer) (ProtectionStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	status := ProtectionStatus{
		ManagementPeriodSeconds: int(service.settings.managementPeriod().Seconds()),
		SharedIdleSeconds:       int(service.settings.sharedIdleLimit().Seconds()),
		MaxPinDelaySeconds:      int(MaxPinLockout.Seconds()),
		HouseholdGuard:          HouseholdGuardNotice,
	}
	var lockedUntil *time.Time
	var managementUntil *time.Time
	var now time.Time
	err := service.pool.QueryRow(ctx, `SELECT accounts.pin_hash IS NOT NULL, devices.pin_required, profiles.limited, devices.shared,
			devices.management_until, accounts.pin_locked_until, clock_timestamp()
		FROM devices
		JOIN accounts ON `+signedInPredicate+`
		JOIN profiles ON profiles.id = (`+actingProfileSQL+`)
		WHERE devices.id = $1::uuid`, viewer.DeviceID).Scan(
		&status.PinEnabled, &status.PinRequired, &status.Limited, &status.Shared,
		&managementUntil, &lockedUntil, &now)
	if errors.Is(err, pgx.ErrNoRows) {
		return ProtectionStatus{}, NotSignedIn
	}
	if err != nil {
		return ProtectionStatus{}, err
	}
	status.PinRequired = status.PinEnabled && status.PinRequired
	if status.PinEnabled && lockedUntil != nil && lockedUntil.After(now) {
		status.LockedUntil = lockedUntil
	}
	if viewer.Web && !status.Limited && !status.PinRequired && managementUntil != nil && managementUntil.After(now) {
		status.ManagementUntil = managementUntil
	}
	return status, nil
}

// SetProtectionPin enables or replaces the account's household PIN guard.
// Requires a non-limited, unlocked browser session with an active fresh OIDC
// management period. Turning protection on forces every other device on an
// unrestricted profile to enter the PIN and ends its live playbacks.
func (service *Service) SetProtectionPin(ctx context.Context, viewer Viewer, pin string) error {
	if !ValidatePin(pin) {
		return PinNotValid
	}
	hash, err := HashPin(pin)
	if err != nil {
		return err
	}
	var lockedDevices []string
	err = inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		wasEnabled, err := service.requireManagement(ctx, tx, viewer, true)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE accounts
			SET pin_hash = $2, pin_failed_attempts = 0, pin_locked_until = NULL, pin_updated_at = now(), updated_at = now()
			WHERE id = $1::uuid`, viewer.AccountID, hash); err != nil {
			return err
		}
		// On initial enablement, move other devices on unrestricted profiles to
		// the earliest eligible limited profile when one exists so older clients
		// without PIN UI are not stranded; if none exists, mark them pin_required.
		// On PIN rotation, unlocked devices already used a PIN-capable flow so
		// mark them pin_required. In both cases, clear management windows, clear
		// pending TV approval verification, and end affected live playbacks.
		if !wasEnabled {
			var fallbackID string
			err = tx.QueryRow(ctx, `SELECT id::text FROM profiles
				WHERE account_id = $1::uuid AND hidden_at IS NULL AND limited
				ORDER BY created_at, id LIMIT 1`, viewer.AccountID).Scan(&fallbackID)
			if err == nil {
				rows, err := tx.Query(ctx, `UPDATE devices
					SET profile_id = $3::uuid, pin_required = false, management_until = NULL, last_active_at = now()
					FROM accounts, profiles
					WHERE devices.account_id = $1::uuid
						AND accounts.id = devices.account_id
						AND devices.id <> $2::uuid
						AND profiles.id = (`+actingProfileSQL+`)
						AND NOT profiles.limited
					RETURNING devices.id::text`, viewer.AccountID, viewer.DeviceID, fallbackID)
				if err != nil {
					return err
				}
				lockedDevices, err = pgx.CollectRows(rows, pgx.RowTo[string])
				if err != nil {
					return err
				}
			} else if errors.Is(err, pgx.ErrNoRows) {
				rows, err := tx.Query(ctx, `UPDATE devices SET pin_required = true, management_until = NULL
					FROM accounts, profiles
					WHERE devices.account_id = $1::uuid
						AND accounts.id = devices.account_id
						AND devices.id <> $2::uuid
						AND profiles.id = (`+actingProfileSQL+`)
						AND NOT profiles.limited
					RETURNING devices.id::text`, viewer.AccountID, viewer.DeviceID)
				if err != nil {
					return err
				}
				lockedDevices, err = pgx.CollectRows(rows, pgx.RowTo[string])
				if err != nil {
					return err
				}
			} else {
				return err
			}
		} else {
			rows, err := tx.Query(ctx, `UPDATE devices SET pin_required = true, management_until = NULL
				FROM accounts, profiles
				WHERE devices.account_id = $1::uuid
					AND accounts.id = devices.account_id
					AND devices.id <> $2::uuid
					AND profiles.id = (`+actingProfileSQL+`)
					AND NOT profiles.limited
				RETURNING devices.id::text`, viewer.AccountID, viewer.DeviceID)
			if err != nil {
				return err
			}
			lockedDevices, err = pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE tv_sign_ins SET approved_pin_verified = false
			WHERE approved_account = $1::uuid`, viewer.AccountID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, deviceID := range lockedDevices {
		service.endDevicePlaybacks(ctx, deviceID, accessChangedReason)
	}
	return nil
}

// RemoveProtectionPin disables the account's household PIN guard. It succeeds
// either inside an active browser management period (on a non-limited, unlocked
// profile) or with a fresh one-time management proof from Web OIDC sign-in so a
// parent who forgot the PIN can always remove it with real authentication.
func (service *Service) RemoveProtectionPin(ctx context.Context, viewer Viewer, proof WebProof) error {
	return inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		if proof.Proof != "" {
			if !viewer.Web {
				return ManagementRequired
			}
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
			proofAccount, err := redeemManagementProof(ctx, tx, proof)
			if err != nil {
				return err
			}
			if proofAccount != viewer.AccountID {
				return ProofOtherPerson
			}
		} else {
			if _, err := service.requireManagement(ctx, tx, viewer, true); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE accounts
			SET pin_hash = NULL, pin_failed_attempts = 0, pin_locked_until = NULL, pin_updated_at = now(), updated_at = now()
			WHERE id = $1::uuid`, viewer.AccountID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE devices SET pin_required = false WHERE account_id = $1::uuid`, viewer.AccountID)
		return err
	})
}

// VerifyProtectionPin checks the household PIN for the viewer's device, clears
// pin_required on success, and enforces bounded rate-limiting on misses.
func (service *Service) VerifyProtectionPin(ctx context.Context, viewer Viewer, pin string) error {
	if pin == "" {
		return PinRequired
	}
	var refusal error
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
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
		refusal, err = verifyAccountPin(ctx, tx, viewer.AccountID, pin)
		if err != nil || refusal != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE devices SET pin_required = false, last_active_at = now() WHERE id = $1::uuid`, viewer.DeviceID)
		return err
	})
	if err != nil {
		return err
	}
	return refusal
}

// issueManagementProof stores a one-time fresh OIDC proof for opening a
// browser-only management period or resetting PIN rate-limiting/forgotten PINs.
func (service *Service) issueManagementProof(ctx context.Context, pending Pending, person signedIn, startOrder, endOrder int64) (string, error) {
	proof := randomToken()
	unknownGroups := service.settings.OperatorGroup != "" && !person.groupsKnown
	var warnAccountID string
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		var accountID, state string
		var curGroups []string
		var curStart, curEnd int64
		err := tx.QueryRow(ctx, `SELECT id, state, groups, groups_start_order, groups_end_order
			FROM accounts WHERE issuer = $1 AND subject = $2 FOR UPDATE`,
			service.settings.Issuer, person.subject).Scan(&accountID, &state, &curGroups, &curStart, &curEnd)
		if errors.Is(err, pgx.ErrNoRows) {
			return ProofOtherPerson
		}
		if err != nil {
			return err
		}
		if state == "off" {
			return AccountOff
		}
		markedUnconfirmed, err := service.applySignInInterval(ctx, tx, accountID, person, unknownGroups, curGroups, curStart, curEnd, startOrder, endOrder)
		if err != nil {
			return err
		}
		if markedUnconfirmed {
			warnAccountID = accountID
		}
		// Reset PIN lockout immediately on fresh Web OIDC sign-in.
		if err := resetPinLockout(ctx, tx, accountID); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO sign_in_codes (code_hash, account_id, app, challenge, pending_hash, refresh_sealed, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, now() + $7::interval)`,
			hashOf(proof), accountID, ManagementApp, webChallengePrefix+pending.Challenge, hashOf(pending.State), []byte{}, ProofLife)
		return err
	})
	if err != nil {
		return "", err
	}
	service.warnGroupsUnconfirmed(warnAccountID)
	return proof, nil
}

func redeemManagementProof(ctx context.Context, tx pgx.Tx, proof WebProof) (string, error) {
	if proof.Proof == "" || proof.PendingState == "" {
		return "", SignInEnded
	}
	challenge := webChallengePrefix + base64.RawURLEncoding.EncodeToString(hashOf(proof.PageKey))
	var accountID string
	err := tx.QueryRow(ctx, `DELETE FROM sign_in_codes
		WHERE code_hash = $1 AND app = $2 AND challenge = $3 AND pending_hash = $4 AND expires_at > now()
		RETURNING account_id`,
		hashOf(proof.Proof), ManagementApp, challenge, hashOf(proof.PendingState)).Scan(&accountID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", SignInEnded
	}
	return accountID, err
}

// OpenManagementSession redeems a fresh Web OIDC management proof in this
// browser session. It always resets any PIN lockout/delay immediately, and
// opens the short management period when the browser is on a non-limited,
// unlocked profile.
func (service *Service) OpenManagementSession(ctx context.Context, viewer Viewer, proof WebProof) (ManagementSession, error) {
	if !viewer.Web {
		return ManagementSession{}, ManagementRequired
	}
	var session ManagementSession
	var refusal error
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := lockAccount(ctx, tx, viewer.AccountID); err != nil {
			return err
		}
		var limited, pinRequired, pinEnabled bool
		err := tx.QueryRow(ctx, `SELECT profiles.limited, devices.pin_required, accounts.pin_hash IS NOT NULL
			FROM devices
			JOIN accounts ON `+signedInPredicate+`
			JOIN profiles ON profiles.id = (`+actingProfileSQL+`)
			WHERE devices.id = $1::uuid AND devices.account_id = $2::uuid`,
			viewer.DeviceID, viewer.AccountID).Scan(&limited, &pinRequired, &pinEnabled)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotSignedIn
		}
		if err != nil {
			return err
		}
		proofAccount, err := redeemManagementProof(ctx, tx, proof)
		if err != nil {
			return err
		}
		if proofAccount != viewer.AccountID {
			refusal = ProofOtherPerson
			return nil
		}
		if err := resetPinLockout(ctx, tx, viewer.AccountID); err != nil {
			return err
		}
		session.PinLockoutReset = true
		if limited || (pinEnabled && pinRequired) {
			return nil
		}
		var until time.Time
		err = tx.QueryRow(ctx, `UPDATE devices SET management_until = clock_timestamp() + $2::interval, last_active_at = now()
			WHERE id = $1::uuid RETURNING management_until`,
			viewer.DeviceID, service.settings.managementPeriod()).Scan(&until)
		if err != nil {
			return err
		}
		session.ManagementUntil = &until
		return nil
	})
	if err != nil {
		return ManagementSession{}, err
	}
	if refusal != nil {
		return ManagementSession{}, refusal
	}
	return session, nil
}

// SetProfileLimits sets whether a profile is limited. Making a profile limited
// clears any management window on devices acting as that profile and ends its
// live playbacks.
func (service *Service) SetProfileLimits(ctx context.Context, viewer Viewer, profileID string, limited bool) (Profile, error) {
	if !idShape.MatchString(profileID) {
		return Profile{}, NotAllowed
	}
	var updated Profile
	var pinEnabled, becameLimited bool
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		pinEnabled, err = service.requireManagement(ctx, tx, viewer, false)
		if err != nil {
			return err
		}
		profiles, current, err := lockedProfiles(ctx, tx, viewer)
		if err != nil {
			return err
		}
		people := listed(profiles)
		var target *Profile
		for index := range people {
			if strings.EqualFold(people[index].ID, profileID) {
				target = &people[index]
				break
			}
		}
		if target == nil {
			return NotAllowed
		}
		becameLimited = limited && !target.Limited
		if becameLimited {
			unrestricted := 0
			for _, p := range people {
				if !p.Limited {
					unrestricted++
				}
			}
			if unrestricted <= 1 {
				return NotAllowed
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE profiles SET limited = $2 WHERE id = $1::uuid`, target.ID, limited); err != nil {
			return err
		}
		if becameLimited {
			if _, err := tx.Exec(ctx, `UPDATE devices SET management_until = NULL WHERE account_id = $1::uuid AND profile_id = $2::uuid`,
				viewer.AccountID, target.ID); err != nil {
				return err
			}
		}
		isProtected := pinEnabled && !limited
		updated = Profile{
			ID:          target.ID,
			Name:        target.Name,
			Current:     target.ID == current,
			Limited:     limited,
			Protected:   isProtected,
			PinRequired: isProtected && target.ID != current,
		}
		return nil
	})
	if err != nil {
		return Profile{}, err
	}
	if becameLimited {
		service.endProfilePlaybacks(ctx, updated.ID, accessChangedReason)
	}
	return updated, nil
}

// SetDeviceShared marks or unmarks a device of the viewer's account as shared.
func (service *Service) SetDeviceShared(ctx context.Context, viewer Viewer, deviceID string, shared bool) (Device, error) {
	if !idShape.MatchString(deviceID) {
		return Device{}, DeviceNotFound
	}
	var updated Device
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := service.requireManagement(ctx, tx, viewer, false); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `UPDATE devices SET shared = $3, last_active_at = now()
			FROM accounts
			WHERE devices.id = $1::uuid AND devices.account_id = $2::uuid
				AND accounts.id = devices.account_id AND `+liveDeviceSQL+`
			RETURNING devices.id::text, devices.app, devices.name, devices.created_at, devices.last_used_at,
				devices.shared, (devices.pin_required AND accounts.pin_hash IS NOT NULL), (`+actingProfileSQL+`)::text`,
			deviceID, viewer.AccountID, shared).Scan(
			&updated.ID, &updated.App, &updated.Name, &updated.SignedInAt, &updated.LastUsedAt,
			&updated.Shared, &updated.PinRequired, &updated.ProfileID)
		if errors.Is(err, pgx.ErrNoRows) {
			return DeviceNotFound
		}
		if err != nil {
			return err
		}
		updated.Current = strings.EqualFold(updated.ID, viewer.DeviceID)
		return nil
	})
	if err != nil {
		return Device{}, err
	}
	return updated, nil
}
