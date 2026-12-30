package main_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// listAnswer is a store's answer to a one-key list with no key under it: the
// bucket is there, and empty.
const listAnswer = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>films</Name><Prefix></Prefix><KeyCount>0</KeyCount><MaxKeys>1</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`

// runCommand runs the command with args in env, and returns its exit status and
// everything it printed. servertest ends a command that hangs.
func runCommand(t *testing.T, env []string, args ...string) (int, string) {
	t.Helper()
	process := servertest.Start(t, env, args...)
	return process.ExitCode(t), process.Out().String()
}

// locationEnv is the environment a location check runs in: the test's own
// variables less those that name the server's settings, plus the deployment's
// database password, which a location check never sends anywhere.
func locationEnv(extra ...string) []string {
	return servertest.Env("checkonly", extra...)
}

// baseLines are the listen and database keys every role's shape checks need. A
// location check reaches no database, so the values only have to be well formed.
func baseLines() []string {
	return baseLinesWithIssuer("http://127.0.0.1:9")
}

// baseLinesWithIssuer is baseLines with identity.issuer set to issuer.
func baseLinesWithIssuer(issuer string) []string {
	return []string{
		"listen = 127.0.0.1:0",
		"database.host = 127.0.0.1",
		"database.port = 5432",
		"database.name = jellyscale",
		"database.user = jellyscale",
		"database.tls = disable",
		"publicAddress = http://127.0.0.1:9",
		"identity.issuer = " + issuer,
		"identity.clientId = jellyscale",
		"identity.operatorGroup = operators",
	}
}

// fakeIdentityProvider starts a loopback OIDC discovery server that answers
// /.well-known/openid-configuration with matching issuer and required endpoints.
func fakeIdentityProvider(t *testing.T) (issuer string, carried *requestLog) {
	t.Helper()
	carried = &requestLog{}
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		carried.add(request)
		if request.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(writer, request)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(map[string]any{
			"issuer":                 server.URL,
			"authorization_endpoint": server.URL + "/authorize",
			"token_endpoint":         server.URL + "/token",
			"jwks_uri":               server.URL + "/jwks",
		})
	}))
	t.Cleanup(server.Close)
	return server.URL, carried
}

// diskLines declares a disk location called name, at folder.
func diskLines(name, folder string) []string {
	return []string{"location." + name + ".kind = disk", "location." + name + ".path = " + folder}
}

// s3Lines declares an object-storage location called name, at endpoint.
func s3Lines(name, endpoint string) []string {
	return []string{
		"location." + name + ".kind = s3",
		"location." + name + ".endpoint = " + endpoint,
		"location." + name + ".bucket = films",
		"location." + name + ".region = garage",
	}
}

// requestLog keeps what each request to a fake store carried.
type requestLog struct {
	mu      sync.Mutex
	entries []string
	queries []url.Values // The query of each request, in order.
}

func (log *requestLog) add(request *http.Request) {
	log.mu.Lock()
	defer log.mu.Unlock()
	log.entries = append(log.entries, request.Method+" "+request.URL.RequestURI()+"\n"+headersText(request))
	log.queries = append(log.queries, request.URL.Query())
}

func (log *requestLog) text() string {
	log.mu.Lock()
	defer log.mu.Unlock()
	return strings.Join(log.entries, "\n")
}

// listQueries returns the query of each list request a store received.
func (log *requestLog) listQueries() []url.Values {
	log.mu.Lock()
	defer log.mu.Unlock()
	var lists []url.Values
	for _, query := range log.queries {
		if query.Get("list-type") == "2" {
			lists = append(lists, query)
		}
	}
	return lists
}

// fakeObjectStore starts an object store that answers every request, or holds
// each one until the check ends when silent. It logs each request with its headers.
func fakeObjectStore(t *testing.T, silent bool) (endpoint string, carried *requestLog) {
	t.Helper()
	carried = &requestLog{}
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		carried.add(request)
		if silent {
			select {
			case <-release:
			case <-request.Context().Done():
			}
			return
		}
		writer.Header().Set("Content-Type", "application/xml")
		io.WriteString(writer, listAnswer) //nolint:errcheck
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) }) // Runs before the server closes.
	return server.URL, carried
}

func headersText(request *http.Request) string {
	var lines []string
	for name, values := range request.Header {
		lines = append(lines, name+": "+strings.Join(values, ", "))
	}
	return strings.Join(lines, "\n")
}
