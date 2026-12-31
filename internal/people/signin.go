package people

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"golang.org/x/oauth2"
)

const (
	// PendingLife is how long a person has at the provider.
	PendingLife = 10 * time.Minute
	// usedSignInLife adds a 1-minute clock-skew margin over PendingLife, applied
	// using Postgres's clock on both insert and tidy deletion.
	usedSignInLife       = 11 * time.Minute
	codeLife             = 60 * time.Second
	maxProviderCodeBytes = 4096
	// grantsKept is the most provider tokens kept for one account.
	grantsKept = 5
)

// Pending is a sign-in begun in a browser and not yet returned. It is kept
// sealed in that browser, so the server stores nothing for it.
type Pending struct {
	Web       bool   `json:",omitempty"`
	App       string // The app value the sign-in was started for.
	Challenge string // Of the verifier or page key only that app holds.
	AppState  string // The app's own, returned to it unchanged; never sent to the provider.
	Return    string `json:",omitempty"` // Cleaned web return path and query.
	Approve   string `json:",omitempty"` // The TV code a web proof is for, from an approve trip or carried by a web sign-in.
	State     string
	Nonce     string
	Verifier  string    // The server's own PKCE verifier at the provider.
	Started   time.Time `json:",omitzero"`
	Expires   time.Time
}

// Begin starts a sign-in. It returns the provider address to send the browser
// to, and the sealed pending sign-in for that browser to keep.
func (service *Service) Begin(ctx context.Context, app, challenge, appState string) (authorize, sealed string, err error) {
	provider, err := service.discover(ctx)
	if err != nil {
		return "", "", err
	}
	pending := Pending{
		App:       app,
		Challenge: challenge,
		AppState:  appState,
		State:     randomToken(),
		Nonce:     randomToken(),
		Verifier:  oauth2.GenerateVerifier(),
		Expires:   time.Now().Add(PendingLife),
	}
	plain, err := json.Marshal(pending)
	if err != nil {
		return "", "", err
	}
	oauth := service.oauth(provider)
	// prompt=consent has the person press Allow even with a live provider
	// session, so that no sign-in happens unseen.
	authorize = oauth.AuthCodeURL(pending.State, oidc.Nonce(pending.Nonce), oauth2.S256ChallengeOption(pending.Verifier), oauth2.SetAuthURLParam("prompt", "consent"))
	return authorize, base64.RawURLEncoding.EncodeToString(service.seal(plain, "pending sign-in")), nil
}

// OpenPending reads what Begin sealed.
func (service *Service) OpenPending(sealed string) (Pending, error) {
	data, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil {
		return Pending{}, SignInEnded
	}
	plain, err := service.open(data, "pending sign-in")
	if err != nil {
		return Pending{}, SignInEnded
	}
	var pending Pending
	if err := json.Unmarshal(plain, &pending); err != nil {
		return Pending{}, SignInEnded
	}
	return pending, nil
}

// signedIn is what the provider said of the person who just signed in.
type signedIn struct {
	subject      string
	name         string
	email        string
	groups       []string
	groupsKnown  bool
	refreshToken string
}

// singleQueryParam returns the single value for a query parameter matched
// across all letter cases. ok is false when the parameter appears more than once.
func singleQueryParam(values url.Values, name string) (string, bool) {
	var found []string
	for key, items := range values {
		if strings.EqualFold(key, name) {
			found = append(found, items...)
		}
	}
	if len(found) > 1 {
		return "", false
	}
	if len(found) == 0 {
		return "", true
	}
	return found[0], true
}

// MatchPendingReturn reports whether the provider's answer has single-valued
// sign-in parameters and a state matching the pending sign-in.
func MatchPendingReturn(pending Pending, answer url.Values) (cause string, matched bool) {
	state, stateOK := singleQueryParam(answer, "state")
	_, errorOK := singleQueryParam(answer, "error")
	_, codeOK := singleQueryParam(answer, "code")
	if !stateOK || !errorOK || !codeOK {
		return "the provider answer repeated a sign-in parameter", false
	}
	if pending.State == "" || state != pending.State {
		return "the provider answer's state did not match the pending sign-in", false
	}
	return "", true
}

