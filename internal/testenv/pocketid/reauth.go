package pocketid

import (
	"encoding/json"
	"net/http"
	"testing"
)

// Asked is what the provider put to a person who followed an authorize address
// with the session they already have at it.
type Asked struct {
	Redirected     bool   // The provider sent the browser on at once, asking nothing.
	Step           string // The step it asked for first: "reauthenticate" or "consent".
	WithoutPasskey int    // The provider's status when "reauthenticate" is answered with the session alone, else 0.
}

// Asked follows an authorize address as the person's browser does, and reports what
// the provider asked for first. It answers no step but that one, and never with a
// passkey, so it shows what a session alone can do.
func (person *Person) Asked(t *testing.T, authorize string) Asked {
	t.Helper()
	location := person.redirect(t, http.MethodGet, authorize)
	if !isInteraction(location) {
		return Asked{Redirected: true}
	}
	interaction := queryValue(t, location, "interaction")
	asked := Asked{Step: person.currentStep(t, interaction)}
	if asked.Step != "reauthenticate" {
		return asked
	}
	data, err := json.Marshal(map[string]any{"step": "reauthenticate"})
	if err != nil {
		t.Fatal(err)
	}
	status, _, _, err := send(http.MethodPost, person.provider.Issuer+"/api/oidc/interactions/"+interaction+"/complete", data, person.headers())
	if err != nil {
		t.Fatalf("answering the provider's reauthenticate step: %v", err)
	}
	asked.WithoutPasskey = status
	return asked
}
