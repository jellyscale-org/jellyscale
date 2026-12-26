package contract

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestIdentityAdvertisesPersonalCollections(t *testing.T) {
	server := readyServer(t)
	answer := httptest.NewRecorder()
	server.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/api", nil))
	if answer.Code != http.StatusOK {
		t.Fatalf("identity: status %d, body %q", answer.Code, answer.Body.String())
	}
	var identity struct {
		Versions []struct {
			Operations []string `json:"operations"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &identity); err != nil || len(identity.Versions) != 1 {
		t.Fatalf("identity is %q: %v", answer.Body.String(), err)
	}
	for _, operation := range []string{
		"listCollections",
		"createCollection",
		"getCollection",
		"renameCollection",
		"deleteCollection",
		"addCollectionItem",
		"removeCollectionItem",
		"reorderCollectionItems",
	} {
		if !slices.Contains(identity.Versions[0].Operations, operation) {
			t.Errorf("identity does not advertise %s: %v", operation, identity.Versions[0].Operations)
		}
	}
}

func TestContractPublishesPersonalCollectionsForSignedInDevices(t *testing.T) {
	server := readyServer(t)
	answer := httptest.NewRecorder()
	server.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if answer.Code != http.StatusOK {
		t.Fatalf("contract: status %d, body %q", answer.Code, answer.Body.String())
	}
	var document struct {
		Reasons    map[string]map[string]any            `json:"x-reasons"`
		Paths      map[string]map[string]map[string]any `json:"paths"`
		Components struct {
			Schemas map[string]map[string]any `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}

	for name, wantStatus := range map[string]float64{
		"collection-not-found": 404,
		"too-many-collections": 409,
		"collection-full":      409,
		"collection-changed":   409,
	} {
		reason := document.Reasons[name]
		if reason == nil {
			t.Fatalf("contract does not publish reason %s", name)
		}
		if reason["status"] != wantStatus || reason["action"] != "reload" || reason["owner"] != "Finding" {
			t.Errorf("reason %s = %v, want status=%v action=reload owner=Finding", name, reason, wantStatus)
		}
	}

	operations := []struct {
		path, method, id string
		refusals         []string
	}{
		{"/api/{version}/collections", "get", "listCollections", []string{"not-signed-in", "wrong-origin", "version-not-served"}},
		{"/api/{version}/collections", "post", "createCollection", []string{"invalid-request", "too-many-collections", "not-signed-in", "wrong-origin", "request-timed-out", "version-not-served"}},
		{"/api/{version}/collections/{collectionId}", "get", "getCollection", []string{"collection-not-found", "not-signed-in", "wrong-origin", "version-not-served"}},
		{"/api/{version}/collections/{collectionId}", "delete", "deleteCollection", []string{"collection-not-found", "not-signed-in", "wrong-origin", "version-not-served"}},
		{"/api/{version}/collections/{collectionId}/name", "put", "renameCollection", []string{"invalid-request", "collection-not-found", "not-signed-in", "wrong-origin", "request-timed-out", "version-not-served"}},
		{"/api/{version}/collections/{collectionId}/items", "post", "addCollectionItem", []string{"invalid-request", "collection-not-found", "title-not-found", "collection-full", "not-signed-in", "wrong-origin", "request-timed-out", "version-not-served"}},
		{"/api/{version}/collections/{collectionId}/items/{titleId}", "delete", "removeCollectionItem", []string{"invalid-request", "collection-not-found", "not-signed-in", "wrong-origin", "version-not-served"}},
		{"/api/{version}/collections/{collectionId}/items/order", "put", "reorderCollectionItems", []string{"invalid-request", "collection-not-found", "collection-changed", "not-signed-in", "wrong-origin", "request-timed-out", "version-not-served"}},
	}
	for _, op := range operations {
		entry := document.Paths[op.path][op.method]
		if entry == nil {
			t.Errorf("contract missing %s %s", op.method, op.path)
			continue
		}
		if entry["operationId"] != op.id || entry["x-who-may-call"] != "signed-in-device" {
			t.Errorf("%s %s = %v, want %s for signed-in-device", op.method, op.path, entry, op.id)
		}
		security, _ := entry["security"].([]any)
		if len(security) != 2 {
			t.Errorf("%s security = %v, want bearer and web cookie/page key", op.id, security)
		}
		refusals, _ := entry["x-refusals"].([]any)
		for _, want := range op.refusals {
			if !slices.Contains(refusals, any(want)) {
				t.Errorf("%s refusals = %v, want %s", op.id, refusals, want)
			}
		}
	}

	for _, schema := range []string{
		"PersonalCollectionSummary",
		"PersonalCollection",
		"PersonalCollectionList",
		"CollectionNameRequest",
		"CollectionItemRequest",
		"ReorderCollectionRequest",
	} {
		if document.Components.Schemas[schema] == nil {
			t.Errorf("contract missing schema %s", schema)
		}
	}
}

func TestCollectionHandlersRejectInvalidPayloadsBeforeDB(t *testing.T) {
	server := readyServer(t)
	assertInvalid := func(t *testing.T, recorder *httptest.ResponseRecorder) {
		t.Helper()
		if recorder.Code != http.StatusBadRequest {
			t.Fatalf("status %d, want 400: %s", recorder.Code, recorder.Body.String())
		}
		var refusal map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &refusal); err != nil {
			t.Fatalf("invalid refusal JSON %q: %v", recorder.Body.String(), err)
		}
		if refusal["service"] != "jellyscale" || refusal["reason"] != "invalid-request" || refusal["action"] != "update-app" {
			t.Fatalf("refusal = %v, want invalid-request", refusal)
		}
	}

	badNameBodies := []string{"", "null", "{}", `{"name":null}`, `{"name":42}`, "{bad", `{"name":"` + strings.Repeat("a", bodyLimit+10) + `"}`}
	for _, body := range badNameBodies {
		t.Run("create/"+body[:min(len(body), 16)], func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/collections", bytes.NewBufferString(body))
			server.createCollection(rec, req, nil)
			assertInvalid(t, rec)
		})
	}

	badItemBodies := []string{"", "null", "{}", `{"titleId":null}`, `{"titleId":"not-a-uuid"}`, `{"titleId":123}`}
	for _, body := range badItemBodies {
		t.Run("add/"+body, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/collections/3c1f9a2e-7b4d-4c88-9d3e-2f4a6b8c0d12/items", bytes.NewBufferString(body))
			server.addCollectionItem(rec, req, map[string]string{"collectionId": "3c1f9a2e-7b4d-4c88-9d3e-2f4a6b8c0d12"})
			assertInvalid(t, rec)
		})
	}

	t.Run("remove/malformed-title", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/collections/3c1f9a2e-7b4d-4c88-9d3e-2f4a6b8c0d12/items/not-a-uuid", nil)
		server.removeCollectionItem(rec, req, map[string]string{"collectionId": "3c1f9a2e-7b4d-4c88-9d3e-2f4a6b8c0d12", "titleId": "not-a-uuid"})
		assertInvalid(t, rec)
	})

	badOrderBodies := []string{"", "null", "{}", `{"titleIds":null}`, `{"titleIds":"bad"}`, `{"titleIds":["not-a-uuid"]}`, `{"titleIds":["5eb97db7-0e14-4f7e-a883-38f7173f875f","5EB97DB7-0E14-4F7E-A883-38F7173F875F"]}`}
	for _, body := range badOrderBodies {
		t.Run("reorder/"+body[:min(len(body), 24)], func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPut, "/api/v1/collections/3c1f9a2e-7b4d-4c88-9d3e-2f4a6b8c0d12/items/order", bytes.NewBufferString(body))
			server.reorderCollectionItems(rec, req, map[string]string{"collectionId": "3c1f9a2e-7b4d-4c88-9d3e-2f4a6b8c0d12"})
			assertInvalid(t, rec)
		})
	}
}