// Issued is what a provider's return gives the browser: the one-time code
// the app exchanges for its credential, a proof for approving a TV, or both
// for a web sign-in started from a TV's code.
type Issued struct {
	Code  string
	Proof string
}

// Finish takes the provider's return for a pending sign-in, and returns what
// it issued, plus whether the caller had to wait at the provider sign-in bound.
func (service *Service) Finish(ctx context.Context, pending Pending, answer url.Values) (Issued, bool, error) {
	if _, matched := MatchPendingReturn(pending, answer); !matched {
		return Issued{}, false, SignInEnded
	}
	if time.Now().After(pending.Expires) {
		return Issued{}, false, SignInEnded
	}
	failed, _ := singleQueryParam(answer, "error")
	code, _ := singleQueryParam(answer, "code")
	if failed != "" {
		return Issued{}, false, Failure{Refusal: refusalFor(failed), Cause: "the provider sent the browser back with " + codeWords(failed)}
	}
	if code == "" {
		return Issued{}, false, unavailable("the provider sent the browser back with no code")
	}
	if len(code) > maxProviderCodeBytes {
		return Issued{}, false, SignInEnded
	}

	release, acquired, waited := service.exchangeGate.acquire(ctx, exchangeQueueWait)
	if !acquired {
		if ctx.Err() != nil {
			if waited {
				return Issued{}, false, Failure{
					Refusal: TooBusy,
					Cause:   "the sign-in stopped while waiting at the provider sign-in bound",
					Bound:   "the provider sign-in bound was reached",
				}
			}
			return Issued{}, false, ctx.Err()
		}
		return Issued{}, false, Failure{Refusal: TooBusy, Cause: "the provider sign-in bound was reached"}
	}
	defer release()

	startOrder, err := service.claimPending(ctx, pending.State)
	if err != nil {
		return Issued{}, waited, err
	}
	person, err := service.exchange(ctx, pending, code)
	if err != nil {
		return Issued{}, waited, err
	}
	endOrder, err := service.nextGroupsOrder(ctx)
	if err != nil {
		return Issued{}, waited, err
	}
	if pending.App == TVApprovalApp {
		proof, err := service.issueProof(ctx, pending, person, startOrder, endOrder)
		return Issued{Proof: proof}, waited, err
	}
	if pending.App == ManagementApp {
		proof, err := service.issueManagementProof(ctx, pending, person, startOrder, endOrder)
		return Issued{Proof: proof}, waited, err
	}
	issued, err := service.issueCode(ctx, pending, person, startOrder, endOrder)
	return issued, waited, err
}

// claimPending records the pending sign-in's state hash once cluster-wide and
// allocates the start order of this provider exchange in one round-trip.
func (service *Service) claimPending(ctx context.Context, pendingState string) (int64, error) {
	if pendingState == "" {
		return 0, SignInEnded
	}
	queryCtx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var startOrder int64
	err := service.pool.QueryRow(queryCtx, `INSERT INTO used_sign_ins (pending_hash, expires_at)
		VALUES ($1, now() + $2::interval)
		ON CONFLICT DO NOTHING
		RETURNING nextval('accounts_groups_order_seq')`, hashOf(pendingState), usedSignInLife).Scan(&startOrder)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, SignInEnded
	}
	return startOrder, err
}

