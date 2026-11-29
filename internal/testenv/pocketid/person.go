package pocketid

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// Person is one person at the provider, and the provider session their sign-in gives the browser.
type Person struct {
	provider *Provider
	userID   string
	session  string // The Cookie header of the provider's session; empty until the person signs in.
}

// Person is the person whose account at the provider has the id userID.
func (provider *Provider) Person(userID string) *Person {
	return &Person{provider: provider, userID: userID}
}

// Landing is where the provider sent the browser last, and the steps the
// person was shown on the way.
type Landing struct {
	Address string   // The last redirect's address: the server's return address, or the provider's error page.
	Shown   []string // "sign-in" and "consent", in the order the person saw them.
}

// Authorize carries the person's browser from an authorize address the server
// sent it to. As the person would, it signs in if the provider asks, and
// presses Allow with the scopes in grant ticked. A person the provider refuses
// lands on its error page, with no code.
func (person *Person) Authorize(t *testing.T, authorize string, grant []string) Landing {
	t.Helper()
	location := person.redirect(t, http.MethodGet, authorize)
	if !isInteraction(location) {
		return Landing{Address: location}
	}
	interaction := queryValue(t, location, "interaction")
	var shown []string
	if person.currentStep(t, interaction) == "authenticate" {
		if person.session == "" {
			person.signIn(t)
			shown = append(shown, "sign-in")
		}
		if person.currentStep(t, interaction) == "authenticate" {
			person.complete(t, interaction, map[string]any{"step": "authenticate"})
		}
	}
	answer := person.complete(t, interaction, map[string]any{"step": "consent", "scopes": grant})
	shown = append(shown, "consent")
	resume := person.redirect(t, http.MethodGet, person.provider.Issuer+stringField(t, answer, "redirectUrl"))
	return Landing{Address: resume, Shown: shown}
}

// signIn signs the person in at the provider with a one-time login code, the
// way the provider's sign-in page does for a code.
func (person *Person) signIn(t *testing.T) {
	t.Helper()
	path := fmt.Sprintf("/api/users/%s/one-time-access-token", person.userID)
	token := stringField(t, decodeObject(t, person.provider.api(http.MethodPost, path, map[string]any{"ttl": "15m"})), "token")
	status, header, out, err := send(http.MethodPost, person.provider.Issuer+"/api/one-time-access-token/"+token, []byte("{}"), person.headers())
	cookie := header.Get("Set-Cookie")
	if err != nil || status != http.StatusOK || cookie == "" {
		t.Fatalf("the provider did not sign the person in: status %d, error %v: %s", status, err, out)
	}
	person.session = strings.Split(cookie, ";")[0]
}

// headers are the browser's: its agent, and the provider's session once there is one.
func (person *Person) headers() map[string]string {
	header := map[string]string{"User-Agent": personAgent, "Content-Type": "application/json"}
	if person.session != "" {
		header["Cookie"] = person.session
	}
	return header
}

// redirect makes one browser request and returns the address it was redirected to.
func (person *Person) redirect(t *testing.T, method, target string) string {
	t.Helper()
	status, header, out, err := send(method, target, nil, person.headers())
	location := header.Get("Location")
	if err != nil || location == "" {
		t.Fatalf("%s %s: status %d, error %v, and no redirect: %s", method, target, status, err, out)
	}
	return resolve(t, target, location)
}

// currentStep is the step the provider is asking for at an interaction.
func (person *Person) currentStep(t *testing.T, interaction string) string {
	t.Helper()
	status, _, out, err := send(http.MethodGet, person.provider.Issuer+"/api/oidc/interactions/"+interaction, nil, person.headers())
	if err != nil || status != http.StatusOK {
		t.Fatalf("interaction %s: status %d, error %v: %s", interaction, status, err, out)
	}
	return stringField(t, decodeObject(t, out), "currentStep")
}

// complete answers one step of an interaction and returns the provider's answer.
func (person *Person) complete(t *testing.T, interaction string, step map[string]any) map[string]any {
	t.Helper()
	data, err := json.Marshal(step)
	if err != nil {
		t.Fatal(err)
	}
	status, _, out, err := send(http.MethodPost, person.provider.Issuer+"/api/oidc/interactions/"+interaction+"/complete", data, person.headers())
	if err != nil || status != http.StatusOK {
		t.Fatalf("the provider refused step %v: status %d, error %v: %s", step["step"], status, err, out)
	}
	return decodeObject(t, out)
}
