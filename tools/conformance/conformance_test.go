package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	servercontract "jellyscale/internal/contract"
	"jellyscale/tools/internal/livecontract"
	"jellyscale/tools/internal/probeclient"
)

// fakeContract is a complete-enough contract document built in the test:
// every operation the suite calls, two reasons and their actions, and
// the Play request shape. It is invented here, never copied from the
// server's fragments, so a checker that secretly read a snapshot of the
// real contract could not pass against it.
func fakeContract(t *testing.T) map[string]any {
	t.Helper()
	paths := map[string]any{}
	for _, used := range usedOperations {
		methods, _ := paths[used.path].(map[string]any)
		if methods == nil {
			methods = map[string]any{}
			paths[used.path] = methods
		}
		op := map[string]any{
			"operationId":    used.id,
			"x-who-may-call": "signed-in-device",
			"x-refusals":     []string{"not-ready", "not-signed-in", "device-cannot-play"},
		}
		if used.id == "startPlayback" {
			op["requestBody"] = map[string]any{
				"content": map[string]any{
					"application/json": map[string]any{
						"schema": map[string]any{"$ref": "#/components/schemas/PlayRequest"},
					},
				},
			}
		}
		methods[used.method] = op
	}
	return map[string]any{
		"x-actions": map[string]any{"retry": "Again.", "sign-in": "Sign in."},
		"x-reasons": map[string]any{
			"not-ready":          map[string]any{"status": 409, "action": "retry", "owner": "Test", "meaning": "Not ready yet."},
			"not-signed-in":      map[string]any{"status": 401, "action": "sign-in", "owner": "Test", "meaning": "Sign in first."},
			"device-cannot-play": map[string]any{"status": 422, "action": "retry", "owner": "Test", "meaning": "This device cannot play it."},
		},
		"paths": paths,
		"components": map[string]any{"schemas": map[string]any{
			"PlayRequest": map[string]any{
				"required":   []string{"titleId", "device"},
				"properties": map[string]any{"titleId": map[string]any{"type": "string"}, "device": map[string]any{"$ref": "#/components/schemas/DeviceStatement"}, "startMs": map[string]any{"type": "integer"}},
			},
			"DeviceStatement": map[string]any{
				"properties": map[string]any{"delivery": map[string]any{}, "file": map[string]any{}, "video": map[string]any{}, "audio": map[string]any{}},
			},
		}},
	}
}

