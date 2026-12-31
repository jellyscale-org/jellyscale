package contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/people"
)

// publishedPeople is the part of the served contract that adding and renaming a
// person are checked against.
type publishedPeople struct {
	Actions map[string]json.RawMessage `json:"x-actions"`
	Reasons map[string]struct {
		Status int    `json:"status"`
		Action string `json:"action"`
		Owner  string `json:"owner"`
	} `json:"x-reasons"`
	Paths map[string]map[string]struct {
		OperationID string                `json:"operationId"`
		WhoMayCall  string                `json:"x-who-may-call"`
		Security    []map[string][]string `json:"security"`
		Refusals    []string              `json:"x-refusals"`
	} `json:"paths"`
	Components struct {
		Schemas map[string]struct {
			Required   []string                   `json:"required"`
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"schemas"`
	} `json:"components"`
}

func readPublishedPeople(t *testing.T, server *Server) publishedPeople {
	t.Helper()
	answer := httptest.NewRecorder()
	server.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	var document publishedPeople
	if err := json.Unmarshal(answer.Body.Bytes(), &document); err != nil {
		t.Fatalf("the contract: %v: %s", err, answer.Body.String())
	}
	return document
}

// Adding and renaming a person are additive v1 operations beside listing and
// selecting one: open to any signed-in device of either kind, answering the
// refusals each can meet, and taking nothing but the name.
func TestContractPublishesAddingAndRenamingAPerson(t *testing.T) {
	document := readPublishedPeople(t, readyServer(t))
	create := document.Paths["/api/{version}/profiles"]["post"]
	rename := document.Paths["/api/{version}/profiles/{profileId}/name"]["put"]
	if create.OperationID != "createProfile" || rename.OperationID != "renameProfile" {
		t.Fatalf("the operations are %q and %q, want createProfile and renameProfile", create.OperationID, rename.OperationID)
	}
	common := []string{"invalid-request", "name-not-valid", "name-taken", "not-signed-in", "request-timed-out", "unavailable", "failed", "version-not-served", "wrong-origin"}
	for _, row := range []struct {
		name       string
		whoMayCall string
		refusals   []string
		want, not  []string
	}{
		{"createProfile", create.WhoMayCall, create.Refusals, append([]string{"too-many-people"}, common...), []string{"not-allowed"}},
		{"renameProfile", rename.WhoMayCall, rename.Refusals, append([]string{"not-allowed"}, common...), []string{"too-many-people"}},
	} {
		if row.whoMayCall != "signed-in-device" {
			t.Errorf("%s is open to %q, want signed-in-device", row.name, row.whoMayCall)
		}
		for _, want := range row.want {
			if !slices.Contains(row.refusals, want) {
				t.Errorf("%s refusals are %v, want %s", row.name, row.refusals, want)
			}
		}
		for _, not := range row.not {
			if slices.Contains(row.refusals, not) {
				t.Errorf("%s refusals are %v, which hold %s", row.name, row.refusals, not)
			}
		}
	}
	for name, security := range map[string][]map[string][]string{"createProfile": create.Security, "renameProfile": rename.Security} {
		if len(security) != 2 || security[0]["deviceCredential"] == nil || security[1]["webSessionCookie"] == nil || security[1]["webPageKey"] == nil {
			t.Errorf("%s security is %v, want a bearer credential, or a browser's cookie with its page key", name, security)
		}
	}
	name := document.Components.Schemas["ProfileName"]
	if !slices.Equal(name.Required, []string{"name"}) || len(name.Properties) != 1 {
		t.Errorf("ProfileName requires %v and takes %v, want only name", name.Required, name.Properties)
	}
}

// Removing a person is an additive v1 operation beside the others: open to any
// signed-in device of either kind, reading no body, and answering the refusals
// it can meet and no others.
func TestContractPublishesRemovingAPerson(t *testing.T) {
	document := readPublishedPeople(t, readyServer(t))
	remove := document.Paths["/api/{version}/profiles/{profileId}"]["delete"]
	if remove.OperationID != "removeProfile" {
		t.Fatalf("the operation is %q, want removeProfile", remove.OperationID)
	}
	if remove.WhoMayCall != "signed-in-device" {
		t.Errorf("removeProfile is open to %q, want signed-in-device", remove.WhoMayCall)
	}
	if security := remove.Security; len(security) != 2 || security[0]["deviceCredential"] == nil || security[1]["webSessionCookie"] == nil || security[1]["webPageKey"] == nil {
		t.Errorf("removeProfile security is %v, want a bearer credential, or a browser's cookie with its page key", security)
	}
	want := []string{"failed", "last-person", "limited-profile", "management-required", "not-allowed", "not-signed-in", "pin-required", "unavailable", "version-not-served", "wrong-origin"}
	if got := slices.Sorted(slices.Values(remove.Refusals)); !slices.Equal(got, want) {
		t.Errorf("removeProfile refusals are %v, want %v", got, want)
	}
}

// Each refusal of adding, renaming or removing a person is a reason of its own that reuses
// a published action, so an app built before it falls back to what it already
// does for that action, and the server answers it as published.
func TestAddingAndRenamingAPersonRefuseWithPublishedReasons(t *testing.T) {
	server := readyServer(t)
	document := readPublishedPeople(t, server)
	for _, row := range []struct {
		err        error
		reason     string
		status     int
		action     string
		operations []string
	}{
		{people.NameTaken, "name-taken", http.StatusConflict, "reload", []string{"createProfile", "renameProfile"}},
		{people.TooManyPeople, "too-many-people", http.StatusConflict, "ask-operator", []string{"createProfile"}},
		{people.NameNotValid, "name-not-valid", http.StatusBadRequest, "update-app", []string{"createProfile", "renameProfile"}},
		{people.NotAllowed, "not-allowed", http.StatusForbidden, "reload", []string{"renameProfile", "removeProfile"}},
		{people.LastPerson, "last-person", http.StatusConflict, "reload", []string{"removeProfile"}},
	} {
		published, ok := document.Reasons[row.reason]
		if !ok || published.Status != row.status || published.Action != row.action || published.Owner != "People" {
			t.Errorf("%s = %+v, want %d %s owned by People", row.reason, published, row.status, row.action)
		}
		if _, known := document.Actions[published.Action]; !known {
			t.Errorf("%s names action %q, which the contract does not publish", row.reason, published.Action)
		}
		for _, operation := range row.operations {
			refused := httptest.NewRecorder()
			server.refuseError(refused, operation, row.err)
			var body struct{ Service, Reason, Action string }
			if err := json.Unmarshal(refused.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if refused.Code != row.status || body.Service != "jellyscale" || body.Reason != row.reason || body.Action != row.action {
				t.Errorf("%s answers %d %+v, want %d %s with action %s", operation, refused.Code, body, row.status, row.reason, row.action)
			}
		}
	}
}

// A body that names no name, or one that is not text, is invalid-request: the
// people service is not asked, and only a text that cleans to nothing is
// name-not-valid.
func TestAddingOrRenamingAPersonRefusesABodyWithoutAName(t *testing.T) {
	server := readyServer(t)
	const profileID = "1f8f7c2a-4a63-4b8e-9fd4-6b7f9b4e2a10"
	oversized := `{"name":"` + strings.Repeat("x", bodyLimit) + `"}`
	for _, row := range []struct {
		name string
		body string
	}{
		{"an empty body", ``},
		{"no JSON", `Kids`},
		{"an array", `["Kids"]`},
		{"no name", `{}`},
		{"a name of null", `{"name":null}`},
		{"a number for the name", `{"name":5}`},
		{"an object for the name", `{"name":{"first":"Kids"}}`},
		{"an array for the name", `{"name":["Kids"]}`},
		{"a name cut short", `{"name":"Kids"`},
		{"a body over the limit", oversized},
	} {
		for operation, serve := range map[string]func(http.ResponseWriter, *http.Request){
			"createProfile": func(writer http.ResponseWriter, request *http.Request) { server.createProfile(writer, request, nil) },
			"renameProfile": func(writer http.ResponseWriter, request *http.Request) {
				server.renameProfile(writer, request, map[string]string{"profileId": profileID})
			},
		} {
			t.Run(operation+" with "+row.name, func(t *testing.T) {
				answer := httptest.NewRecorder()
				serve(answer, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(row.body)))
				var body struct{ Service, Reason, Action string }
				if err := json.Unmarshal(answer.Body.Bytes(), &body); err != nil {
					t.Fatalf("%v: %s", err, answer.Body.String())
				}
				if answer.Code != http.StatusBadRequest || body.Reason != "invalid-request" || body.Action != "update-app" {
					t.Fatalf("answered %d %s, want 400 invalid-request with action update-app", answer.Code, answer.Body.String())
				}
			})
		}
	}
}
