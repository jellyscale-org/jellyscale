package people

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"golang.org/x/oauth2"
)

const (
	// WebApp is the device app value for Octave Web sign-ins.
	WebApp = "web"
	// WebIdleLife is how long an unused web sign-in lasts.
	WebIdleLife = 14 * 24 * time.Hour
	// WebMaxLife is the longest a web sign-in lasts after it began.
	WebMaxLife = 30 * 24 * time.Hour

	webChallengePrefix = "web:"
	authTimeSkew       = 60 * time.Second
)

// webCookieHash separates web session cookies from native bearer credentials
// so no release accepts one in place of the other.
func webCookieHash(cookie string) []byte {
	sum := sha256.Sum256([]byte("web sign-in\x00" + cookie))
	return sum[:]
}

// marshalPending serializes a pending sign-in without HTML escaping so
// reserved URL characters such as & do not expand inside the sealed cookie.
func marshalPending(pending Pending) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(pending); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// BeginWeb starts a browser sign-in. It writes nothing to Postgres and asks
// the provider for fresh proof so an open provider session alone never signs
// anyone back in.
func (service *Service) BeginWeb(ctx context.Context, challenge, appState, returnPath string) (authorize, sealed string, err error) {
	return service.beginWeb(ctx, WebApp, "", challenge, appState, returnPath)
}

// BeginWebProving starts a browser sign-in from a TV's code, which also
// carries a proof for approving that code. It reads nothing about the code.
func (service *Service) BeginWebProving(ctx context.Context, code, challenge, appState, returnPath string) (authorize, sealed string, err error) {
	return service.beginWeb(ctx, WebApp, code, challenge, appState, returnPath)
}

// BeginTVProof starts a browser's trip to the provider to prove who the person
// is just then, for approving the TV code given, from a browser already
// signed in. Its proof approves that code only.
func (service *Service) BeginTVProof(ctx context.Context, code, challenge, appState, returnPath string) (authorize, sealed string, err error) {
	return service.beginWeb(ctx, TVApprovalApp, code, challenge, appState, returnPath)
}

// BeginManagementProof starts a browser's trip to the provider to prove who the
// person is just then, opening a short management period in that browser
// session and resetting any household PIN delay.
func (service *Service) BeginManagementProof(ctx context.Context, challenge, appState, returnPath string) (authorize, sealed string, err error) {
	return service.beginWeb(ctx, ManagementApp, "", challenge, appState, returnPath)
}

func (service *Service) beginWeb(ctx context.Context, app, approve, challenge, appState, returnPath string) (authorize, sealed string, err error) {
	provider, err := service.discover(ctx)
	if err != nil {
		return "", "", err
	}
	now := time.Now()
	pending := Pending{
		Web:       true,
		App:       app,
		Approve:   approve,
		Challenge: challenge,
		AppState:  appState,
		Return:    returnPath,
		State:     randomToken(),
		Nonce:     randomToken(),
		Verifier:  oauth2.GenerateVerifier(),
		Started:   now,
		Expires:   now.Add(PendingLife),
	}
	plain, err := marshalPending(pending)
	if err != nil {
		return "", "", err
	}
	oauth := service.oauth(provider)
	authorize = oauth.AuthCodeURL(
		pending.State,
		oidc.Nonce(pending.Nonce),
		oauth2.S256ChallengeOption(pending.Verifier),
		oauth2.SetAuthURLParam("prompt", "login"),
		oauth2.SetAuthURLParam("max_age", "0"),
	)
	return authorize, base64.RawURLEncoding.EncodeToString(service.seal(plain, "pending sign-in")), nil
}

// freshAuthTime reports whether the provider's ID token carries an auth_time
// within the clock-skew window of when the sign-in began and now.
func freshAuthTime(claims map[string]any, started, now time.Time) bool {
	raw, present := claims["auth_time"]
	if !present {
		return false
	}
	seconds, ok := raw.(float64)
	if !ok || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds <= 0 {
		return false
	}
	whole, frac := math.Modf(seconds)
	authTime := time.Unix(int64(whole), int64(frac*float64(time.Second)))
	return !authTime.Before(started.Add(-authTimeSkew)) && !authTime.After(now.Add(authTimeSkew))
}

