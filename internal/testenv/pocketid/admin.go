package pocketid

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

// The User-Agents of the requests a check makes. The proxy records only the
// server's requests, which carry neither.
const (
	toolAgent   = "integration-test-tool"
	personAgent = "integration-test-person"
)

// httpClient follows no redirect: the person's browser steps are followed by hand.
var httpClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

// send makes one request, with the tool's agent unless header says otherwise.
func send(method, target string, body []byte, header map[string]string) (int, http.Header, []byte, error) {
	request, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	request.Header.Set("User-Agent", toolAgent)
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response, err := httpClient.Do(request)
	if err != nil {
		return 0, nil, nil, err
	}
	defer response.Body.Close()
	out, err := io.ReadAll(response.Body)
	return response.StatusCode, response.Header, out, err
}

func decodeObject(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var object map[string]any
	if err := json.Unmarshal(body, &object); err != nil || object == nil {
		t.Fatalf("expected a JSON object, got %q", body)
	}
	return object
}

func stringField(t *testing.T, object map[string]any, key string) string {
	t.Helper()
	value, ok := object[key].(string)
	if !ok {
		t.Fatalf("no string %q in %v", key, object)
	}
	return value
}

func queryValue(t *testing.T, address, key string) string {
	t.Helper()
	parsed, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	value := parsed.Query().Get(key)
	if value == "" {
		t.Fatalf("no %q in %s", key, address)
	}
	return value
}

// api calls PocketID's admin API with the static key the container started
// with, and returns the body. A refusal fails the check.
func (provider *Provider) api(method, path string, body any) []byte {
	provider.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		provider.t.Fatal(err)
	}
	status, _, out, err := send(method, provider.Issuer+path, data, map[string]string{"X-API-Key": staticAPIKey, "Content-Type": "application/json"})
	if err != nil || status >= 300 {
		provider.t.Fatalf("PocketID %s %s: status %d, error %v: %s", method, path, status, err, out)
	}
	return out
}

func userFields(name, email string, disabled bool) map[string]any {
	return map[string]any{
		"username": name, "firstName": name, "lastName": "Check", "displayName": name,
		"email": email, "emailVerified": true, "disabled": disabled,
	}
}

// CreateUser makes an active person at the provider and returns their id, which
// is the subject jellyscale stores.
func (provider *Provider) CreateUser(name, email string) string {
	created := decodeObject(provider.t, provider.api(http.MethodPost, "/api/users", userFields(name, email, false)))
	return stringField(provider.t, created, "id")
}

// UpdateUser changes a person's name and email, and whether the provider lets them sign in.
func (provider *Provider) UpdateUser(id, name, email string, disabled bool) {
	provider.api(http.MethodPut, "/api/users/"+id, userFields(name, email, disabled))
}

// CreateGroup makes a group at the provider and returns its id.
func (provider *Provider) CreateGroup(name string) string {
	created := decodeObject(provider.t, provider.api(http.MethodPost, "/api/user-groups", map[string]any{"name": name, "friendlyName": name}))
	return stringField(provider.t, created, "id")
}

// SetGroupMembers makes exactly these people the members of the group.
func (provider *Provider) SetGroupMembers(groupID string, userIDs ...string) {
	if userIDs == nil {
		userIDs = []string{}
	}
	provider.api(http.MethodPut, "/api/user-groups/"+groupID+"/users", map[string]any{"userIds": userIDs})
}

// CreateClient makes the server's client at the provider: confidential, with
// PKCE, and open only to the members of group. It returns the client's id and secret.
func (provider *Provider) CreateClient(redirectURI, groupID string) (string, string) {
	client := map[string]any{"name": "jellyscale", "callbackURLs": []string{redirectURI}, "isPublic": false, "pkceEnabled": true}
	created := decodeObject(provider.t, provider.api(http.MethodPost, "/api/oidc/clients", client))
	id := stringField(provider.t, created, "id")
	secretObject, ok := created["createdSecret"].(map[string]any)
	if !ok {
		provider.t.Fatalf("PocketID made no client secret: %v", created)
	}
	provider.api(http.MethodPut, "/api/oidc/clients/"+id+"/allowed-user-groups", map[string]any{"userGroupIds": []string{groupID}})
	client["isGroupRestricted"] = true
	provider.api(http.MethodPut, "/api/oidc/clients/"+id, client)
	return id, stringField(provider.t, secretObject, "secret")
}

// Refresh presents a refresh token to the provider, with the client's credentials,
// and returns the provider's status and body. The tool sends it, not the server.
func (provider *Provider) Refresh(clientID, secret, token string) (int, []byte) {
	provider.t.Helper()
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}}
	status, _, out, err := send(http.MethodPost, provider.Issuer+tokenPath, []byte(form.Encode()), map[string]string{
		"Content-Type":  "application/x-www-form-urlencoded",
		"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(clientID+":"+secret)),
	})
	if err != nil {
		provider.t.Fatalf("refresh at the provider: %v", err)
	}
	return status, out
}

// resolve reads a redirect's Location against the address it was sent to.
func resolve(t *testing.T, from, location string) string {
	t.Helper()
	base, err := url.Parse(from)
	if err != nil {
		t.Fatal(err)
	}
	next, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	return base.ResolveReference(next).String()
}

// isInteraction reports whether a redirect sends the browser to the pages a person answers.
func isInteraction(location string) bool {
	return strings.Contains(location, "/interaction?")
}
