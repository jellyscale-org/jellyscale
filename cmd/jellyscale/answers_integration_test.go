//go:build integration

package main_test

import (
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// The answers an app gets from a running server, with no sign-in.

// An app that reaches the server learns, with no sign-in, what it is talking to.
func TestAnAppLearnsTheServiceAndItsVersionsWithoutSigningIn(t *testing.T) {
	_, base := servertest.StartServing(t, servertest.NewDatabase(t))
	res := servertest.Get(t, base, "/api")
	if res.Status != http.StatusOK {
		t.Fatalf("GET /api: status %d, want 200: %s", res.Status, res.Body)
	}
	doc := res.Document(t)
	if doc["service"] != "jellyscale" {
		t.Errorf("service is %v, want jellyscale", doc["service"])
	}
	operations, listed := operationsOf(doc, "v1")
	if !listed {
		t.Errorf("versions are %v, want v1 among them", doc["versions"])
	}
	if !slices.Contains(operations, "identity") || !slices.Contains(operations, "contract") {
		t.Errorf("v1 lists operations %v, want identity and contract", operations)
	}
}

// operationsOf returns the operations identity lists for version, and whether it
// lists the version at all.
func operationsOf(doc map[string]any, version string) ([]string, bool) {
	versions, _ := doc["versions"].([]any)
	for _, entry := range versions {
		served, _ := entry.(map[string]any)
		if served["version"] != version {
			continue
		}
		items, _ := served["operations"].([]any)
		var operations []string
		for _, item := range items {
			name, _ := item.(string)
			operations = append(operations, name)
		}
		return operations, true
	}
	return nil, false
}

// contract is the part of the published contract these checks read: what each
// operation declares of itself, and the lists of reasons and actions.
type contract struct {
	Paths   map[string]map[string]json.RawMessage `json:"paths"`
	Reasons map[string]json.RawMessage            `json:"x-reasons"`
	Actions map[string]json.RawMessage            `json:"x-actions"`
}

// httpMethods are the keys of a path item that name an operation.
var httpMethods = []string{"get", "put", "post", "delete", "patch", "options", "head", "trace"}

// openToAll is the access the contract gives an operation anyone with the address may call.
const openToAll = "anyone-with-address"

// declaration is what an operation says of who may call it. Its wording is for the
// reviewers of the contract; the checks read only the access it names.
type declaration struct {
	WhoMayCall string                     `json:"x-who-may-call"`
	ServedBy   string                     `json:"x-served-by"`
	Responses  map[string]json.RawMessage `json:"responses"`
}

// operation is one method on one path of the contract.
type operation struct {
	method, path string
	declaration
}

// operations lists each operation the contract declares, in a stable order.
func (c contract) operations(t *testing.T) []operation {
	t.Helper()
	var ops []operation
	for path, item := range c.Paths {
		for _, method := range httpMethods {
			raw, ok := item[method]
			if !ok {
				continue
			}
			var said declaration
			if err := json.Unmarshal(raw, &said); err != nil {
				t.Fatalf("operation %s %s: %v", method, path, err)
			}
			ops = append(ops, operation{method: method, path: path, declaration: said})
		}
	}
	sort.Slice(ops, func(i, j int) bool {
		return ops[i].path+ops[i].method < ops[j].path+ops[j].method
	})
	return ops
}

// loadContract reads the contract the server publishes for version v1.
func loadContract(t *testing.T, base string) contract {
	t.Helper()
	res := servertest.Get(t, base, "/api/v1/contract")
	if res.Status != http.StatusOK {
		t.Fatalf("GET /api/v1/contract: status %d, want 200: %s", res.Status, res.Body)
	}
	var published contract
	if err := json.Unmarshal(res.Body, &published); err != nil {
		t.Fatalf("GET /api/v1/contract is not a contract: %v", err)
	}
	return published
}

// checkDeclared asks for op with no sign-in and nothing else. One that is not open to
// anyone is refused as not signed in. An open one is not refused for the lack of a
// sign-in, and answers with a status the contract declares for it; identity and the
// contract succeed.
func checkDeclared(t *testing.T, base string, op operation) {
	t.Helper()
	name := op.method + " " + op.path
	if op.WhoMayCall == "" {
		t.Errorf("%s says nothing of who may call it", name)
		return
	}
	target := base + strings.ReplaceAll(op.path, "{version}", "v1")
	res := servertest.Send(t, strings.ToUpper(op.method), target, nil)
	// The api role offers none of another role's operations.
	if op.ServedBy != "" {
		// A HEAD answer has no body to name its reason.
		headOnly := strings.ToUpper(op.method) == http.MethodHead
		if res.Status != http.StatusNotFound || !headOnly && res.Document(t)["reason"] != "not-offered" {
			t.Errorf("%s is served by %s, but api answered %d: %s, want not-offered", name, op.ServedBy, res.Status, res.Body)
		}
		return
	}
	if op.WhoMayCall != openToAll {
		if res.Status != http.StatusUnauthorized {
			t.Errorf("%s declares %q but answered %d without a sign-in, want 401", name, op.WhoMayCall, res.Status)
		}
		return
	}
	// A refusal of where a browser's request came from asks for no sign-in.
	refusedOrigin := res.Status == http.StatusForbidden && res.Document(t)["reason"] == "wrong-origin"
	if res.Status == http.StatusUnauthorized || (res.Status == http.StatusForbidden && !refusedOrigin) {
		t.Errorf("%s declares %q but answered %d without a sign-in", name, op.WhoMayCall, res.Status)
	}
	if _, declared := op.Responses[strconv.Itoa(res.Status)]; !declared {
		t.Errorf("%s answered %d, which the contract does not declare for it", name, res.Status)
	}
	alwaysSucceeds := op.path == "/api" || op.path == "/api/{version}/contract"
	if alwaysSucceeds && res.Status/100 != 2 {
		t.Errorf("%s answered %d, want a success", name, res.Status)
	}
}

// Operations the contract declares answer as it declares them, and the paths and
// methods it doesn't declare are never served.
func TestOperationsAnswerAsTheContractDeclaresThem(t *testing.T) {
	_, base := servertest.StartServing(t, servertest.NewDatabase(t))
	published := loadContract(t, base)
	t.Run("the contract declares identity and the contract", func(t *testing.T) {
		for _, path := range []string{"/api", "/api/{version}/contract"} {
			if _, declared := published.Paths[path]["get"]; !declared {
				t.Errorf("the contract declares no get %s", path)
			}
		}
	})
	t.Run("each declared operation answers without a sign-in as it declares", func(t *testing.T) {
		for _, op := range published.operations(t) {
			checkDeclared(t, base, op)
		}
	})
	t.Run("an operation or method the contract does not declare is never served", func(t *testing.T) {
		probes := []struct{ method, path string }{
			{"POST", "/api/v1/contract"},
			{"DELETE", "/api/v1/contract"},
			{"GET", "/api/v1/contract/extra"},
			{"GET", "/api/v1/unlisted"},
		}
		for _, probe := range probes {
			res := servertest.Send(t, probe.method, base+probe.path, nil)
			if res.Status/100 == 2 {
				t.Errorf("%s %s answered %d: the contract declares no such operation", probe.method, probe.path, res.Status)
			}
		}
	})
}

// refusalProbe is a request a server answers with a refusal, and the answer it must give.
type refusalProbe struct {
	name, method, path string
	status             int
	reason, action     string
}

// Each refusal is jellyscale's own answer: its status says it failed, its body names
// a reason and an action from the published lists, and it is never a success.
func TestEveryRefusalCarriesAReasonAndANextActionFromThePublishedLists(t *testing.T) {
	_, base := servertest.StartServing(t, servertest.NewDatabase(t))
	published := loadContract(t, base)
	probes := []refusalProbe{
		{"an address outside /api", "GET", "/nothing-here", http.StatusNotFound, "unknown-address", "check-address"},
		{"a method the contract does not offer", "POST", "/api", http.StatusNotFound, "not-offered", "ask-operator"},
		{"a version newer than any served", "GET", "/api/v9/contract", http.StatusNotFound, "version-not-served", "ask-operator"},
		{"a version older than any served", "GET", "/api/v0/contract", http.StatusNotFound, "version-not-served", "update-app"},
		{"an operation the contract does not declare", "GET", "/api/v1/unlisted", http.StatusNotFound, "not-offered", "ask-operator"},
	}
	// No probe forces these two reasons, but the contract publishes them, and the
	// action they both name.
	for _, reason := range []string{"unavailable", "failed"} {
		if _, listed := published.Reasons[reason]; !listed {
			t.Errorf("reason %s is not in the published list", reason)
		}
	}
	if _, listed := published.Actions["retry"]; !listed {
		t.Errorf("action retry is not in the published list")
	}
	for _, probe := range probes {
		t.Run(probe.name, func(t *testing.T) {
			res := servertest.Send(t, probe.method, base+probe.path, nil)
			if res.Status != probe.status {
				t.Fatalf("status %d, want %d: %s", res.Status, probe.status, res.Body)
			}
			doc := res.Document(t)
			if doc["service"] != "jellyscale" || doc["reason"] != probe.reason || doc["action"] != probe.action {
				t.Errorf("answer %v, want service jellyscale, reason %s, action %s", doc, probe.reason, probe.action)
			}
			if _, listed := published.Reasons[probe.reason]; !listed {
				t.Errorf("reason %s is not in the published list", probe.reason)
			}
			if _, listed := published.Actions[probe.action]; !listed {
				t.Errorf("action %s is not in the published list", probe.action)
			}
		})
	}
}

// Capitals in path words and version names, and parameters a version doesn't
// declare, change no answer.
func TestCapitalsAndUndeclaredParametersChangeNoAnswer(t *testing.T) {
	_, base := servertest.StartServing(t, servertest.NewDatabase(t))
	t.Run("path words and version names ignore capitals", func(t *testing.T) {
		pairs := [][2]string{
			{"/api", "/API"},
			{"/api/v1/contract", "/Api/V1/CONTRACT"},
			{"/api/v9/contract", "/api/V9/Contract"},
		}
		for _, pair := range pairs {
			servertest.SameAnswer(t, pair[1], servertest.Get(t, base, pair[1]), servertest.Get(t, base, pair[0]))
		}
	})
	t.Run("parameters the version does not declare change no answer", func(t *testing.T) {
		servertest.SameAnswer(t, "/api?ignored=1", servertest.Get(t, base, "/api?ignored=1"), servertest.Get(t, base, "/api"))
		servertest.SameAnswer(t, "/api/v1/contract?ignored=1", servertest.Get(t, base, "/api/v1/contract?ignored=1"), servertest.Get(t, base, "/api/v1/contract"))
	})
}

// Identity and the contract are answered from the server's memory, so an app is
// answered while the database is gone.
func TestIdentityAndContractNeverWaitForTheDatabase(t *testing.T) {
	db := servertest.NewDatabase(t)
	_, base := servertest.StartServing(t, db)
	servertest.DropDatabase(t, db.Name) // Its connections end, and the database is gone.
	for _, path := range []string{"/api", "/api/v1/contract"} {
		res := servertest.Get(t, base, path)
		if res.Status != http.StatusOK {
			t.Errorf("GET %s with the database gone: status %d, want 200: %s", path, res.Status, res.Body)
		}
	}
}

// Request text never reaches a log line, so it can't start a line of its own either.
func TestRequestTextNeverReachesTheLog(t *testing.T) {
	p, base := servertest.StartServing(t, servertest.NewDatabase(t))
	marker := "requestprobe" + servertest.RandomHex(t, 6)
	probes := []string{
		"/" + marker,
		"/api?x=" + marker,
		"/api/v1/contract?x=" + marker,
		"/api/" + marker + "?" + marker + "=1",
		"/api%0Amsg=" + marker, // A line break inside the path.
	}
	for _, path := range probes {
		servertest.Send(t, http.MethodGet, base+path, map[string]string{"User-Agent": marker})
	}
	p.Terminate()
	p.ExitCode(t)
	if strings.Contains(p.Out().String(), marker) {
		t.Errorf("request text appears in the server's output:\n%s", p.Out().String())
	}
}
