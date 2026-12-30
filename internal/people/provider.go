package people

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

const maxDiscoveryBytes int64 = 1 << 20 // 1 MiB

var (
	errDisallowedHTTP    = errors.New("disallowed non-HTTPS provider address")
	errRedirectNonHTTPS  = errors.New("provider redirected to non-HTTPS address")
	errRedirectRefused   = errors.New("provider redirected request")
	errDiscoveryTooLarge = errors.New("provider discovery document exceeded size limit")
)

func isLoopbackHost(host string) bool {
	return host == "localhost" || net.ParseIP(host).Equal(net.IPv4(127, 0, 0, 1)) || net.ParseIP(host).Equal(net.IPv6loopback)
}

// allowProviderURL enforces HTTPS-only provider communication, permitting plain
// HTTP only on loopback when identity.issuer itself uses plain HTTP on loopback.
// Query strings are allowed per RFC 6749 sections 3.1 and 3.2; credentials and
// fragments are rejected.
func allowProviderURL(issuer, target *url.URL) bool {
	if target == nil || target.Hostname() == "" || target.User != nil || target.Fragment != "" {
		return false
	}
	if target.Scheme == "https" {
		return true
	}
	if target.Scheme != "http" {
		return false
	}
	return issuer != nil && issuer.Scheme == "http" && isLoopbackHost(issuer.Hostname()) && isLoopbackHost(target.Hostname())
}

// providerTransport guards every outbound HTTP request to the provider before
// dialing or sending any byte.
type providerTransport struct {
	issuer *url.URL
	base   http.RoundTripper
}

func (transport providerTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL == nil || !allowProviderURL(transport.issuer, request.URL) {
		return nil, errDisallowedHTTP
	}
	resp, err := transport.base.RoundTrip(request)
	if err == nil && resp != nil && resp.Body != nil && strings.HasSuffix(request.URL.Path, "/.well-known/openid-configuration") {
		resp.Body = &boundedBody{rc: resp.Body, remaining: maxDiscoveryBytes}
	}
	return resp, err
}

// boundedBody caps reads from a discovery response body so neither api nor
// CheckProvider can allocate unbounded memory on an oversized HTTP 200 payload.
type boundedBody struct {
	rc        io.ReadCloser
	remaining int64
}

func (b *boundedBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		var probe [1]byte
		n, err := b.rc.Read(probe[:])
		if n > 0 {
			return 0, errDiscoveryTooLarge
		}
		return 0, err
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.rc.Read(p)
	b.remaining -= int64(n)
	return n, err
}

func (b *boundedBody) Close() error {
	return b.rc.Close()
}

// refuseProviderRedirect refuses every back-channel redirect before any
// follow-up request is sent.
func refuseProviderRedirect(issuer *url.URL) func(*http.Request, []*http.Request) error {
	return func(request *http.Request, _ []*http.Request) error {
		if request.URL == nil || !allowProviderURL(issuer, request.URL) {
			return errRedirectNonHTTPS
		}
		return errRedirectRefused
	}
}

// discover reads the provider's discovery document, coalescing concurrent
// attempts and applying a cooldown after failure so unauthenticated requests
// cannot amplify against a slow or unreachable provider.
func (service *Service) discover(ctx context.Context) (*oidc.Provider, error) {
	if known := service.discovered.Load(); known != nil {
		return known, nil
	}
	for {
		service.discoveryMu.Lock()
		if known := service.discovered.Load(); known != nil {
			service.discoveryMu.Unlock()
			return known, nil
		}
		if wait := service.discoveryWait; wait != nil {
			service.discoveryMu.Unlock()
			select {
			case <-wait:
				if known := service.discovered.Load(); known != nil {
					return known, nil
				}
				service.discoveryMu.Lock()
				err := service.discoveryErr
				service.discoveryMu.Unlock()
				if err != nil {
					return nil, err
				}
				continue
			case <-ctx.Done():
				return nil, unavailable("the provider did not answer")
			}
		}
		if time.Now().Before(service.discoveryUntil) {
			err := service.discoveryErr
			service.discoveryMu.Unlock()
			return nil, withBound(err, "the provider discovery bound was reached")
		}
		wait := make(chan struct{})
		service.discoveryWait = wait
		service.discoveryMu.Unlock()

		provider, err := service.fetchDiscovery()

		service.discoveryMu.Lock()
		service.discoveryWait = nil
		if err == nil {
			service.discovered.Store(provider)
			service.discoveryErr = nil
			service.discoveryUntil = time.Time{}
		} else {
			service.discoveryErr = err
			service.discoveryUntil = time.Now().Add(discoveryCooldown)
		}
		close(wait)
		service.discoveryMu.Unlock()
		return provider, err
	}
}

