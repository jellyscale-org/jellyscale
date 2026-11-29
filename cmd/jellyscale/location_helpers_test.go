package main_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// commandBound is ten times the 10 seconds a store may take to answer a
// location check, so a check ends only when the command hangs.
const commandBound = 100 * time.Second

// listAnswer is a store's answer to a one-key list with no key under it: the
// bucket is there, and empty.
const listAnswer = `<?xml version="1.0" encoding="UTF-8"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>films</Name><Prefix></Prefix><KeyCount>0</KeyCount><MaxKeys>1</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`

// runJellyscale runs the command with args in env, and returns its exit status
// and everything it printed.
func runJellyscale(t *testing.T, env []string, args ...string) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), commandBound)
	defer cancel()
	command := exec.CommandContext(ctx, "go", append([]string{"run", "jellyscale/cmd/jellyscale"}, args...)...)
	command.Env = env
	out, err := command.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("jellyscale %s did not end within %v; its output:\n%s", strings.Join(args, " "), commandBound, out)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), string(out)
	}
	if err != nil {
		t.Fatalf("run jellyscale %s: %v", strings.Join(args, " "), err)
	}
	return 0, string(out)
}

// locationEnv is the environment a location check runs in: the test's own
// variables less those that would change what the command reads, plus the
// deployment's database password, which a check never sends anywhere.
func locationEnv(extra ...string) []string {
	var env []string
	for _, entry := range os.Environ() {
		if strings.HasPrefix(entry, "JELLYSCALE_") || strings.HasPrefix(entry, "PG") || strings.HasPrefix(entry, "AWS_") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, "JELLYSCALE_DATABASE_PASSWORD=checkonly")
	return append(env, extra...)
}

// baseLines are the listen and database keys every role's shape checks need.
// A location check reaches no database, so the values only have to be well formed.
func baseLines() []string {
	return []string{
		"listen = 127.0.0.1:0",
		"database.host = 127.0.0.1",
		"database.port = 5432",
		"database.name = jellyscale",
		"database.user = jellyscale",
		"database.tls = disable",
	}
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

func (log *requestLog) text() string {
	log.mu.Lock()
	defer log.mu.Unlock()
	return strings.Join(log.entries, "\n")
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