// exchange redeems the provider's code, once, and checks what it gives.
func (service *Service) exchange(ctx context.Context, pending Pending, code string) (signedIn, error) {
	provider, err := service.discover(ctx)
	if err != nil {
		return signedIn{}, err
	}
	oauth := service.oauth(provider)
	token, err := oauth.Exchange(service.withClient(ctx), code, oauth2.VerifierOption(pending.Verifier))
	if code := verdictCode(err); code != "" {
		return signedIn{}, Failure{Refusal: refusalFor(code), Cause: failureWords(err)}
	}
	if err != nil {
		return signedIn{}, unavailable(failureWords(err))
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok {
		return signedIn{}, unavailable("the provider gave no ID token")
	}
	idToken, err := service.verify(ctx, provider, raw)
	if err != nil {
		return signedIn{}, err
	}
	if idToken.Nonce != pending.Nonce {
		return signedIn{}, SignInEnded
	}
	if token.RefreshToken == "" {
		return signedIn{}, ProviderCannotRenew
	}
	// A person may untick a permission. Without the groups one, an operator
	// would silently be let in as a viewer.
	granted, _ := token.Extra("scope").(string)
	if service.settings.OperatorGroup != "" && granted != "" && !slices.Contains(strings.Fields(granted), service.settings.GroupsScope) {
		return signedIn{}, PermissionLeftOut
	}
	claims := map[string]any{}
	if err := idToken.Claims(&claims); err != nil || idToken.Subject == "" {
		return signedIn{}, unavailable("the ID token names nobody")
	}
	if pending.Web && !freshAuthTime(claims, pending.Started, time.Now()) {
		return signedIn{}, ProviderDidNotAsk
	}
	groups, known, err := service.groups(ctx, provider, claims, token, idToken.Subject)
	if err != nil {
		var failure Failure
		if errors.As(err, &failure) {
			return signedIn{}, failure
		}
		return signedIn{}, unavailable("the provider's userinfo could not be read")
	}
	name, _ := claims[service.settings.NameClaim].(string)
	email, _ := claims["email"].(string)
	return signedIn{
		subject:      idToken.Subject,
		name:         cleanAccountText(name, maxAccountNameRunes),
		email:        cleanAccountText(email, maxEmailRunes),
		groups:       normalizeGroups(groups),
		groupsKnown:  known,
		refreshToken: token.RefreshToken,
	}, nil
}

// issueCode finds or makes the person's account and profile, applies the
// learned interval under the account lock, and stores the one-time code.
func (service *Service) issueCode(ctx context.Context, pending Pending, person signedIn, startOrder, endOrder int64) (Issued, error) {
	issued := Issued{Code: randomToken()}
	// A web sign-in started from a TV's code carries that code's proof.
	if pending.Web && pending.Approve != "" {
		issued.Proof = randomToken()
	}
	unknownGroups := service.settings.OperatorGroup != "" && !person.groupsKnown
	var warnAccountID string
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		var accountID, state string
		insertStart, insertEnd, insertRecheck := startOrder, endOrder, false
		if unknownGroups {
			insertStart, insertEnd, insertRecheck = 0, 0, true
		}
		newAccountApproved := !service.settings.NewAccountsSeeNothing ||
			isOperator(service.settings.Identity, service.settings.Issuer, person.subject, person.groups)
		err := tx.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, name, email, groups, groups_start_order, groups_end_order, groups_recheck, approved)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT (issuer, subject) DO NOTHING
			RETURNING id, state`,
			service.settings.Issuer, person.subject, person.name, person.email, person.groups, insertStart, insertEnd, insertRecheck, newAccountApproved).
			Scan(&accountID, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			var curGroups []string
			var curStart, curEnd int64
			err = tx.QueryRow(ctx, `SELECT id, state, groups, groups_start_order, groups_end_order
				FROM accounts WHERE issuer = $1 AND subject = $2 FOR UPDATE`,
				service.settings.Issuer, person.subject).Scan(&accountID, &state, &curGroups, &curStart, &curEnd)
			if err != nil {
				return err
			}
			if state == "off" {
				return AccountOff
			}
			markedUnconfirmed, applyErr := service.applySignInInterval(ctx, tx, accountID, person, unknownGroups, curGroups, curStart, curEnd, startOrder, endOrder)
			if applyErr != nil {
				return applyErr
			}
			if markedUnconfirmed {
				warnAccountID = accountID
			}
		} else if err != nil {
			return err
		} else if unknownGroups {
			warnAccountID = accountID
		}
		if state == "off" {
			return AccountOff
		}
		if _, err := tx.Exec(ctx, `INSERT INTO profiles (account_id, name)
			SELECT accounts.id, accounts.name FROM accounts
			WHERE accounts.id = $1 AND NOT EXISTS (SELECT 1 FROM profiles WHERE account_id = $1)`, accountID); err != nil {
			return err
		}
		sealed := service.seal([]byte(person.refreshToken), service.grantPurpose(accountID)...)
		challenge := pending.Challenge
		var pendingHash []byte
		if pending.Web {
			challenge = webChallengePrefix + pending.Challenge
			pendingHash = hashOf(pending.State)
		}
		_, err = tx.Exec(ctx, `INSERT INTO sign_in_codes (code_hash, account_id, app, challenge, pending_hash, refresh_sealed, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, now() + $7::interval)`, hashOf(issued.Code), accountID, pending.App, challenge, pendingHash, sealed, codeLife)
		if err != nil || issued.Proof == "" {
			return err
		}
		// The sign-in's grant is stored once, by its code: the proof's seal is
		// empty, never nil, which refresh_sealed refuses.
		_, err = tx.Exec(ctx, `INSERT INTO sign_in_codes (code_hash, account_id, app, challenge, pending_hash, refresh_sealed, tv_code, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, now() + $8::interval)`,
			hashOf(issued.Proof), accountID, TVApprovalApp, challenge, pendingHash, []byte{}, pending.Approve, ProofLife)
		return err
	})
	if err != nil {
		return Issued{}, err
	}
	service.warnGroupsUnconfirmed(warnAccountID)
	return issued, nil
}

func (service *Service) warnGroupsUnconfirmed(accountID string) {
	if accountID != "" {
		service.log().Warn("Could not confirm operator status at the provider; keeping the last known answer",
			"account", accountID, "cause", "the provider gave no groups and has no userinfo endpoint")
	}
}

// issueProof stores a browser's proof that the person was just asked again,
// for approving one TV code. It finds the person's account and never makes
// one: a proof is for someone already signed in here.
func (service *Service) issueProof(ctx context.Context, pending Pending, person signedIn, startOrder, endOrder int64) (string, error) {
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
		sealed := service.seal([]byte(person.refreshToken), service.grantPurpose(accountID)...)
		_, err = tx.Exec(ctx, `INSERT INTO sign_in_codes (code_hash, account_id, app, challenge, pending_hash, refresh_sealed, tv_code, expires_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, now() + $8::interval)`,
			hashOf(proof), accountID, TVApprovalApp, webChallengePrefix+pending.Challenge, hashOf(pending.State), sealed, pending.Approve, ProofLife)
		return err
	})
	if err != nil {
		return "", err
	}
	service.warnGroupsUnconfirmed(warnAccountID)
	return proof, nil
}

func (service *Service) applySignInInterval(ctx context.Context, tx pgx.Tx, accountID string, person signedIn, unknownGroups bool, curGroups []string, curStart, curEnd, startOrder, endOrder int64) (bool, error) {
	if endOrder < curStart {
		return false, nil
	}
	// Overlapping intervals may include a background renewal, which never
	// updates name or email; without separate name order columns, two
	// overlapping sign-ins resolve name and email by commit order.
	if _, err := tx.Exec(ctx, `UPDATE accounts SET name = $2, email = $3 WHERE id = $1`,
		accountID, person.name, person.email); err != nil {
		return false, err
	}
	if unknownGroups {
		if _, err := tx.Exec(ctx, `UPDATE accounts
			SET groups_recheck = true, updated_at = now()
			WHERE id = $1`, accountID); err != nil {
			return false, err
		}
		_, err := tx.Exec(ctx, `UPDATE provider_grants
			SET failing_since = coalesce(failing_since, now()), groups_unconfirmed = true
			WHERE account_id = $1 AND issuer = $2 AND client_id = $3 AND NOT unopened`,
			accountID, service.settings.Issuer, service.settings.ClientID)
		return err == nil, err
	}
	if startOrder > curEnd {
		if _, err := tx.Exec(ctx, `UPDATE accounts
			SET groups = $2, groups_start_order = $3, groups_end_order = $4, groups_recheck = false, updated_at = now()
			WHERE id = $1`, accountID, person.groups, startOrder, endOrder); err != nil {
			return false, err
		}
		_, err := tx.Exec(ctx, `UPDATE provider_grants SET failing_since = NULL, groups_unconfirmed = false
			WHERE account_id = $1 AND issuer = $2 AND client_id = $3 AND NOT unopened AND groups_unconfirmed`,
			accountID, service.settings.Issuer, service.settings.ClientID)
		return false, err
	}
	if slices.Equal(normalizeGroups(curGroups), person.groups) {
		_, err := tx.Exec(ctx, `UPDATE accounts
			SET groups_start_order = GREATEST(groups_start_order, $2), groups_end_order = GREATEST(groups_end_order, $3), updated_at = now()
			WHERE id = $1`, accountID, startOrder, endOrder)
		return false, err
	}
	if service.settings.OperatorGroup == "" {
		_, err := tx.Exec(ctx, `UPDATE accounts
			SET groups_end_order = GREATEST(groups_end_order, $2), updated_at = now()
			WHERE id = $1`, accountID, endOrder)
		return false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE accounts
		SET groups_end_order = GREATEST(groups_end_order, $2), groups_recheck = true, updated_at = now()
		WHERE id = $1`, accountID, endOrder); err != nil {
		return false, err
	}
	_, err := tx.Exec(ctx, `UPDATE provider_grants
		SET check_at = now(), failing_since = coalesce(failing_since, now()), groups_unconfirmed = true
		WHERE account_id = $1 AND issuer = $2 AND client_id = $3 AND NOT unopened`,
		accountID, service.settings.Issuer, service.settings.ClientID)
	return false, err
}