func withBound(err error, bound string) error {
	var failure Failure
	if errors.As(err, &failure) {
		failure.Bound = bound
		return failure
	}
	return Failure{Refusal: ProviderUnavailable, Cause: "the provider did not answer", Bound: bound}
}

func newProviderClient(issuerURL *url.URL, rootCAs *x509.CertPool, timeout time.Duration) (*http.Client, *http.Transport) {
	if timeout <= 0 {
		timeout = providerWait
	}
	baseTransport := http.DefaultTransport.(*http.Transport).Clone()
	if rootCAs != nil {
		if baseTransport.TLSClientConfig == nil {
			baseTransport.TLSClientConfig = &tls.Config{}
		}
		baseTransport.TLSClientConfig.RootCAs = rootCAs
	}
	return &http.Client{
		Timeout:       timeout,
		Transport:     providerTransport{issuer: issuerURL, base: baseTransport},
		CheckRedirect: refuseProviderRedirect(issuerURL),
	}, baseTransport
}

// statusRecorder records the HTTP status code of the provider response,
// discards non-200 bodies before go-oidc can format them into an error string,
// and captures the first non-EOF body read error before go-oidc flattens it.
type statusRecorder struct {
	base       http.RoundTripper
	statusCode atomic.Int32
	readErr    atomic.Pointer[error]
}

func (r *statusRecorder) RoundTrip(request *http.Request) (*http.Response, error) {
	resp, err := r.base.RoundTrip(request)
	if err == nil && resp != nil {
		r.statusCode.Store(int32(resp.StatusCode))
		if resp.StatusCode != http.StatusOK && resp.Body != nil {
			_ = resp.Body.Close()
			resp.Body = http.NoBody
		} else if resp.Body != nil {
			resp.Body = &errorRecordingBody{rc: resp.Body, recorder: r}
		}
	}
	return resp, err
}

type errorRecordingBody struct {
	rc       io.ReadCloser
	recorder *statusRecorder
}

func (b *errorRecordingBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if err != nil && err != io.EOF {
		copied := err
		b.recorder.readErr.CompareAndSwap(nil, &copied)
	}
	return n, err
}

func (b *errorRecordingBody) Close() error {
	return b.rc.Close()
}

// ProviderCheckOptions configures CheckProvider. Zero values use the same
// defaults as Service.
type ProviderCheckOptions struct {
	Timeout time.Duration
	RootCAs *x509.CertPool
}

// CheckProvider fetches and validates the identity provider's OpenID Connect
// discovery document using the same transport, redirect, issuer, and endpoint
// rules as sign-in. It returns "" when the provider answers with a valid
// document, or a plain-word reason containing no provider body or secret.
func CheckProvider(ctx context.Context, issuer string, options ProviderCheckOptions) string {
	issuerURL, err := url.Parse(issuer)
	if err != nil || !allowProviderURL(issuerURL, issuerURL) {
		return "the provider address is not HTTPS"
	}
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = providerWait
	}
	// Bound the entire request (including mid-body reads) with reqCtx so
	// net/http's cancelTimerBody cannot obscure a timeout error.
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client, baseTransport := newProviderClient(issuerURL, options.RootCAs, timeout)
	client.Timeout = 0
	defer baseTransport.CloseIdleConnections()
	recorder := &statusRecorder{base: client.Transport}
	client.Transport = recorder
	_, err = fetchAndValidateDiscovery(reqCtx, client, issuer, issuerURL)
	if err == nil {
		return ""
	}
	if recorded := recorder.readErr.Load(); recorded != nil && *recorded != nil {
		err = *recorded
	}
	return checkDiscoveryCause(ctx, reqCtx, err, int(recorder.statusCode.Load()), timeout)
}

func (service *Service) fetchDiscovery() (*oidc.Provider, error) {
	// The provider keeps this context to fetch its keys later.
	provider, err := fetchAndValidateDiscovery(context.Background(), service.client, service.settings.Issuer, service.issuerURL)
	if err != nil {
		var failure Failure
		if errors.As(err, &failure) {
			return nil, failure
		}
		return nil, unavailable(discoveryCause(err))
	}
	return provider, nil
}

func fetchAndValidateDiscovery(ctx context.Context, client *http.Client, issuer string, issuerURL *url.URL) (*oidc.Provider, error) {
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, client), issuer)
	if err != nil {
		return nil, err
	}
	if err := validateDiscoveryEndpoints(issuerURL, provider); err != nil {
		return nil, err
	}
	return provider, nil
}

