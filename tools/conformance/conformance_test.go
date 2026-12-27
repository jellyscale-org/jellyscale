package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	for _, id := range usedOperationIDs {
		// The published path template, built the way the client builds
		// its calls (version left as the placeholder).
		method, template, found := probeclient.OperationCall(id, "{version}")
		if !found {
			t.Fatalf("the client has no call for %s", id)
		}
		methods, _ := paths[template].(map[string]any)
		if methods == nil {
			methods = map[string]any{}
			paths[template] = methods
		}
		op := map[string]any{
			"operationId":    id,
			"x-who-may-call": "signed-in-device",
			"x-refusals":     []string{"not-ready", "not-signed-in", "device-cannot-play"},
		}
		if id == "startPlayback" {
			op["requestBody"] = map[string]any{
				"content": map[string]any{
					"application/json": map[string]any{
						"schema": map[string]any{"$ref": "#/components/schemas/PlayRequest"},
					},
				},
			}
		}
		methods[strings.ToLower(method)] = op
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
				"properties": map[string]any{"delivery": map[string]any{}, "file": map[string]any{}, "video": map[string]any{}, "audio": map[string]any{}, "subtitles": map[string]any{}},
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
		"completeness": checkCompleteness(doc),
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
	dropDevices := func(document map[string]any) {
		paths := document["paths"].(map[string]any)
		delete(paths, "/api/{version}/devices")
	}
	for name, mutate := range map[string]func(map[string]any){"dropped operation": dropOperation, "moved path": moveOperation, "dropped devices": dropDevices} {
		t.Run(name, func(t *testing.T) {
			document := fakeContract(t)
			mutate(document)
			doc, err := serve(t, document)
			if err != nil {
				t.Fatalf("reading the changed contract: %v", err)
			}
			problems := append(checkOperations(doc, "v1"), checkCompleteness(doc)...)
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
		if problems := append(checkOperations(doc, "v1"), checkCompleteness(doc)...); len(problems) > 0 {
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
		t.Errorf("docs/client-contract.md differs from what generation produces from the live contract: regenerate it with `go run ./tools/conformance docs -target URL` (generated %d bytes, committed %d; first difference: %s)",
			len(generated), len(committed), firstDifference(generated, string(committed)))
	}
}

// firstDifference describes where two generated documents first part,
// for a failure a reader can act on without regenerating by hand.
func firstDifference(generated, committed string) string {
	gl, cl := strings.Split(generated, "\n"), strings.Split(committed, "\n")
	for index := range gl {
		if index >= len(cl) {
			return fmt.Sprintf("generated line %d %q after the committed page ends", index+1, gl[index])
		}
		if gl[index] != cl[index] {
			return fmt.Sprintf("line %d: generated %q, committed %q", index+1, gl[index], cl[index])
		}
	}
	if len(cl) > len(gl) {
		return fmt.Sprintf("committed line %d %q after the generated page ends", len(gl)+1, cl[len(gl)])
	}
	return "only the final newline differs"
}

// TestMalformedContractStillReports guards the nil-document path: a
// target whose contract cannot be read, plus refusals recorded during
// the flows, must produce named contract failures and a written report
// — never a panic on the way to reporting.
func TestMalformedContractStillReports(t *testing.T) {
	if problems := checkRefusal(nil, "me", 401, "not-signed-in", "sign-in"); problems != nil {
		t.Errorf("a refusal against no contract gave problems %v, want none (the unreadable contract is its own failure)", problems)
	}
	run := newSuite(runOptions{Target: "http://localhost:1"})
	run.recorder.admit("not-signed-in")
	run.noteRefusal("me", 401, "not-signed-in", "sign-in")
	if len(run.refusali) != 0 {
		t.Errorf("drift problems against no contract: %v", run.refusali)
	}
	rows := run.contractChecks(fmt.Errorf("contract malformed"))
	for _, row := range rows {
		if row.Result != "fail" {
			t.Errorf("check %s is %s with no contract read, want fail", row.ID, row.Result)
		}
	}
	if !strings.Contains(rows[0].Detail, "could not be read") {
		t.Errorf("first check detail %q does not name the unreadable contract", rows[0].Detail)
	}

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/api":
			_, _ = writer.Write([]byte(`{"service":"jellyscale","versions":[{"version":"v1"}]}`))
		case "/api/v1/contract":
			_, _ = writer.Write([]byte("not json"))
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	doc, version, err := fetchContract(context.Background(), probeclient.NewClient(server.URL))
	if err == nil || doc != nil {
		t.Fatalf("a malformed contract gave doc=%v err=%v, want nil doc and an error", doc, err)
	}
	if version != "v1" {
		t.Errorf("version %q, want the identity's v1 kept for the report", version)
	}
}

// TestEchoedTokenNeverReachesTheReport serves a refusal whose reason (and
// action) echo a credential. The checks and the report must say only
// that the reason is unpublished and its length — never the text.
func TestEchoedTokenNeverReachesTheReport(t *testing.T) {
	doc, err := livecontract.Parse(encoded(t, fakeContract(t)))
	if err != nil {
		t.Fatal(err)
	}
	secret := "echoed-token-value-12345"
	problems := checkRefusal(doc, "me", 401, secret, secret)
	joined := strings.Join(problems, "; ")
	if strings.Contains(joined, secret) {
		t.Fatalf("the echoed credential reached a check problem: %s", joined)
	}
	if !strings.Contains(joined, "does not publish") || !strings.Contains(joined, fmt.Sprintf("length %d", len(secret))) {
		t.Errorf("the unpublished-reason problem %q names neither the fact nor the length", joined)
	}
	run := newSuite(runOptions{Target: "http://localhost:1"})
	run.doc = doc
	run.recorder.admit(secret)
	for _, row := range run.contractChecks(nil) {
		if strings.Contains(row.Detail, secret) {
			t.Errorf("check %s detail carries the echoed credential: %s", row.ID, row.Detail)
		}
	}
	if got := knownReason(doc, secret); got != "reason-not-in-contract" {
		t.Errorf("knownReason admitted echoed text as %q", got)
	}
}

// TestChangedActionIsDrift: a refusal sent with an action other than the
// one the live contract publishes for its reason is drift, named by the
// published action only.
func TestChangedActionIsDrift(t *testing.T) {
	doc, err := livecontract.Parse(encoded(t, fakeContract(t)))
	if err != nil {
		t.Fatal(err)
	}
	problems := checkRefusal(doc, "startPlayback", 409, "not-ready", "sign-in")
	joined := strings.Join(problems, "; ")
	if len(problems) == 0 || !strings.Contains(joined, "different action") || !strings.Contains(joined, "retry") {
		t.Errorf("a changed action gave %q, want drift naming the published action", joined)
	}
}

// TestResumeWithOneDeviceFails: both token files signing in as the same
// device must fail the resume flow before any player runs — one device
// resuming into itself proves nothing about cross-device resume.
func TestResumeWithOneDeviceFails(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case request.URL.Path == "/api/v1/me":
			_, _ = writer.Write([]byte(`{"id":"person-1"}`))
		case request.URL.Path == "/api/v1/devices":
			_, _ = writer.Write([]byte(`{"devices":[{"id":"dev-1","current":true}]}`))
		case request.URL.Path == "/api/v1/playbacks" && request.Method == http.MethodPost:
			writer.WriteHeader(http.StatusCreated)
			_, _ = writer.Write([]byte(`{"id":"pb-1","link":"/api/stream/x","delivery":"file","startMs":0,"lengthMs":30000,"reportEveryMs":5000}`))
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	tokenBPath := filepath.Join(t.TempDir(), "tv-b.token")
	if err := os.WriteFile(tokenBPath, []byte("token-b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := livecontract.Parse(encoded(t, fakeContract(t)))
	if err != nil {
		t.Fatal(err)
	}
	run := newSuite(runOptions{Target: server.URL, TokenFileB: tokenBPath, SignInWait: time.Minute})
	run.doc = doc
	flow := run.flowResume(context.Background(), "token-a", "title-1", probeclient.Playback{LengthMs: 30000})
	if flow.Result != "fail" || !strings.Contains(flow.Detail, "same device") {
		t.Errorf("resume with one device gave %+v, want fail naming the same device", flow)
	}
}

// TestSkippedFlowsSaySo: a flow the run never attempted is written
// exercised=false with result not-exercised — and still fails the run.
func TestSkippedFlowsSaySo(t *testing.T) {
	run := newSuite(runOptions{Target: "http://localhost:1"})
	if _, _, flow := run.flowBrowse(context.Background(), ""); flow.Exercised || flow.Result != "not-exercised" {
		t.Errorf("browse with no credential gave %+v, want not-exercised", flow)
	}
	resume := run.flowResume(context.Background(), "token-a", "title-1", probeclient.Playback{LengthMs: 30000})
	if resume.Exercised || resume.Result != "not-exercised" {
		t.Errorf("resume without --token-file-b gave %+v, want not-exercised", resume)
	}
	rep := &report{Flows: []flowResult{resume}}
	if problems := rep.failedProblems(); len(problems) != 1 {
		t.Errorf("a not-exercised flow gave problems %v, want the run to fail by name", problems)
	}
}

// TestTargetUserinfoNeverPrinted: a credential in the --target URL is
// stripped from everything the suite prints or writes.
func TestTargetUserinfoNeverPrinted(t *testing.T) {
	const secret = "s3cr3t-value"
	target := "http://operator:" + secret + "@localhost:8420"
	if got := stripUserinfo(target); strings.Contains(got, secret) || strings.Contains(got, "operator") {
		t.Errorf("stripUserinfo gave %q, want no userinfo", got)
	}
	rep := newReport(target)
	encoded, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), secret) || strings.Contains(rep.markdown(), secret) {
		t.Error("the target's credential reached the report")
	}
}

// TestMeaningDriftFailsByName: a reason whose meaning was emptied (or
// duplicated onto another reason) fails the completeness check naming
// it — drift the reader's own validation cannot see.
func TestMeaningDriftFailsByName(t *testing.T) {
	document := fakeContract(t)
	document["x-reasons"].(map[string]any)["not-ready"].(map[string]any)["meaning"] = ""
	doc, err := livecontract.Parse(encoded(t, document))
	if err != nil {
		t.Fatal(err)
	}
	if problems := checkCompleteness(doc); !contains(problems, "not-ready") || !contains(problems, "no meaning") {
		t.Errorf("an emptied meaning gave %v, want a named failure", problems)
	}

	document = fakeContract(t)
	document["x-reasons"].(map[string]any)["not-signed-in"].(map[string]any)["meaning"] = "Not ready yet."
	doc, err = livecontract.Parse(encoded(t, document))
	if err != nil {
		t.Fatal(err)
	}
	if problems := checkCompleteness(doc); !contains(problems, "same meaning") {
		t.Errorf("a duplicated meaning gave %v, want a named failure", problems)
	}
}

// TestDeviceTypeDriftFailsByName: a device schema whose field type
// changed under the suite fails the request-shape check naming the
// field, where a presence-only check would still pass.
func TestDeviceTypeDriftFailsByName(t *testing.T) {
	document := fakeContract(t)
	schemas := document["components"].(map[string]any)["schemas"].(map[string]any)
	device := schemas["DeviceStatement"].(map[string]any)
	device["properties"].(map[string]any)["delivery"] = map[string]any{"type": "string"}
	doc, err := livecontract.Parse(encoded(t, document))
	if err != nil {
		t.Fatal(err)
	}
	problems := checkRequestShape(doc)
	if !contains(problems, "delivery") || !contains(problems, "string") {
		t.Errorf("a changed device field type gave %v, want drift naming delivery", problems)
	}
}

// TestNoConsistencyCheckRow: the old contract-consistency row is gone —
// it duplicated the shared reader's own validation and could never fail
// on a document the reader had accepted. Inconsistency is refused at
// read time instead (see livecontract's tests), and the run attempts
// below show a malformed contract failing by name, not passing quietly.
func TestNoConsistencyCheckRow(t *testing.T) {
	doc, err := livecontract.Parse(encoded(t, fakeContract(t)))
	if err != nil {
		t.Fatal(err)
	}
	run := newSuite(runOptions{Target: "http://localhost:1"})
	run.doc = doc
	for _, row := range run.contractChecks(nil) {
		if row.ID == "contract-consistency" {
			t.Error("the dropped contract-consistency check is still reported")
		}
	}
}

// TestRunwideDeadlineStillReports: with the whole run's deadline already
// spent, every flow fails fast and the report is still written.
func TestRunwideDeadlineStillReports(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch request.URL.Path {
		case "/api":
			_, _ = writer.Write([]byte(`{"service":"jellyscale","versions":[{"version":"v1"}]}`))
		case "/api/v1/contract":
			_, _ = writer.Write(encoded(t, fakeContract(t)))
		default:
			writer.WriteHeader(http.StatusServiceUnavailable)
			_, _ = writer.Write([]byte(`{"reason":"unavailable","action":"retry"}`))
		}
	}))
	defer server.Close()

	out := t.TempDir()
	err := runSuite(context.Background(), runOptions{
		Target: server.URL, TokenFile: filepath.Join(t.TempDir(), "tv.token"),
		Out: out, Timeout: time.Minute, SignInWait: time.Minute, RunTimeout: time.Millisecond,
	})
	if err == nil {
		t.Fatal("a run past its deadline succeeded")
	}
	if _, err := os.Stat(filepath.Join(out, "report.json")); err != nil {
		t.Errorf("no report was written under the deadline: %v", err)
	}
}

