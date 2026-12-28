package contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func TestIdentityAdvertisesRemoveFromContinueWatching(t *testing.T) {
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
	if !slices.Contains(identity.Versions[0].Operations, "removeFromContinueWatching") {
		t.Errorf("identity does not advertise removeFromContinueWatching: %v", identity.Versions[0].Operations)
	}
}

func TestContractPublishesRemoveFromContinueWatching(t *testing.T) {
	server := readyServer(t)
	answer := httptest.NewRecorder()
	server.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if answer.Code != http.StatusOK {
		t.Fatalf("contract: status %d, body %q", answer.Code, answer.Body.String())
	}
	var document struct {
		Paths map[string]map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	entry := document.Paths["/api/{version}/continue-watching/{titleId}"]["delete"]
	if entry == nil {
		t.Fatal("contract missing DELETE /api/{version}/continue-watching/{titleId}")
	}
	if entry["operationId"] != "removeFromContinueWatching" || entry["x-who-may-call"] != "signed-in-device" {
		t.Fatalf("operation metadata = %v, want removeFromContinueWatching for signed-in-device", entry)
	}
	security, _ := entry["security"].([]any)
	if len(security) != 2 {
		t.Errorf("security = %v, want bearer and web cookie/page key", security)
	}
	refusals, _ := entry["x-refusals"].([]any)
	for _, want := range []string{"invalid-request", "not-signed-in", "wrong-origin", "version-not-served", "unavailable", "failed"} {
		if !slices.Contains(refusals, any(want)) {
			t.Errorf("refusals = %v, want %s", refusals, want)
		}
	}
	responses, _ := entry["responses"].(map[string]any)
	if responses["204"] == nil {
		t.Errorf("responses missing 204: %v", responses)
	}
}

func TestRemoveFromContinueWatchingAuthOriginAndValidation(t *testing.T) {
	const titleID = "5eb97db7-0e14-4f7e-a883-38f7173f875f"
	server := readyServer(t)

	assertHeaders := func(t *testing.T, recorder *httptest.ResponseRecorder) {
		t.Helper()
		if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if got := recorder.Header().Get("Vary"); got != "Authorization, Cookie, Jellyscale-Page-Key" {
			t.Errorf("Vary = %q, want Authorization, Cookie, Jellyscale-Page-Key", got)
		}
	}
	assertRefusal := func(t *testing.T, recorder *httptest.ResponseRecorder, wantStatus int, wantReason string) {
		t.Helper()
		if recorder.Code != wantStatus {
			t.Fatalf("status %d, want %d: %s", recorder.Code, wantStatus, recorder.Body.String())
		}
		var refusal map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &refusal); err != nil {
			t.Fatalf("invalid refusal JSON %q: %v", recorder.Body.String(), err)
		}
		if refusal["service"] != "jellyscale" || refusal["reason"] != wantReason {
			t.Fatalf("refusal = %v, want reason %q", refusal, wantReason)
		}
	}

	t.Run("unauthenticated", func(t *testing.T) {
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v1/continue-watching/"+titleID, nil))
		assertHeaders(t, rec)
		assertRefusal(t, rec, http.StatusUnauthorized, "not-signed-in")
	})

	t.Run("wrong browser origin", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/continue-watching/"+titleID, nil)
		req.AddCookie(&http.Cookie{Name: server.webSessionCookieName(), Value: "session-token"})
		req.Header.Set(pageKeyHeader, "page-key")
		req.Header.Set("Origin", "https://other.example.test")
		server.ServeHTTP(rec, req)
		assertHeaders(t, rec)
		assertRefusal(t, rec, http.StatusForbidden, "wrong-origin")
	})

	t.Run("missing browser origin headers", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/continue-watching/"+titleID, nil)
		req.AddCookie(&http.Cookie{Name: server.webSessionCookieName(), Value: "session-token"})
		req.Header.Set(pageKeyHeader, "page-key")
		server.ServeHTTP(rec, req)
		assertHeaders(t, rec)
		assertRefusal(t, rec, http.StatusForbidden, "wrong-origin")
	})

	t.Run("version not served", func(t *testing.T) {
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/api/v99/continue-watching/"+titleID, nil))
		assertHeaders(t, rec)
		assertRefusal(t, rec, http.StatusNotFound, "version-not-served")
	})

	t.Run("malformed title id", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/continue-watching/not-a-uuid", nil)
		server.removeFromContinueWatching(rec, req, map[string]string{"titleId": "not-a-uuid"})
		assertRefusal(t, rec, http.StatusBadRequest, "invalid-request")
	})
}