func validateDiscoveryEndpoints(issuerURL *url.URL, provider *oidc.Provider) error {
	var endpoints struct {
		Authorize string `json:"authorization_endpoint"`
		Token     string `json:"token_endpoint"`
		JWKS      string `json:"jwks_uri"`
		UserInfo  string `json:"userinfo_endpoint"`
	}
	if err := provider.Claims(&endpoints); err != nil {
		return unavailable("the provider's discovery document could not be read")
	}
	required := []struct {
		name  string
		value string
	}{
		{"authorization_endpoint", endpoints.Authorize},
		{"token_endpoint", endpoints.Token},
		{"jwks_uri", endpoints.JWKS},
	}
	for _, field := range required {
		if strings.TrimSpace(field.value) == "" {
			return unavailable("the provider's discovery document is missing " + field.name)
		}
		parsed, err := url.Parse(field.value)
		if err != nil || !allowProviderURL(issuerURL, parsed) {
			return unavailable("the provider's discovery document names a non-HTTPS address")
		}
	}
	if endpoints.UserInfo != "" {
		parsed, err := url.Parse(endpoints.UserInfo)
		if err != nil || !allowProviderURL(issuerURL, parsed) {
			return unavailable("the provider's discovery document names a non-HTTPS address")
		}
	}
	return nil
}

func checkDiscoveryCause(ctx, reqCtx context.Context, err error, statusCode int, timeout time.Duration) string {
	var failure Failure
	if errors.As(err, &failure) {
		return failure.Cause
	}
	if errors.Is(err, errDiscoveryTooLarge) {
		return "the provider's discovery document is too large"
	}
	if cause, ok := transportCause(err); ok {
		return cause
	}
	var mismatch *oidc.IssuerMismatchError
	if errors.As(err, &mismatch) {
		return "the provider's discovery document names another issuer"
	}
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return "the check was canceled"
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded)) || (reqCtx != nil && errors.Is(reqCtx.Err(), context.DeadlineExceeded)) || (errors.As(err, &netErr) && netErr.Timeout()) {
		if ctx != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return "the provider did not answer in time"
		}
		return timeoutCause(timeout)
	}
	if isTLSError(err) {
		return "the TLS connection to the provider failed"
	}
	if statusCode != 0 && statusCode != http.StatusOK {
		return fmt.Sprintf("the provider answered HTTP %d", statusCode)
	}
	var lost *url.Error
	if errors.As(err, &lost) {
		return "the provider could not be reached"
	}
	return "the provider's discovery document could not be read"
}

func timeoutCause(timeout time.Duration) string {
	if timeout%time.Second == 0 && timeout >= time.Second {
		seconds := int(timeout / time.Second)
		if seconds == 1 {
			return "the provider did not answer within 1 second"
		}
		return fmt.Sprintf("the provider did not answer within %d seconds", seconds)
	}
	return fmt.Sprintf("the provider did not answer within %s", timeout)
}

func isTLSError(err error) bool {
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var certInvalid x509.CertificateInvalidError
	var systemRoots x509.SystemRootsError
	var recordHeader tls.RecordHeaderError
	var certVerify *tls.CertificateVerificationError
	var alertErr tls.AlertError
	var echErr *tls.ECHRejectionError
	if errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostnameErr) ||
		errors.As(err, &certInvalid) ||
		errors.As(err, &systemRoots) ||
		errors.As(err, &recordHeader) ||
		errors.As(err, &certVerify) ||
		errors.As(err, &alertErr) ||
		errors.As(err, &echErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		text := urlErr.Err.Error()
		return strings.HasPrefix(text, "tls: ") || strings.HasPrefix(text, "remote error: tls: ")
	}
	return false
}

func transportCause(err error) (string, bool) {
	if errors.Is(err, errRedirectNonHTTPS) {
		return "the provider redirected to a non-HTTPS address", true
	}
	if errors.Is(err, errRedirectRefused) {
		return "the provider redirected the request", true
	}
	if errors.Is(err, errDisallowedHTTP) {
		return "the provider address is not HTTPS", true
	}
	return "", false
}

func discoveryCause(err error) string {
	if cause, ok := transportCause(err); ok {
		return cause
	}
	if strings.Contains(err.Error(), errDiscoveryTooLarge.Error()) {
		return "the provider's discovery document is too large"
	}
	var mismatch *oidc.IssuerMismatchError
	if errors.As(err, &mismatch) {
		return "the provider's discovery document names another issuer"
	}
	var lost *url.Error
	if errors.As(err, &lost) {
		return "the provider did not answer"
	}
	return "the provider's discovery document could not be read"
}

// withClient has oauth2 use the client that bounds each request to the provider.
func (service *Service) withClient(ctx context.Context) context.Context {
	return context.WithValue(ctx, oauth2.HTTPClient, service.client)
}

