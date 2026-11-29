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
	"unicode"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"golang.org/x/oauth2"
)

const (
	// PendingLife is how long a person has at the provider.
	PendingLife = 10 * time.Minute
	codeLife    = 60 * time.Second
	// grantsKept is the most provider tokens kept for one account.
	grantsKept = 5
)

// Pending is a sign-in begun in a browser and not yet returned. It is kept
// sealed in that browser, so the server stores nothing for it.
type Pending struct {
	App       string // The app value the sign-in was started for.
	Challenge string // Of the verifier only that app holds.
	AppState  string // The app's own, returned to it unchanged; never sent to the provider.
	State     string
	Nonce     string
	Verifier  string // The server's own PKCE verifier at the provider.
	Expires   time.Time
}

// Begin starts a sign-in. It returns the provider address to send the browser
// to, and the sealed pending sign-in for that browser to keep.
func (service *Service) Begin(app, challenge, appState string) (authorize, sealed string, err error) {
	provider, err := service.discover()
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
	refreshToken string
}

// Finish takes the provider's return for a pending sign-in, and returns the
// one-time code the app exchanges for its credential.
func (service *Service) Finish(ctx context.Context, pending Pending, answer url.Values) (string, error) {
	if time.Now().After(pending.Expires) || answer.Get("state") != pending.State {
		return "", SignInEnded
	}
	if failed := answer.Get("error"); failed != "" {
		return "", Failure{Refusal: refusalFor(failed), Cause: "the provider sent the browser back with " + codeWords(failed)}
	}
	if answer.Get("code") == "" {
		return "", unavailable("the provider sent the browser back with no code")
	}
	person, err := service.exchange(ctx, pending, answer.Get("code"))
	if err != nil {
		return "", err
	}
	return service.issueCode(ctx, pending, person)
}

// exchange redeems the provider's code, once, and checks what it gives.
func (service *Service) exchange(ctx context.Context, pending Pending, code string) (signedIn, error) {
	provider, err := service.discover()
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
	groups, _, err := service.groups(ctx, provider, claims, token, idToken.Subject)
	if err != nil {
		return signedIn{}, unavailable("the provider's userinfo could not be read")
	}
	name, _ := claims["name"].(string)
	email, _ := claims["email"].(string)
	return signedIn{
		subject:      idToken.Subject,
		name:         name,
		email:        email,
		groups:       append([]string{}, groups...), // Never NULL.
		refreshToken: token.RefreshToken,
	}, nil
}

// issueCode finds or makes the person's account and profile, and stores the
// one-time code with the sealed provider token.
func (service *Service) issueCode(ctx context.Context, pending Pending, person signedIn) (string, error) {
	code := randomToken()
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		// The update locks the row, so two first sign-ins make one profile.
		var accountID, state string
		err := tx.QueryRow(ctx, `INSERT INTO accounts (issuer, subject, name, email, groups) VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (issuer, subject) DO UPDATE SET name = excluded.name, email = excluded.email, groups = excluded.groups, updated_at = now()
			RETURNING id, state`, service.settings.Issuer, person.subject, person.name, person.email, person.groups).Scan(&accountID, &state)
		if err != nil {
			return err
		}
		if state == "off" {
			return AccountOff
		}
		if _, err := tx.Exec(ctx, `INSERT INTO profiles (account_id) SELECT $1 WHERE NOT EXISTS (SELECT 1 FROM profiles WHERE account_id = $1)`, accountID); err != nil {
			return err
		}
		sealed := service.seal([]byte(person.refreshToken), service.grantPurpose(accountID)...)
		_, err = tx.Exec(ctx, `INSERT INTO sign_in_codes (code_hash, account_id, app, challenge, refresh_sealed, expires_at)
			VALUES ($1, $2, $3, $4, $5, now() + $6::interval)`, hashOf(code), accountID, pending.App, pending.Challenge, sealed, codeLife)
		return err
	})
	if err != nil {
		return "", err
	}
	return code, nil
}

// CreateDevice exchanges a live code and the verifier of its challenge for a
// device credential. A wrong verifier spends nothing.
func (service *Service) CreateDevice(ctx context.Context, code, verifier, name string) (string, Device, error) {
	credential := randomToken()
	challenge := base64.RawURLEncoding.EncodeToString(hashOf(verifier))
	device := Device{Name: cleanDeviceName(name), Current: true}
	err := inTransaction(ctx, service.pool, func(ctx context.Context, tx pgx.Tx) error {
		// The account is locked before the code is touched, the order in which
		// ending an account's sign-ins takes them.
		var accountID, state string
		err := tx.QueryRow(ctx, `SELECT id, state FROM accounts WHERE id = (SELECT account_id FROM sign_in_codes WHERE code_hash = $1) FOR UPDATE`,
			hashOf(code)).Scan(&accountID, &state)
		if errors.Is(err, pgx.ErrNoRows) {
			return SignInEnded
		}
		if err != nil {
			return err
		}
		var sealed []byte
		err = tx.QueryRow(ctx, `DELETE FROM sign_in_codes WHERE code_hash = $1 AND challenge = $2 AND expires_at > now() RETURNING app, refresh_sealed`,
			hashOf(code), challenge).Scan(&device.App, &sealed)
		if errors.Is(err, pgx.ErrNoRows) {
			return SignInEnded
		}
		if err != nil {
			return err
		}
		if state == "off" {
			return AccountOff
		}
		err = tx.QueryRow(ctx, `INSERT INTO devices (account_id, profile_id, app, issuer, client_id, credential_hash, name)
			SELECT account_id, id, $2, $3, $4, $5, $6 FROM profiles WHERE account_id = $1 ORDER BY created_at, id LIMIT 1
			RETURNING devices.id, devices.created_at, devices.last_used_at`,
			accountID, device.App, service.settings.Issuer, service.settings.ClientID, hashOf(credential), device.Name).
			Scan(&device.ID, &device.SignedInAt, &device.LastUsedAt)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO provider_grants (account_id, issuer, client_id, refresh_sealed, check_at)
			VALUES ($1, $2, $3, $4, now() + $5::interval)`, accountID, service.settings.Issuer, service.settings.ClientID, sealed, checkInterval); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM provider_grants WHERE account_id = $1 AND id NOT IN
			(SELECT id FROM provider_grants WHERE account_id = $1 ORDER BY created_at DESC, id DESC LIMIT $2)`, accountID, grantsKept)
		return err
	})
	if err != nil {
		return "", Device{}, err
	}
	return credential, device, nil
}

func cleanDeviceName(name string) *string {
	// Trimmed last: removing an invisible character can leave spaces at an end.
	name = strings.TrimSpace(strings.Map(func(character rune) rune {
		if unicode.Is(unicode.Cc, character) || unicode.Is(unicode.Cf, character) {
			return -1
		}
		return character
	}, name))
	characters := []rune(name)
	if len(characters) > 64 {
		characters = characters[:64]
	}
	if len(characters) == 0 {
		return nil
	}
	cleaned := string(characters)
	return &cleaned
}
