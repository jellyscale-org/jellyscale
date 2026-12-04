package people

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

var (
	errDisallowedHTTP   = errors.New("disallowed non-HTTPS provider address")
	errRedirectNonHTTPS = errors.New("provider redirected to non-HTTPS address")
	errRedirectRefused  = errors.New("provider redirected request")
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
	response, err := transport.base.RoundTrip(request)
	if err != nil {
		return nil, err
	}
	// Strip error bodies and status reason phrases from failed GETs so a
	// provider cannot echo a Bearer token or other secret into go-oidc errors.
	if request.Method == http.MethodGet && response.StatusCode >= http.StatusBadRequest {
		_ = response.Body.Close()
		response.Body = http.NoBody
		response.ContentLength = 0
		response.Status = strings.TrimSpace(fmt.Sprintf("%d %s", response.StatusCode, http.StatusText(response.StatusCode)))
	}
	return response, nil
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

func (service *Service) fetchDiscovery() (*oidc.Provider, error) {
	// The provider keeps this context to fetch its keys later.
	provider, err := oidc.NewProvider(oidc.ClientContext(context.Background(), service.client), service.settings.Issuer)
	if err != nil {
		return nil, unavailableWith(discoveryCause(err), err)
	}
	if err := service.validateDiscoveryEndpoints(provider); err != nil {
		return nil, err
	}
	return provider, nil
}

func (service *Service) validateDiscoveryEndpoints(provider *oidc.Provider) error {
	var endpoints struct {
		Authorize string `json:"authorization_endpoint"`
		Token     string `json:"token_endpoint"`
		JWKS      string `json:"jwks_uri"`
		UserInfo  string `json:"userinfo_endpoint"`
	}
	if err := provider.Claims(&endpoints); err != nil {
		return unavailableWith("the provider's discovery document could not be read", err)
	}
	required := []string{endpoints.Authorize, endpoints.Token, endpoints.JWKS}
	for _, raw := range required {
		parsed, err := url.Parse(raw)
		if err != nil || !allowProviderURL(service.issuerURL, parsed) {
			return unavailable("the provider's discovery document names a non-HTTPS address")
		}
	}
	if endpoints.UserInfo != "" {
		parsed, err := url.Parse(endpoints.UserInfo)
		if err != nil || !allowProviderURL(service.issuerURL, parsed) {
			return unavailable("the provider's discovery document names a non-HTTPS address")
		}
	}
	return nil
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
		return nil, unavailableWith(verifyCause(err), err)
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
			return nil, false, unavailableWith(cause, err)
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