func TestIdentityAndContractPublishSetTitleWatched(t *testing.T) {
	server := readyServer(t)

	idRec := httptest.NewRecorder()
	server.ServeHTTP(idRec, httptest.NewRequest(http.MethodGet, "/api", nil))
	if idRec.Code != http.StatusOK {
		t.Fatalf("identity: status %d, body %q", idRec.Code, idRec.Body.String())
	}
	var identity struct {
		Versions []struct {
			Operations []string `json:"operations"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(idRec.Body.Bytes(), &identity); err != nil || len(identity.Versions) != 1 {
		t.Fatalf("identity is %q: %v", idRec.Body.String(), err)
	}
	if !slices.Contains(identity.Versions[0].Operations, "setTitleWatched") {
		t.Errorf("identity does not advertise setTitleWatched: %v", identity.Versions[0].Operations)
	}

	cRec := httptest.NewRecorder()
	server.ServeHTTP(cRec, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if cRec.Code != http.StatusOK {
		t.Fatalf("contract: status %d, body %q", cRec.Code, cRec.Body.String())
	}
	var document struct {
		Paths map[string]map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(cRec.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	entry := document.Paths["/api/{version}/titles/{titleId}/watched"]["put"]
	if entry == nil {
		t.Fatal("contract missing PUT /api/{version}/titles/{titleId}/watched")
	}
	if entry["operationId"] != "setTitleWatched" || entry["x-who-may-call"] != "signed-in-device" {
		t.Fatalf("operation metadata = %v, want setTitleWatched for signed-in-device", entry)
	}
	security, _ := entry["security"].([]any)
	if len(security) != 2 {
		t.Errorf("security = %v, want bearer and web cookie/page key", security)
	}
	refusals, _ := entry["x-refusals"].([]any)
	for _, want := range []string{"invalid-request", "title-not-found", "not-signed-in", "wrong-origin", "request-timed-out", "version-not-served", "unavailable", "failed"} {
		if !slices.Contains(refusals, any(want)) {
			t.Errorf("refusals = %v, want %s", refusals, want)
		}
	}
	responses, _ := entry["responses"].(map[string]any)
	if responses["204"] == nil {
		t.Errorf("responses missing 204: %v", responses)
	}

	var schemasDoc struct {
		Components struct {
			Schemas map[string]struct {
				Required   []string       `json:"required"`
				Properties map[string]any `json:"properties"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(cRec.Body.Bytes(), &schemasDoc); err != nil {
		t.Fatal(err)
	}
	for name, wantReq := range map[string][]string{
		"FilmDetails":    {"watched", "positionMs", "lengthMs"},
		"EpisodeDetails": {"watched", "positionMs", "lengthMs"},
		"ShowDetails":    {"continueEpisode"},
	} {
		schema := schemasDoc.Components.Schemas[name]
		for _, field := range wantReq {
			if !slices.Contains(schema.Required, field) {
				t.Errorf("%s.required = %v, want %q", name, schema.Required, field)
			}
			if schema.Properties[field] == nil {
				t.Errorf("%s.properties missing %q", name, field)
			}
		}
	}
}

func TestSetTitleWatchedAuthOriginAndValidation(t *testing.T) {
	const titleID = "5eb97db7-0e14-4f7e-a883-38f7173f875f"
	server := readyServer(t)

	assertHeaders := func(t *testing.T, recorder *httptest.ResponseRecorder) {
		t.Helper()
		if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", got)
		}
		if got := recorder.Header().Get("Vary"); got != "Authorization, Cookie, Jellyscale-Page-Key" {
			t.Errorf("Vary = %q, want Authorization, Cookie, Jellyscale-Page-Key", got)
		}
	}
	assertRefusal := func(t *testing.T, recorder *httptest.ResponseRecorder, wantStatus int, wantReason string) {
		t.Helper()
		if recorder.Code != wantStatus {
			t.Fatalf("status %d, want %d: %s", recorder.Code, wantStatus, recorder.Body.String())
		}
		var refusal map[string]any
		if err := json.Unmarshal(recorder.Body.Bytes(), &refusal); err != nil {
			t.Fatalf("invalid refusal JSON %q: %v", recorder.Body.String(), err)
		}
		if refusal["service"] != "jellyscale" || refusal["reason"] != wantReason {
			t.Fatalf("refusal = %v, want reason %q", refusal, wantReason)
		}
	}

	t.Run("unauthenticated", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/v1/titles/"+titleID+"/watched", strings.NewReader(`{"watched":true}`))
		server.ServeHTTP(rec, req)
		assertHeaders(t, rec)
		assertRefusal(t, rec, http.StatusUnauthorized, "not-signed-in")
	})

	t.Run("wrong browser origin", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/v1/titles/"+titleID+"/watched", strings.NewReader(`{"watched":true}`))
		req.AddCookie(&http.Cookie{Name: server.webSessionCookieName(), Value: "session-token"})
		req.Header.Set(pageKeyHeader, "page-key")
		req.Header.Set("Origin", "https://other.example.test")
		server.ServeHTTP(rec, req)
		assertHeaders(t, rec)
		assertRefusal(t, rec, http.StatusForbidden, "wrong-origin")
	})

	t.Run("missing browser origin headers", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/v1/titles/"+titleID+"/watched", strings.NewReader(`{"watched":true}`))
		req.AddCookie(&http.Cookie{Name: server.webSessionCookieName(), Value: "session-token"})
		req.Header.Set(pageKeyHeader, "page-key")
		server.ServeHTTP(rec, req)
		assertHeaders(t, rec)
		assertRefusal(t, rec, http.StatusForbidden, "wrong-origin")
	})

	t.Run("version not served", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/v99/titles/"+titleID+"/watched", strings.NewReader(`{"watched":true}`))
		server.ServeHTTP(rec, req)
		assertHeaders(t, rec)
		assertRefusal(t, rec, http.StatusNotFound, "version-not-served")
	})

	t.Run("malformed title id", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/api/v1/titles/not-a-uuid/watched", strings.NewReader(`{"watched":true}`))
		server.setTitleWatched(rec, req, map[string]string{"titleId": "not-a-uuid"})
		assertRefusal(t, rec, http.StatusBadRequest, "invalid-request")
	})

	for name, body := range map[string]string{
		"empty body":       "",
		"null body":        "null",
		"missing watched":  "{}",
		"non-bool watched": `{"watched":"yes"}`,
		"malformed json":   `{`,
		"trailing token":   `{"watched":true} {}`,
		"oversized body":   `{"watched":true,"pad":"` + strings.Repeat("a", bodyLimit) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPut, "/api/v1/titles/"+titleID+"/watched", strings.NewReader(body))
			server.setTitleWatched(rec, req, map[string]string{"titleId": titleID})
			assertRefusal(t, rec, http.StatusBadRequest, "invalid-request")
		})
	}
}
