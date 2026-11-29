package people

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// discover reads the provider's discovery document, once for each process.
func (service *Service) discover() (*oidc.Provider, error) {
	if known := service.discovered.Load(); known != nil {
		return known, nil
	}
	// The provider keeps this context to fetch its keys later.
	provider, err := oidc.NewProvider(oidc.ClientContext(context.Background(), service.client), service.settings.Issuer)
	if err != nil {
		return nil, unavailable(discoveryCause(err))
	}
	service.discovered.Store(provider)
	return provider, nil
}

func discoveryCause(err error) string {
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
		return names(value), true, nil
	}
	if provider.UserInfoEndpoint() == "" {
		return nil, false, nil
	}
	info, err := provider.UserInfo(oidc.ClientContext(ctx, service.client), oauth2.StaticTokenSource(token))
	if err != nil {
		return nil, false, err
	}
	if info.Subject != subject {
		return nil, false, errors.New("userinfo names another person")
	}
	answered := map[string]any{}
	if err := info.Claims(&answered); err != nil {
		return nil, false, err
	}
	return names(answered[service.settings.GroupsClaim]), true, nil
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
