package people

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	CodeEnded        Refusal = "code-ended"
	ProofOtherPerson Refusal = "proof-other-person"
	CannotApprove    Refusal = "cannot-approve"
	TooManyCodes     Refusal = "too-many-codes"
)

const (
	// TVApprovalApp is the app value of a browser's proof for approving a TV.
	TVApprovalApp = "tv-approval"
	// TVPollAfter is how often a TV asks whether its code is approved.
	TVPollAfter = 5 * time.Second
	// ProofLife is how long a browser's proof for approving a TV lasts from
	// the provider's return, apart from a sign-in code's minute.
	ProofLife = 5 * time.Minute

	tvCodeLetters  = "BCDFGHJKLMNPQRSTVWXZ"
	tvCodeLength   = 8
	tvCodeLife     = 10 * time.Minute
	tvCodesWaiting = 1000
	tvMissLimit    = 10
	tvMissWindow   = 10 * time.Minute
	tvGateMaxConns = 4
	tvGateWait     = 500 * time.Millisecond
	// A clash with a waiting code is about one in 26 million at the bound.
	tvCodeTries = 5
)

var (
	tvApps    = []string{"android-tv"}
	phoneApps = []string{"android-mobile", "apple-mobile"}
)

// IsTVApp says whether app is a TV app's value.
func IsTVApp(app string) bool { return slices.Contains(tvApps, app) }

// NormalizeTVCode reads a code as a person may type it: in any letter case,
// with hyphens and spaces ignored. It returns the eight letters alone.
func NormalizeTVCode(typed string) (string, bool) {
	code := strings.ToUpper(strings.NewReplacer("-", "", " ", "").Replace(typed))
	if len(code) != tvCodeLength {
		return "", false
	}
	for _, letter := range code {
		if !strings.ContainsRune(tvCodeLetters, letter) {
			return "", false
		}
	}
	return code, true
}

// shownTVCode is a code as the TV shows it: two groups of four.
func shownTVCode(code string) string { return code[:4] + "-" + code[4:] }

func newTVCode() string {
	var code strings.Builder
	for code.Len() < tvCodeLength {
		var random [1]byte
		_, _ = rand.Read(random[:]) // It never fails.
		// 240 is the largest multiple of 20 below 256, so every letter is as likely.
		if random[0] < 240 {
			code.WriteByte(tvCodeLetters[int(random[0])%len(tvCodeLetters)])
		}
	}
	return code.String()
}

// TVSignIn is a code a TV shows, and when it ends.
type TVSignIn struct {
	Code      string
	ExpiresAt time.Time
}

// TVApproval is what a waiting code says of the TV that asked for it: what the
// TV said of itself, not something the server proved.
type TVApproval struct {
	Code      string
	App       string
	Name      *string
	ExpiresAt time.Time
}

// TVFinish is a TV's sign-in once approved, or, with no credential, when the
// code it still waits with ends.
type TVFinish struct {
	Credential string
	Device     Device
	ExpiresAt  time.Time
}

// enterTVGate takes one of the replica's few places for TV sign-ins, which a
// flood of them can fill without holding anyone else's database connections.
func (service *Service) enterTVGate(ctx context.Context) (func(), bool, error) {
	release, acquired, waited := service.tvGate.acquire(ctx, tvGateWait)
	if acquired {
		return release, waited, nil
	}
	if ctx.Err() == nil {
		return nil, false, Failure{Refusal: TooBusy, Cause: "the TV sign-in request bound was reached", RetryAfter: time.Second}
	}
	if waited {
		return nil, false, Failure{
			Refusal:    TooBusy,
			Cause:      "the TV sign-in stopped while waiting at the TV sign-in request bound",
			Bound:      "the TV sign-in request bound was reached",
			RetryAfter: time.Second,
		}
	}
	return nil, false, ctx.Err()
}