func (service *Service) oauth(provider *oidc.Provider) oauth2.Config {
	endpoint := provider.Endpoint()
	// Said outright: left to guess, oauth2 sends a code or a token twice.
	endpoint.AuthStyle = oauth2.AuthStyleInHeader
	var discovery struct {
		Methods []string `json:"token_endpoint_auth_methods_supported"`
	}
	err := provider.Claims(&discovery)
	if err == nil && slices.Contains(discovery.Methods, "client_secret_post") && !slices.Contains(discovery.Methods, "client_secret_basic") {
		endpoint.AuthStyle = oauth2.AuthStyleInParams
	}
	scopes := []string{oidc.ScopeOpenID, "profile", "email", oidc.ScopeOfflineAccess}
	if service.settings.OperatorGroup != "" {
		scopes = append(scopes, service.settings.GroupsScope)
	}
	return oauth2.Config{
		ClientID:     service.settings.ClientID,
		ClientSecret: service.settings.ClientSecret,
		Endpoint:     endpoint,
		RedirectURL:  service.settings.PublicAddress + "/api/v1/sign-in/return",
		Scopes:       scopes,
	}
}

// verify checks an ID token's signature, expiry, issuer and audience. The
// caller checks whose it is and which sign-in it answers.
func (service *Service) verify(ctx context.Context, provider *oidc.Provider, raw string) (*oidc.IDToken, error) {
	// Issuer and audience are compared here, to tell a wrong connection from a
	// token that can't be checked.
	verifier := provider.Verifier(&oidc.Config{SkipClientIDCheck: true, SkipIssuerCheck: true})
	token, err := verifier.Verify(ctx, raw)
	if err != nil {
		return nil, unavailable(verifyCause(err))
	}
	if token.Issuer != service.settings.Issuer {
		return nil, Failure{Refusal: ProviderRefused, Cause: "the ID token names another issuer"}
	}
	if !slices.Contains(token.Audience, service.settings.ClientID) {
		return nil, Failure{Refusal: ProviderRefused, Cause: "the ID token is for another client"}
	}
	return token, nil
}

func verifyCause(err error) string {
	if cause, ok := transportCause(err); ok {
		return cause
	}
	var expired *oidc.TokenExpiredError
	if errors.As(err, &expired) {
		return "the ID token has expired"
	}
	// go-oidc drops the error's type on the way up, so its words are all there is.
	if strings.Contains(err.Error(), "fetching keys") {
		return "the provider's keys could not be fetched"
	}
	if strings.Contains(err.Error(), "failed to verify signature") {
		return "the ID token's signature did not check"
	}
	return "the ID token could not be read"
}

// groups reads the person's groups from the ID token's claims, or from userinfo
// when they have no groups claim. known is false when neither could say.
func (service *Service) groups(ctx context.Context, provider *oidc.Provider, claims map[string]any, token *oauth2.Token, subject string) (groups []string, known bool, err error) {
	if service.settings.OperatorGroup == "" {
		return nil, false, nil
	}
	if value, present := claims[service.settings.GroupsClaim]; present {
		return normalizeGroups(names(value)), true, nil
	}
	if provider.UserInfoEndpoint() == "" {
		return nil, false, nil
	}
	info, err := provider.UserInfo(oidc.ClientContext(ctx, service.client), oauth2.StaticTokenSource(token))
	if err != nil {
		if cause, ok := transportCause(err); ok {
			return nil, false, unavailable(cause)
		}
		return nil, false, err
	}
	if info.Subject != subject {
		return nil, false, Failure{Refusal: ProviderUnavailable, Cause: "userinfo names another person"}
	}
	answered := map[string]any{}
	if err := info.Claims(&answered); err != nil {
		return nil, false, err
	}
	return normalizeGroups(names(answered[service.settings.GroupsClaim])), true, nil
}

// names reads a groups claim: a list of names, or one name.
func names(claim any) []string {
	if one, ok := claim.(string); ok {
		return []string{one}
	}
	list, _ := claim.([]any)
	found := []string{}
	for _, item := range list {
		if name, ok := item.(string); ok {
			found = append(found, name)
		}
	}
	return found
}

// knownCodes are the error codes a log may name: anything else is text from
// outside.
var knownCodes = []string{
	"access_denied", "invalid_grant", "login_required", "consent_required", "invalid_client", "unauthorized_client",
	"invalid_scope", "invalid_request", "unsupported_grant_type", "server_error", "temporarily_unavailable",
}

// codeWords is an error code as a log may say it.
func codeWords(code string) string {
	if slices.Contains(knownCodes, code) {
		return code
	}
	return "no known error code"
}

// refusalFor names what the provider's error code means for a person signing in.
func refusalFor(code string) Refusal {
	switch code {
	case "access_denied":
		return NoAccess
	case "invalid_grant", "login_required", "consent_required":
		return SignInEnded
	case "invalid_client", "unauthorized_client", "invalid_scope":
		return ProviderRefused
	}
	return ProviderUnavailable
}
