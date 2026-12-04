package contract

import (
	"bytes"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"testing"

	"jellyscale/internal/safelog"
)

// lockedBuffer collects output that a goroutine may write while the check reads it.
type lockedBuffer struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (buffer *lockedBuffer) Write(data []byte) (int, error) {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.text.Write(data)
}

func (buffer *lockedBuffer) String() string {
	buffer.mu.Lock()
	defer buffer.mu.Unlock()
	return buffer.text.String()
}

// readyServer is the real server, joined from the published fragments and ready to answer.
func readyServer(t *testing.T) *Server {
	t.Helper()
	server, err := New(&Dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()
	return server
}

// probeServer is the real server with one operation of the check's own, at path. The
// check registers the handler after this call, because New refuses a handler that has
// no operation.
func probeServer(t *testing.T, operationID, path string) *Server {
	t.Helper()
	server := readyServer(t)
	server.routes = append(server.routes, route{
		path:      path,
		method:    http.MethodGet,
		operation: operation{OperationID: operationID, WhoMayCall: "anyone-with-address"},
	})
	t.Cleanup(func() { delete(handlers, operationID) })
	return server
}

// captureLog sends the default logger's lines to out until the check ends.
func captureLog(t *testing.T, out io.Writer) {
	t.Helper()
	previous := slog.Default()
	slog.SetDefault(slog.New(safelog.Handler(out, false)))
	t.Cleanup(func() { slog.SetDefault(previous) })
}