// FinishWebSignIn exchanges a live web sign-in code, its page key and its
// pending sign-in for a web session cookie and device entry. Any mismatch
// leaves the code row untouched and returns SignInEnded.
func (service *Service) FinishWebSignIn(ctx context.Context, pending Pending, code, pageKey, name string) (string, Device, bool, error) {
	if !pending.Web || pending.State == "" || pending.Challenge == "" {
		return "", Device{}, false, SignInEnded
	}
	pageKeyHash := hashOf(pageKey)
	challenge := base64.RawURLEncoding.EncodeToString(pageKeyHash)
	if subtle.ConstantTimeCompare([]byte(challenge), []byte(pending.Challenge)) != 1 {
		return "", Device{}, false, SignInEnded
	}

	release, acquired, waited := service.createDeviceGate.acquire(ctx, createDeviceWait)
	if !acquired {
		if ctx.Err() != nil {
			if waited {
				return "", Device{}, false, Failure{
					Refusal: TooBusy,
					Cause:   "the sign-in stopped while waiting at the sign-in request bound",
					Bound:   "the sign-in request bound was reached",
				}
			}
			return "", Device{}, false, ctx.Err()
		}
		return "", Device{}, false, Failure{Refusal: TooBusy, Cause: "the sign-in request bound was reached"}
	}
	defer release()

	sessionCookie := randomToken()
	device := Device{App: WebApp, Name: cleanDeviceName(name), Current: true}
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		// The account is locked before the code is touched, the order in which
		// ending an account's sign-ins takes them.
		var accountID, state string
		var groupsRecheck, pinEnabled bool
		err := tx.QueryRow(ctx, `SELECT id, state, groups_recheck, pin_hash IS NOT NULL FROM accounts WHERE id = (SELECT account_id FROM sign_in_codes WHERE code_hash = $1) FOR UPDATE`,
			hashOf(code)).Scan(&accountID, &state, &groupsRecheck, &pinEnabled)
		if errors.Is(err, pgx.ErrNoRows) {
			return SignInEnded
		}
		if err != nil {
			return err
		}
		var sealed []byte
		err = tx.QueryRow(ctx, `DELETE FROM sign_in_codes
			WHERE code_hash = $1 AND app = 'web' AND challenge = $2 AND pending_hash = $3 AND expires_at > now()
			RETURNING refresh_sealed`,
			hashOf(code), webChallengePrefix+challenge, hashOf(pending.State)).Scan(&sealed)
		if errors.Is(err, pgx.ErrNoRows) {
			return SignInEnded
		}
		if err != nil {
			return err
		}
		if state == "off" {
			return AccountOff
		}
		// A fresh Web OIDC sign-in resets any household PIN lockout immediately.
		if err := resetPinLockout(ctx, tx, accountID); err != nil {
			return err
		}
		err = tx.QueryRow(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash, page_key_hash, name, pin_required, management_until)
			SELECT account_id, id, $2, $3, $4, $5, $6, $7, ($8 AND NOT limited),
				CASE WHEN $8 THEN NULL ELSE clock_timestamp() + $9::interval END
			FROM profiles
			WHERE account_id = $1 AND hidden_at IS NULL
			ORDER BY (CASE WHEN $8 THEN limited ELSE false END) DESC, created_at, id LIMIT 1
			RETURNING devices.id, devices.created_at, devices.last_used_at, devices.shared, (devices.pin_required AND $8)`,
			accountID, WebApp, service.settings.Issuer, service.settings.ClientID, webCookieHash(sessionCookie), pageKeyHash, device.Name, pinEnabled, service.settings.managementPeriod()).
			Scan(&device.ID, &device.SignedInAt, &device.LastUsedAt, &device.Shared, &device.PinRequired)
		if err != nil {
			return err
		}
		return service.storeGrant(ctx, tx, accountID, sealed, groupsRecheck)
	})
	if err != nil {
		return "", Device{}, waited, err
	}
	return sessionCookie, device, waited, nil
}

// WebViewerOf reads the web sign-in named by a browser's session cookie and
// verifies its page key in constant time before recording use.
func (service *Service) WebViewerOf(ctx context.Context, cookie, pageKey string) (Viewer, error) {
	viewer, shouldDrop, err := service.readWebViewer(ctx, cookie, pageKey)
	if err != nil {
		return Viewer{}, err
	}
	if shouldDrop && service.maybeDropIdleSharedDevice(ctx, viewer.AccountID, viewer.DeviceID) {
		viewer, _, err = service.readWebViewer(ctx, cookie, pageKey)
		if err != nil {
			return Viewer{}, err
		}
	}
	return viewer, nil
}

func (service *Service) readWebViewer(ctx context.Context, cookie, pageKey string) (Viewer, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var viewer Viewer
	var pageKeyHash []byte
	var issuer, subject string
	var groups []string
	var recordUse, shouldDrop bool
	err := service.pool.QueryRow(ctx, `SELECT devices.id, devices.account_id, a.id, devices.page_key_hash,
		accounts.issuer, accounts.subject, accounts.groups,
		devices.last_used_at < now() - interval '5 minutes',
		accounts.approved, accounts.pin_hash IS NOT NULL, p.limited, devices.pin_required, devices.shared, devices.last_active_at,
		(devices.shared AND accounts.pin_hash IS NOT NULL AND NOT p.limited AND NOT devices.pin_required AND devices.last_active_at <= clock_timestamp() - $2::interval)
		FROM (SELECT * FROM devices WHERE credential_hash = $1 AND app = 'web') devices
		JOIN accounts ON `+signedInPredicate+`
		JOIN LATERAL (SELECT `+actingProfileSQL+` AS id) a ON true
		JOIN profiles p ON p.id = a.id`, webCookieHash(cookie), service.settings.sharedIdleLimit()).
		Scan(&viewer.DeviceID, &viewer.AccountID, &viewer.ProfileID, &pageKeyHash, &issuer, &subject, &groups, &recordUse,
			&viewer.AccountApproved, &viewer.PinEnabled, &viewer.Limited, &viewer.PinRequired, &viewer.Shared, &viewer.LastActiveAt, &shouldDrop)
	if errors.Is(err, pgx.ErrNoRows) {
		return Viewer{}, false, NotSignedIn
	}
	if err != nil {
		return Viewer{}, false, err
	}
	if subtle.ConstantTimeCompare(hashOf(pageKey), pageKeyHash) != 1 {
		return Viewer{}, false, NotSignedIn
	}
	viewer.Web = true
	viewer.App = WebApp
	viewer.PinRequired = viewer.PinEnabled && viewer.PinRequired
	viewer.IsOperator = isOperator(service.settings.Identity, issuer, subject, groups) && !viewer.Limited && !viewer.PinRequired
	if recordUse {
		service.recordLastUse(viewer.DeviceID)
	}
	return viewer, shouldDrop, nil
}
