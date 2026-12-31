// Package people is who someone is: accounts made by signing in at the
// operator's identity provider, their profiles and signed-in devices, and
// noticing that the provider no longer lets them in. It knows no HTTP serving.
package people

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/config"
)

// Refusal is why something was not done, as the contract names its reason.
type Refusal string

func (refusal Refusal) Error() string { return string(refusal) }

// Failure is a refusal that comes of the provider, the connection to it, or a
// reached bound, with what the log may say of why: fixed words, never a
// request's, the provider's or a library's text.
type Failure struct {
	Refusal    Refusal
	Cause      string
	Bound      string        // Optional counted bound cause logged alongside Cause.
	RetryAfter time.Duration // When a bound lets the caller try again, if it says.
}

func (failure Failure) Error() string { return string(failure.Refusal) + ": " + failure.Cause }

func (failure Failure) Unwrap() error { return failure.Refusal }

// unavailable is a sign-in that can't be checked now, and why.
func unavailable(cause string) error { return Failure{Refusal: ProviderUnavailable, Cause: cause} }

const (
	SignInEnded         Refusal = "sign-in-ended"
	NotSignedIn         Refusal = "not-signed-in"
	DeviceNotFound      Refusal = "device-not-found"
	AccountOff          Refusal = "account-off"
	NoAccess            Refusal = "no-access"
	ProviderUnavailable Refusal = "provider-unavailable"
	ProviderRefused     Refusal = "provider-refused"
	ProviderCannotRenew Refusal = "provider-cannot-renew"
	ProviderDidNotAsk   Refusal = "provider-did-not-ask"
	PermissionLeftOut   Refusal = "permission-left-out"
	TooBusy             Refusal = "too-busy"
	NameTaken           Refusal = "name-taken"
	NameNotValid        Refusal = "name-not-valid"
	TooManyPeople       Refusal = "too-many-people"
	LastPerson          Refusal = "last-person"
	NotAllowed          Refusal = "not-allowed"
)

const (
	databaseWait         = 5 * time.Second
	providerWait         = 10 * time.Second
	discoveryCooldown    = 5 * time.Second
	exchangeConcurrency  = 8
	exchangeQueueLimit   = 16
	exchangeQueueWait    = 2 * time.Second
	createDeviceMaxConns = 4
	createDeviceWait     = 500 * time.Millisecond
)

// Settings are how this installation reaches its identity provider.
type Settings struct {
	config.Identity
	PublicAddress string
	ClientSecret  string
	SealKey       []byte // 32 bytes.
	// ProfileLimit is the most people one account may have; below 1 is defaultProfileLimit.
	ProfileLimit int
	// NewAccountsSeeNothing starts newly created accounts unapproved so they see
	// nothing until the operator approves them.
	NewAccountsSeeNothing bool
	// ManagementPeriod is how long a fresh Web OIDC sign-in opens management in
	// that browser session; zero uses DefaultManagementPeriod.
	ManagementPeriod time.Duration
	// SharedIdleLimit is how long a shared device may sit idle on a protected
	// profile before dropping to a limited profile; zero uses DefaultSharedIdleLimit.
	SharedIdleLimit time.Duration
	// ActivePlayback reports whether deviceID currently has an active (live,
	// unpaused) playback so shared-device idle time pauses during active playback.
	ActivePlayback func(ctx context.Context, deviceID string) (bool, error)
	// EndDevicePlaybacks ends live playbacks on deviceID with reason after a
	// profile switch, idle drop, or protection change makes them disallowed.
	EndDevicePlaybacks func(ctx context.Context, deviceID, reason string) error
	// EndProfilePlaybacks ends live playbacks on profileID with reason after the
	// profile's limits tighten.
	EndProfilePlaybacks func(ctx context.Context, profileID, reason string) error
	// Optional periodic-check and logging parameters; zero values use defaults.
	CheckInterval time.Duration
	RetryPause    time.Duration
	AnswerGrace   time.Duration
	StorePause    time.Duration
	RootCAs       *x509.CertPool
	Log           *slog.Logger
}

