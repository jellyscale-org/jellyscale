package contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

// The account's display name is an addition to the answer of me, not a change to
// it: an older client's required list is unchanged, the name is bounded and said
// to be left out when absent, and no email address or picture is published beside it.
func TestMePublishesTheAccountNameAdditively(t *testing.T) {
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	answer := httptest.NewRecorder()
	server.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if answer.Code != http.StatusOK {
		t.Fatalf("contract: status %d, body %q", answer.Code, answer.Body.String())
	}
	var document struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string `json:"required"`
				Properties map[string]struct {
					Type        any    `json:"type"` // a list on nullable properties elsewhere
					MinLength   int    `json:"minLength"`
					MaxLength   int    `json:"maxLength"`
					Description string `json:"description"`
				} `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	me, found := document.Components.Schemas["Me"]
	if !found {
		t.Fatal("the contract publishes no Me schema")
	}
	if !slices.Equal(me.Required, []string{"isOperator"}) {
		t.Errorf("Me requires %v, want only isOperator; an older client would refuse a server that adds a field", me.Required)
	}
	name, found := me.Properties["accountName"]
	if !found {
		t.Fatal("Me does not publish accountName")
	}
	if name.Type != "string" || name.MinLength != 1 || name.MaxLength != 128 {
		t.Errorf("accountName is %+v, want a string of 1 to 128 characters", name)
	}
	if !strings.Contains(name.Description, "omitted when absent") {
		t.Errorf("accountName does not say an absent name is omitted: %q", name.Description)
	}
	for property := range me.Properties {
		if property != "isOperator" && property != "accountName" {
			t.Errorf("Me publishes %s, want only isOperator and accountName", property)
		}
	}
}