// StartTVSignIn gives a TV a code to show. challenge is the base64url SHA-256
// of a verifier only the TV holds. It also says whether the caller had to wait
// at the TV sign-in request bound.
func (service *Service) StartTVSignIn(ctx context.Context, app, challenge, name string) (TVSignIn, bool, error) {
	challengeHash, err := base64.RawURLEncoding.DecodeString(challenge)
	if err != nil || len(challengeHash) != sha256.Size {
		return TVSignIn{}, false, SignInEnded
	}
	release, waited, err := service.enterTVGate(ctx)
	if err != nil {
		return TVSignIn{}, waited, err
	}
	defer release()

	var started TVSignIn
	err = inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		// Its own statement, so that nothing queues for the lock while it holds a connection.
		var free bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('tv-code-bound', 0))`).Scan(&free); err != nil {
			return err
		}
		if !free {
			return Failure{Refusal: TooBusy, Cause: "another TV start was counting the waiting codes", RetryAfter: time.Second}
		}
		var waiting int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM tv_sign_ins WHERE expires_at > now()`).Scan(&waiting); err != nil {
			return err
		}
		if waiting >= tvCodesWaiting {
			return Failure{Refusal: TooBusy, Cause: "the TV code bound was reached", RetryAfter: time.Minute}
		}
		for range tvCodeTries {
			code := newTVCode()
			// A code ended long enough ago that it is no longer remembered is taken over.
			err := tx.QueryRow(ctx, `INSERT INTO tv_sign_ins (code, challenge, app, name, expires_at)
				VALUES ($1, $2, $3, $4, now() + $5::interval)
				ON CONFLICT (code) DO UPDATE SET challenge = excluded.challenge, app = excluded.app, name = excluded.name,
					expires_at = excluded.expires_at, approved_account = NULL, approved_profile = NULL, approved_pin_verified = false
				WHERE tv_sign_ins.expires_at <= now() - $6::interval
				RETURNING expires_at`, code, challengeHash, app, cleanDeviceName(name), tvCodeLife, tvMissWindow).Scan(&started.ExpiresAt)
			if errors.Is(err, pgx.ErrNoRows) {
				continue
			}
			started.Code = shownTVCode(code)
			return err
		}
		return errors.New("every new TV code was already waiting")
	})
	return started, waited, err
}

