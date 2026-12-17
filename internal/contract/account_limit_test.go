package contract

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"jellyscale/internal/playback"
)

// An account at the operator's playback limit is an additive v1 refusal that
// reuses a published action, so an app built before it falls back to what it
// already does for that action.
func TestTheAccountLimitRefusalIsAnAdditiveReasonWithAPublishedAction(t *testing.T) {
	server := readyServer(t)
	answer := httptest.NewRecorder()
	server.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	var document struct {
		Actions map[string]json.RawMessage `json:"x-actions"`
		Reasons map[string]struct {
			Status int    `json:"status"`
			Action string `json:"action"`
			Owner  string `json:"owner"`
		} `json:"x-reasons"`
		Paths map[string]map[string]struct {
			OperationID string   `json:"operationId"`
			Refusals    []string `json:"x-refusals"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(answer.Body.Bytes(), &document); err != nil {
		t.Fatal(err)
	}
	reason, ok := document.Reasons["account-stream-limit"]
	if !ok || reason.Status != http.StatusConflict || reason.Action != "retry" || reason.Owner != "Playback" {
		t.Errorf("account-stream-limit = %+v, want 409 retry owned by Playback", reason)
	}
	if _, published := document.Actions[reason.Action]; !published {
		t.Errorf("account-stream-limit names action %q, which the contract does not publish", reason.Action)
	}
	if start := document.Paths["/api/{version}/playbacks"]["post"]; start.OperationID != "startPlayback" || !slices.Contains(start.Refusals, "account-stream-limit") {
		t.Errorf("startPlayback = %+v, want the account-stream-limit refusal", start)
	}

	refused := httptest.NewRecorder()
	server.refusePlayback(refused, "startPlayback", playback.AccountStreamLimit)
	var body struct{ Reason, Action string }
	if err := json.Unmarshal(refused.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if refused.Code != http.StatusConflict || body.Reason != "account-stream-limit" || body.Action != "retry" {
		t.Errorf("a refused Play answers %d %+v, want 409 account-stream-limit with action retry", refused.Code, body)
	}
	if after := refused.Header().Get("Retry-After"); after != "" {
		t.Errorf("a refusal that waits on no clock carries Retry-After %q", after)
	}
}