// Service signs people in and keeps their sign-ins.
type Service struct {
	pool             *pgxpool.Pool
	settings         Settings
	issuerURL        *url.URL
	sealer           cipher.AEAD
	client           *http.Client // Every request to the provider.
	discovered       atomic.Pointer[oidc.Provider]
	discoveryMu      sync.Mutex
	discoveryWait    chan struct{}
	discoveryUntil   time.Time
	discoveryErr     error
	exchangeGate     *fifoGate
	createDeviceGate *fifoGate
	tvGate           *fifoGate
}

// New makes the service. The provider is not asked for anything until it is
// needed, so a server starts with the provider down.
func New(pool *pgxpool.Pool, settings Settings) (*Service, error) {
	block, err := aes.NewCipher(settings.SealKey)
	if err != nil {
		return nil, err
	}
	sealer, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	issuerURL, _ := url.Parse(settings.Issuer)
	client, _ := newProviderClient(issuerURL, settings.RootCAs, providerWait)
	return &Service{
		pool:             pool,
		settings:         settings,
		issuerURL:        issuerURL,
		sealer:           sealer,
		client:           client,
		exchangeGate:     newFIFOGate(exchangeConcurrency, exchangeQueueLimit),
		createDeviceGate: newFIFOGate(createDeviceMaxConns, 0),
		tvGate:           newFIFOGate(tvGateMaxConns, 0),
	}, nil
}

// seal and open bind a value to its purpose and, for a grant, its row, so that
// one moved elsewhere does not open.
func (service *Service) seal(plain []byte, purpose ...string) []byte {
	return service.sealer.Seal(nil, nil, plain, []byte(strings.Join(purpose, "\x00")))
}

func (service *Service) open(sealed []byte, purpose ...string) ([]byte, error) {
	return service.sealer.Open(nil, nil, sealed, []byte(strings.Join(purpose, "\x00")))
}

// grantPurpose names a provider token kept for an account under the configured
// issuer and client.
func (service *Service) grantPurpose(accountID string) []string {
	return []string{"provider grant", accountID, service.settings.Issuer, service.settings.ClientID}
}

func isOperator(identity config.Identity, issuer, subject string, groups []string) bool {
	if issuer != identity.Issuer {
		return false
	}
	if slices.Contains(identity.Operators, subject) {
		return true
	}
	return identity.OperatorGroup != "" && slices.Contains(groups, identity.OperatorGroup)
}

// normalizeGroups returns a sorted, deduplicated non-nil slice so group sets
// compare cleanly and never store NULL.
func normalizeGroups(groups []string) []string {
	out := append([]string{}, groups...)
	slices.Sort(out)
	return slices.Compact(out)
}

// randomToken is 32 random bytes, for a credential, a code, a state or a nonce.
func randomToken() string {
	buffer := make([]byte, 32)
	_, _ = rand.Read(buffer) // It never fails.
	return base64.RawURLEncoding.EncodeToString(buffer)
}

// hashOf is what is stored of a credential, a code, or a spent sign-in state.
func hashOf(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// inTransaction runs work in one transaction, bounded by the wait an app is
// promised for the database.
func inTransaction(ctx context.Context, pool *pgxpool.Pool, work func(context.Context, pgx.Tx) error) error {
	ctx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return work(ctx, tx) })
}

// nextGroupsOrder allocates the next strictly increasing order value from
// Postgres so sign-ins and renewals across all replicas share one ordering.
func (service *Service) nextGroupsOrder(ctx context.Context) (int64, error) {
	if service.pool == nil {
		return 0, nil
	}
	queryCtx, cancel := context.WithTimeout(ctx, databaseWait)
	defer cancel()
	var order int64
	err := service.pool.QueryRow(queryCtx, `SELECT nextval('accounts_groups_order_seq')`).Scan(&order)
	return order, err
}