// FinishTVSignIn gives a TV its credential once its code is approved, to the
// verifier of its challenge only. While it waits, the answer has no credential.
// It also says whether the caller had to wait at the TV sign-in request bound.
func (service *Service) FinishTVSignIn(ctx context.Context, typed, verifier string) (TVFinish, bool, error) {
	code, ok := NormalizeTVCode(typed)
	if !ok {
		return TVFinish{}, false, SignInEnded
	}
	release, waited, err := service.enterTVGate(ctx)
	if err != nil {
		return TVFinish{}, waited, err
	}
	defer release()

	var challenge []byte
	var approvedAccount *string
	var finished TVFinish
	readCtx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	err = service.pool.QueryRow(readCtx, `SELECT challenge, approved_account, expires_at FROM tv_sign_ins WHERE code = $1 AND expires_at > now()`, code).
		Scan(&challenge, &approvedAccount, &finished.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return TVFinish{}, waited, SignInEnded
	}
	if err != nil {
		return TVFinish{}, waited, err
	}
	if subtle.ConstantTimeCompare(hashOf(verifier), challenge) != 1 {
		return TVFinish{}, waited, SignInEnded
	}
	if approvedAccount == nil {
		return finished, waited, nil
	}

	finished.Credential = randomToken()
	finished.Device.Current = true
	err = inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		// The account is locked before the code is touched, the order in which
		// ending an account's sign-ins takes them.
		var state string
		var pinEnabled bool
		if err := tx.QueryRow(ctx, `SELECT state, pin_hash IS NOT NULL FROM accounts WHERE id = $1 FOR UPDATE`, *approvedAccount).Scan(&state, &pinEnabled); err != nil {
			return err
		}
		// The code ends now, and is remembered a while so that trying it isn't a miss.
		var profileID string
		var pinVerified bool
		err := tx.QueryRow(ctx, `UPDATE tv_sign_ins SET expires_at = now()
			WHERE code = $1 AND challenge = $2 AND approved_account = $3 AND expires_at > now()
			RETURNING app, name, approved_profile, approved_pin_verified`, code, challenge, *approvedAccount).Scan(&finished.Device.App, &finished.Device.Name, &profileID, &pinVerified)
		if errors.Is(err, pgx.ErrNoRows) {
			return SignInEnded
		}
		if err != nil {
			return err
		}
		if state == "off" {
			return AccountOff
		}
		// When PIN protection is enabled, never land on a protected profile
		// without approval verification; if the approved person was removed,
		// prefer a limited profile before marking the TV pin_required.
		var chosenID string
		var chosenLimited bool
		err = tx.QueryRow(ctx, `SELECT id::text, limited FROM profiles
			WHERE account_id = $1 AND hidden_at IS NULL
			ORDER BY (id = $2::uuid) DESC, (CASE WHEN $3 THEN limited ELSE false END) DESC, created_at, id LIMIT 1`,
			*approvedAccount, profileID, pinEnabled).Scan(&chosenID, &chosenLimited)
		if err != nil {
			return err
		}
		pinRequired := pinEnabled && !chosenLimited && !(pinVerified && strings.EqualFold(chosenID, profileID))
		return tx.QueryRow(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash, name, pin_required)
			VALUES ($1, $2::uuid, $3, $4, $5, $6, $7, $8)
			RETURNING id, created_at, last_used_at, shared, (pin_required AND $9)`,
			*approvedAccount, chosenID, finished.Device.App, service.settings.Issuer, service.settings.ClientID, hashOf(finished.Credential), finished.Device.Name, pinRequired, pinEnabled).
			Scan(&finished.Device.ID, &finished.Device.SignedInAt, &finished.Device.LastUsedAt, &finished.Device.Shared, &finished.Device.PinRequired)
	})
	if err != nil {
		return TVFinish{}, waited, err
	}
	service.log().Info("A TV sign-in finished", "device", tvDeviceName(finished.Device.Name), "code", maskedTVCode(code))
	return finished, waited, nil
}

// mayApprove says whether a device may approve a TV: a web sign-in, with a
// proof, or a phone app. A TV never approves another.
func mayApprove(viewer Viewer) bool {
	return viewer.Web || slices.Contains(phoneApps, viewer.App)
}

// FindTVApproval shows what is asking to be signed in with a code, before
// anything is approved. A code no TV waits with is a miss for the viewer.
func (service *Service) FindTVApproval(ctx context.Context, viewer Viewer, typed string) (TVApproval, error) {
	if !mayApprove(viewer) {
		return TVApproval{}, CannotApprove
	}
	code, ok := NormalizeTVCode(typed)
	if !ok {
		return TVApproval{}, CodeEnded
	}
	found := TVApproval{Code: shownTVCode(code)}
	var refusal error
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := lockApprover(ctx, tx, viewer, code); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `SELECT app, name, expires_at FROM tv_sign_ins WHERE code = $1 AND expires_at > now() AND approved_account IS NULL`, code).
			Scan(&found.App, &found.Name, &found.ExpiresAt)
		if errors.Is(err, pgx.ErrNoRows) {
			refusal = CodeEnded
			return recordMiss(ctx, tx, viewer.AccountID, code)
		}
		return err
	})
	if err != nil {
		return TVApproval{}, err
	}
	if refusal != nil {
		return TVApproval{}, refusal
	}
	return found, nil
}

// WebProof is what a browser brings to approve a TV: the proof from its trip
// to the provider, the page key of its sign-in, and the state of the pending
// sign-in its cookie holds, empty when it holds none.
type WebProof struct {
	Proof        string
	PageKey      string
	PendingState string
}

// TVApprovalOptions are optional starting-profile and PIN guard fields sent
// when approving a TV.
type TVApprovalOptions struct {
	ProfileID string
	Pin       string
}

// ApproveTVSignIn signs the TV waiting with a code in as the viewer, once the
// TV collects it. A web sign-in needs its proof, which this uses up whatever
// the answer; a phone app needs none.
func (service *Service) ApproveTVSignIn(ctx context.Context, viewer Viewer, typed string, proof WebProof) error {
	return service.ApproveTVSignInWithOptions(ctx, viewer, typed, proof, TVApprovalOptions{})
}

// ApproveTVSignInWithOptions is ApproveTVSignIn with optional starting profile
// and household PIN guard verification.
func (service *Service) ApproveTVSignInWithOptions(ctx context.Context, viewer Viewer, typed string, proof WebProof, opts TVApprovalOptions) error {
	if !mayApprove(viewer) {
		return CannotApprove
	}
	code, ok := NormalizeTVCode(typed)
	if !ok {
		return CodeEnded
	}
	var refusal error
	var name *string
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		groupsRecheck, err := lockApprover(ctx, tx, viewer, code)
		if err != nil {
			return err
		}
		var approverProfile string
		var approverLimited, approverPinRequired, pinEnabled bool
		var managementUntil *time.Time
		var now time.Time
		err = tx.QueryRow(ctx, `SELECT (`+actingProfileSQL+`)::text, profiles.limited, devices.pin_required,
				accounts.pin_hash IS NOT NULL, devices.management_until, clock_timestamp()
			FROM devices
			JOIN accounts ON `+signedInPredicate+`
			JOIN profiles ON profiles.id = (`+actingProfileSQL+`)
			WHERE devices.id = $1::uuid AND devices.account_id = $2::uuid`,
			viewer.DeviceID, viewer.AccountID).Scan(&approverProfile, &approverLimited, &approverPinRequired, &pinEnabled, &managementUntil, &now)
		if errors.Is(err, pgx.ErrNoRows) {
			return NotSignedIn
		}
		if err != nil {
			return err
		}
		if approverLimited {
			return LimitedProfile
		}
		if pinEnabled && approverPinRequired {
			return PinRequired
		}
		var proofAccount string
		var sealed []byte
		if viewer.Web {
			proofAccount, sealed, err = redeemProof(ctx, tx, code, proof)
			if err != nil {
				return err
			}
		}
		if viewer.Web && proofAccount != viewer.AccountID {
			refusal = ProofOtherPerson
			return nil
		}
		var chosenProfile string
		var pinVerified bool
		if opts.ProfileID != "" {
			if !idShape.MatchString(opts.ProfileID) {
				refusal = ErrProfileNotAvailable
				return nil
			}
			var targetLimited bool
			err = tx.QueryRow(ctx, `SELECT id::text, limited FROM profiles
				WHERE id = $1::uuid AND account_id = $2::uuid AND hidden_at IS NULL`,
				opts.ProfileID, viewer.AccountID).Scan(&chosenProfile, &targetLimited)
			if errors.Is(err, pgx.ErrNoRows) {
				refusal = ErrProfileNotAvailable
				return nil
			}
			if err != nil {
				return err
			}
			if pinEnabled && !targetLimited {
				hasManagement := viewer.Web && managementUntil != nil && managementUntil.After(now)
				if !hasManagement {
					refusal, err = verifyAccountPin(ctx, tx, viewer.AccountID, opts.Pin)
					if err != nil || refusal != nil {
						return err
					}
				}
				pinVerified = true
			}
		} else if pinEnabled {
			// Default to the earliest listed limited profile when protection is
			// enabled. If none exists, start unverified so the TV prompts for PIN.
			err = tx.QueryRow(ctx, `SELECT id::text FROM profiles
				WHERE account_id = $1::uuid AND hidden_at IS NULL
				ORDER BY limited DESC, created_at, id LIMIT 1`, viewer.AccountID).Scan(&chosenProfile)
			if err != nil {
				return err
			}
			pinVerified = false
		} else {
			chosenProfile = approverProfile
		}
		err = tx.QueryRow(ctx, `UPDATE tv_sign_ins SET approved_account = $2, approved_profile = $3, approved_pin_verified = $4
			WHERE code = $1 AND expires_at > now() AND approved_account IS NULL
			RETURNING name`, code, viewer.AccountID, chosenProfile, pinVerified).Scan(&name)
		if errors.Is(err, pgx.ErrNoRows) {
			refusal = CodeEnded
			return recordMiss(ctx, tx, viewer.AccountID, code)
		}
		if err != nil {
			return err
		}
		// A proof carried by a web sign-in has an empty seal: its grant was kept
		// once, with the sign-in.
		if !viewer.Web || len(sealed) == 0 {
			return nil
		}
		return service.storeGrant(ctx, tx, viewer.AccountID, sealed, groupsRecheck)
	})
	if err != nil {
		return err
	}
	if refusal != nil {
		return refusal
	}
	service.log().Info("A TV sign-in was approved", "device", tvDeviceName(name), "code", maskedTVCode(code))
	return nil
}

// maskedTVCode is all of a TV code an operator log may name: its last two letters.
func maskedTVCode(code string) string { return "…" + code[len(code)-2:] }

// tvDeviceName is a TV's own name for itself, empty when it gave none.
func tvDeviceName(name *string) string {
	if name == nil {
		return ""
	}
	return *name
}

// lockApprover takes the approver's account, so that its tries are counted
// one at a time and a device signed out meanwhile approves nothing, and turns
// away an account with too many misses trying a code it hasn't missed yet. It
// says whether the account's groups are being checked again, for a grant kept
// with the approval.
func lockApprover(ctx context.Context, tx pgx.Tx, viewer Viewer, code string) (bool, error) {
	var groupsRecheck bool
	err := tx.QueryRow(ctx, `SELECT groups_recheck FROM accounts WHERE id = $1 FOR UPDATE`, viewer.AccountID).Scan(&groupsRecheck)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, NotSignedIn
	}
	if err != nil {
		return false, err
	}
	signedIn, err := deviceSignedIn(ctx, tx, viewer.DeviceID)
	if err != nil {
		return false, err
	}
	if !signedIn {
		return false, NotSignedIn
	}
	var limited, pinRequired bool
	err = tx.QueryRow(ctx, `SELECT profiles.limited, (devices.pin_required AND accounts.pin_hash IS NOT NULL)
		FROM devices
		JOIN accounts ON accounts.id = devices.account_id
		JOIN profiles ON profiles.id = (`+actingProfileSQL+`)
		WHERE devices.id = $1::uuid`, viewer.DeviceID).Scan(&limited, &pinRequired)
	if err != nil {
		return false, err
	}
	if limited {
		return false, LimitedProfile
	}
	if pinRequired {
		return false, PinRequired
	}
	var misses int
	var untilFewer float64
	var missedBefore bool
	err = tx.QueryRow(ctx, `SELECT count(*), coalesce(extract(epoch FROM min(at) + $2::interval - now()), 0)::float8, coalesce(bool_or(code = $3), false)
		FROM tv_code_misses WHERE account_id = $1 AND at > now() - $2::interval`, viewer.AccountID, tvMissWindow, code).Scan(&misses, &untilFewer, &missedBefore)
	if err != nil {
		return false, err
	}
	if misses >= tvMissLimit && !missedBefore {
		wait := time.Duration(math.Ceil(untilFewer)) * time.Second
		return false, Failure{Refusal: TooManyCodes, Cause: "an account tried too many codes that matched no TV", RetryAfter: wait}
	}
	return groupsRecheck, nil
}

// recordMiss counts a code that matched no TV against the account that tried
// it, once: trying the same code again tells a guesser nothing more. A code a
// TV really held within the window is no miss: it was approved already, by a
// double tap or by someone else, or ended while the person was typing it.
func recordMiss(ctx context.Context, tx pgx.Tx, accountID, code string) error {
	_, err := tx.Exec(ctx, `INSERT INTO tv_code_misses (account_id, code, at) SELECT $1, $2, now()
		WHERE NOT EXISTS (SELECT 1 FROM tv_code_misses WHERE account_id = $1 AND code = $2 AND at > now() - $3::interval)
		AND NOT EXISTS (SELECT 1 FROM tv_sign_ins WHERE code = $2 AND expires_at > now() - $3::interval)`, accountID, code, tvMissWindow)
	return err
}

// redeemProof uses up a browser's proof for code, and says whose it is. Only
// a live proof for this code, made from this browser's pending sign-in and page
// key, is found.
func redeemProof(ctx context.Context, tx pgx.Tx, code string, proof WebProof) (string, []byte, error) {
	if proof.Proof == "" || proof.PendingState == "" {
		return "", nil, SignInEnded
	}
	challenge := webChallengePrefix + base64.RawURLEncoding.EncodeToString(hashOf(proof.PageKey))
	var accountID string
	var sealed []byte
	err := tx.QueryRow(ctx, `DELETE FROM sign_in_codes
		WHERE code_hash = $1 AND app = $2 AND challenge = $3 AND pending_hash = $4 AND tv_code = $5 AND expires_at > now()
		RETURNING account_id, refresh_sealed`,
		hashOf(proof.Proof), TVApprovalApp, challenge, hashOf(proof.PendingState), code).Scan(&accountID, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, SignInEnded
	}
	return accountID, sealed, err
}