// CreateDevice exchanges a live code and the verifier of its challenge for a
// device credential, plus whether the caller had to wait at the sign-in request
// bound. A wrong verifier spends nothing.
func (service *Service) CreateDevice(ctx context.Context, code, verifier, name string) (string, Device, bool, error) {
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

	credential := randomToken()
	challenge := base64.RawURLEncoding.EncodeToString(hashOf(verifier))
	device := Device{Name: cleanDeviceName(name), Current: true}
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
		err = tx.QueryRow(ctx, `DELETE FROM sign_in_codes WHERE code_hash = $1 AND app = ANY($3) AND challenge = $2 AND expires_at > now() RETURNING app, refresh_sealed`,
			hashOf(code), challenge, phoneApps).Scan(&device.App, &sealed)
		if errors.Is(err, pgx.ErrNoRows) {
			return SignInEnded
		}
		if err != nil {
			return err
		}
		if state == "off" {
			return AccountOff
		}
		err = tx.QueryRow(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash, name, pin_required)
			SELECT account_id, id, $2, $3, $4, $5, $6, ($7 AND NOT limited) FROM profiles
			WHERE account_id = $1 AND hidden_at IS NULL
			ORDER BY (CASE WHEN $7 THEN limited ELSE false END) DESC, created_at, id LIMIT 1
			RETURNING devices.id, devices.created_at, devices.last_used_at, devices.shared, (devices.pin_required AND $7)`,
			accountID, device.App, service.settings.Issuer, service.settings.ClientID, hashOf(credential), device.Name, pinEnabled).
			Scan(&device.ID, &device.SignedInAt, &device.LastUsedAt, &device.Shared, &device.PinRequired)
		if err != nil {
			return err
		}
		return service.storeGrant(ctx, tx, accountID, sealed, groupsRecheck)
	})
	if err != nil {
		return "", Device{}, waited, err
	}
	return credential, device, waited, nil
}

func (service *Service) storeGrant(ctx context.Context, tx pgx.Tx, accountID string, sealed []byte, groupsRecheck bool) error {
	if groupsRecheck {
		if _, err := tx.Exec(ctx, `INSERT INTO provider_grants (account_id, issuer, client_id, refresh_sealed, check_at, failing_since, groups_unconfirmed)
			VALUES ($1, $2, $3, $4, now(), now(), true)`, accountID, service.settings.Issuer, service.settings.ClientID, sealed); err != nil {
			return err
		}
	} else {
		if _, err := tx.Exec(ctx, `INSERT INTO provider_grants (account_id, issuer, client_id, refresh_sealed, check_at)
			VALUES ($1, $2, $3, $4, now() + $5::interval)`, accountID, service.settings.Issuer, service.settings.ClientID, sealed, checkInterval); err != nil {
			return err
		}
	}
	_, err := tx.Exec(ctx, `DELETE FROM provider_grants WHERE account_id = $1 AND id NOT IN
		(SELECT id FROM provider_grants WHERE account_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2)`, accountID, grantsKept)
	return err
}