func encoded(t *testing.T, document map[string]any) []byte {
	t.Helper()
	body, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func TestChecksPassAgainstACompleteContract(t *testing.T) {
	doc, err := livecontract.Parse(encoded(t, fakeContract(t)))
	if err != nil {
		t.Fatal(err)
	}
	for name, problems := range map[string][]string{
		"operations":   checkOperations(doc, "v1"),
		"consistency":  checkConsistency(doc),
		"requestShape": checkRequestShape(doc),
	} {
		if len(problems) > 0 {
			t.Errorf("%s: %v", name, problems)
		}
	}
	if problems := checkRefusal(doc, "startPlayback", 409, "not-ready", "retry"); len(problems) > 0 {
		t.Errorf("a refusal the contract publishes exactly was called drift: %v", problems)
	}
}

// TestChangedContractChangesTheVerdict serves changed contracts over
// httptest and fetches them the way a run does. Each change — a dropped
// operation, a moved path, a reason pointing at an unpublished action —
// must turn a passing check into a named failure. A suite checking a
// copied snapshot instead of the served document would pass them all.
func TestChangedContractChangesTheVerdict(t *testing.T) {
	serve := func(t *testing.T, document map[string]any) (*livecontract.Document, error) {
		t.Helper()
		body := encoded(t, document)
		server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")
			switch request.URL.Path {
			case "/api":
				_, _ = writer.Write([]byte(`{"service":"jellyscale","versions":[{"version":"v1"}]}`))
			case "/api/v1/contract":
				_, _ = writer.Write(body)
			default:
				writer.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(server.Close)
		doc, version, err := fetchContract(context.Background(), probeclient.NewClient(server.URL))
		if err != nil {
			return nil, err
		}
		if version != "v1" {
			t.Fatalf("version %q, want v1", version)
		}
		return doc, nil
	}
	dropOperation := func(document map[string]any) {
		paths := document["paths"].(map[string]any)
		methods := paths["/api/{version}/playbacks"].(map[string]any)
		delete(methods, "post")
	}
	moveOperation := func(document map[string]any) {
		paths := document["paths"].(map[string]any)
		op := paths["/api/{version}/playbacks"].(map[string]any)["post"]
		delete(paths, "/api/{version}/playbacks")
		paths["/api/{version}/plays"] = map[string]any{"post": op}
	}
	breakAction := func(document map[string]any) {
		reasons := document["x-reasons"].(map[string]any)
		reasons["not-ready"].(map[string]any)["action"] = "no-such-action"
	}
	for name, mutate := range map[string]func(map[string]any){"dropped operation": dropOperation, "moved path": moveOperation} {
		t.Run(name, func(t *testing.T) {
			document := fakeContract(t)
			mutate(document)
			doc, err := serve(t, document)
			if err != nil {
				t.Fatalf("reading the changed contract: %v", err)
			}
			problems := append(checkOperations(doc, "v1"), checkConsistency(doc)...)
			if len(problems) == 0 {
				t.Fatalf("the changed contract passed every check: %s", name)
			}
			t.Logf("drift reported as: %s", strings.Join(problems, "; "))
		})
	}
	// A reason naming an unpublished action is refused at read time by the
	// shared reader: drift reported, never a usable document.
	t.Run("unpublished action", func(t *testing.T) {
		document := fakeContract(t)
		breakAction(document)
		if _, err := serve(t, document); err == nil || !strings.Contains(err.Error(), "no-such-action") {
			t.Fatalf("the changed contract was read without complaint: %v", err)
		} else {
			t.Logf("drift reported as: %s", err)
		}
	})
	t.Run("unchanged", func(t *testing.T) {
		doc, err := serve(t, fakeContract(t))
		if err != nil {
			t.Fatal(err)
		}
		if problems := append(checkOperations(doc, "v1"), checkConsistency(doc)...); len(problems) > 0 {
			t.Errorf("the unchanged contract failed: %v", problems)
		}
	})
}

// TestRefusalDriftIsCaught checks real refusals against the fake
// contract: an unpublished reason, a wrong status, a wrong action and a
// reason the operation does not publish are each drift; the published
// combination is not.
func TestRefusalDriftIsCaught(t *testing.T) {
	doc, err := livecontract.Parse(encoded(t, fakeContract(t)))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		opID     string
		status   int
		reason   string
		action   string
		wantFail bool
	}{
		{"unpublished reason", "startPlayback", 409, "made-up-reason", "retry", true},
		{"wrong status", "startPlayback", 200, "not-ready", "retry", true},
		{"wrong action", "startPlayback", 409, "not-ready", "sign-in", true},
		{"exact", "startPlayback", 409, "not-ready", "retry", false},
	}
	for _, each := range cases {
		problems := checkRefusal(doc, each.opID, each.status, each.reason, each.action)
		if each.wantFail && len(problems) == 0 {
			t.Errorf("%s: refusal %s passed, want drift", each.name, each.reason)
		}
		if !each.wantFail && len(problems) > 0 {
			t.Errorf("%s: refusal %s called drift: %v", each.name, each.reason, problems)
		}
	}
	if problems := checkRefusal(doc, "startPlayback", 0, "made-up-reason", ""); len(problems) == 0 {
		t.Error("an unpublished reason with no status passed, want drift")
	}
	if got := knownReason(doc, "not-ready"); got != "not-ready" {
		t.Errorf("knownReason kept a published reason as %q", got)
	}
	if got := knownReason(doc, "server free text"); got != "reason-not-in-contract" {
		t.Errorf("knownReason admitted free text as %q, want placeholder", got)
	}
}

// TestDocsFollowTheContract proves generation is real: the generated
// page carries the served contract's words, and changing them changes
// the page.
func TestDocsFollowTheContract(t *testing.T) {
	document := fakeContract(t)
	parsed, err := livecontract.Parse(encoded(t, document))
	if err != nil {
		t.Fatal(err)
	}
	first := generateDocs(parsed)
	if !strings.Contains(first, "This device cannot play it.") {
		t.Error("the generated docs do not carry the contract's reason meaning")
	}
	if !strings.Contains(first, "startPlayback") || !strings.Contains(first, "device-cannot-play") {
		t.Error("the generated docs do not carry the operation's refusals")
	}
	document["x-reasons"].(map[string]any)["device-cannot-play"].(map[string]any)["meaning"] = "Changed words."
	parsed, err = livecontract.Parse(encoded(t, document))
	if err != nil {
		t.Fatal(err)
	}
	second := generateDocs(parsed)
	if first == second || !strings.Contains(second, "Changed words.") {
		t.Error("changing the contract did not change the generated docs")
	}
}

// TestCommittedDocsMatchTheJoinedContract regenerates the reference from
// the server's own joined contract document and fails when the committed
// page differs. Regenerate with
// `go run ./tools/conformance docs -target URL`.
func TestCommittedDocsMatchTheJoinedContract(t *testing.T) {
	server, err := servercontract.New(&servercontract.Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	result := httptest.NewRecorder()
	server.ServeHTTP(result, httptest.NewRequest(http.MethodGet, "/api/v1/contract", nil))
	if result.Code != http.StatusOK {
		t.Fatalf("the contract operation answered %d", result.Code)
	}
	joined, err := livecontract.Parse(result.Body.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	generated := generateDocs(joined)
	committed, err := os.ReadFile("../../docs/client-contract.md")
	if err != nil {
		t.Fatal(err)
	}
	if generated != string(committed) {
		t.Error("docs/client-contract.md differs from what generation produces from the live contract: regenerate it with `go run ./tools/conformance docs -target URL`")
	}
}
