package browsertest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// control is the channel a scenario asks for steps over. The requests arrive on
// the server's goroutines and are run on the test's, one at a time.
type control struct {
	address string
	calls   chan call
}

type call struct {
	step  string
	args  json.RawMessage
	reply chan reply
}

type reply struct {
	status int
	body   []byte
}

func startControl(t *testing.T) *control {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	channel := &control{address: "http://" + listener.Addr().String(), calls: make(chan call)}
	server := &http.Server{Handler: channel}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return channel
}

// ServeHTTP implements http.Handler: a step is POST /<name> with its arguments as the body.
func (channel *control) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	args, err := io.ReadAll(request.Body)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadRequest)
		return
	}
	answer := make(chan reply, 1)
	select {
	case channel.calls <- call{step: strings.TrimPrefix(request.URL.Path, "/"), args: args, reply: answer}:
	case <-request.Context().Done():
		return
	}
	result := <-answer
	writer.WriteHeader(result.status)
	_, _ = writer.Write(result.body)
}

// serve answers the scenario's steps until its process ends.
func (channel *control) serve(t *testing.T, steps map[string]Step, ended <-chan struct{}) {
	t.Helper()
	for {
		select {
		case <-ended:
			return
		case asked := <-channel.calls:
			asked.reply <- run(t, steps, asked)
		}
	}
}

func run(t *testing.T, steps map[string]Step, asked call) reply {
	step, known := steps[asked.step]
	if !known {
		return reply{status: http.StatusNotFound, body: []byte(fmt.Sprintf("the test has no step %q", asked.step))}
	}
	result := step(t, asked.args)
	if result == nil {
		return reply{status: http.StatusOK}
	}
	body, err := json.Marshal(result)
	if err != nil {
		return reply{status: http.StatusInternalServerError, body: []byte(err.Error())}
	}
	return reply{status: http.StatusOK, body: body}
}

// repositoryRoot is the directory holding go.mod, above the package under test.
func repositoryRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal(errors.New("no go.mod above the test's directory"))
		}
		dir = parent
	}
}