func contains(problems []string, text string) bool {
	for _, problem := range problems {
		if strings.Contains(problem, text) {
			return true
		}
	}
	return false
}

// TestResumeFailsWhenDevicesCannotBeListed: when the current-device
// lookup fails, the guard fails the flow rather than skipping the check
// and resuming a credential into itself unproven.
func TestResumeFailsWhenDevicesCannotBeListed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		switch {
		case request.URL.Path == "/api/v1/me":
			_, _ = writer.Write([]byte(`{"id":"person-1"}`))
		case request.URL.Path == "/api/v1/devices":
			writer.WriteHeader(http.StatusInternalServerError)
			_, _ = writer.Write([]byte(`{"reason":"failed","action":"retry"}`))
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	tokenBPath := filepath.Join(t.TempDir(), "tv-b.token")
	if err := os.WriteFile(tokenBPath, []byte("token-b\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := livecontract.Parse(encoded(t, fakeContract(t)))
	if err != nil {
		t.Fatal(err)
	}
	run := newSuite(runOptions{Target: server.URL, TokenFileB: tokenBPath, SignInWait: time.Minute})
	run.doc = doc
	flow := run.flowResume(context.Background(), "token-a", "title-1", probeclient.Playback{LengthMs: 30000})
	if flow.Result != "fail" || !strings.Contains(flow.Detail, "could not confirm") {
		t.Errorf("resume with an unlistable device gave %+v, want fail naming the unconfirmed guard", flow)
	}
}
