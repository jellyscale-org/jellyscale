//go:build integration

package main_test

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// fixedFileAndListenReasons are the words the design allows for a file or listen error that
// is not an errno name.
var fixedFileAndListenReasons = []string{
	"it does not exist",
	"permission is denied",
	"the address is in use",
	"the address is not available on this machine",
	"the host name could not be resolved",
}

// A listen host that does not resolve is named by one of the design's words, and a file error
// whose errno the design does not spell out is named by that errno's own name.
func TestStartUpNamesListenAndFileErrorsInTheFixedWords(t *testing.T) {
	db := servertest.NewDatabase(t)

	t.Run("a listen host that does not resolve is named by a fixed reason", func(t *testing.T) {
		const host = "jellyscale-nowhere.invalid:0"
		lines := servertest.WithLine(servertest.Settings(t, db, "127.0.0.1:0"), 0, "listen = "+host)
		process := servertest.Start(t, servertest.Env(db.Password), "api", "--config", servertest.ConfigFile(t, lines))
		if code := process.ExitCode(t); code == 0 {
			t.Errorf("the server started on a listen host that does not resolve")
		}
		out := process.Out().String()
		reason, found := refusalReason(out, "Not started: cannot listen on "+host+": ")
		if !found {
			t.Fatalf("no refusal names the listen address:\n%s", out)
		}
		if reason != "the host name could not be resolved" || !slices.Contains(fixedFileAndListenReasons, reason) {
			t.Errorf("the listen reason is %q; want %q", reason, "the host name could not be resolved")
		}
	})

	t.Run("a file error with an errno the design does not spell out is named by the errno", func(t *testing.T) {
		socket := unixSocket(t)
		process := servertest.Start(t, servertest.Env(db.Password), "api", "--config", socket)
		if code := process.ExitCode(t); code == 0 {
			t.Errorf("the server started with a socket as its configuration")
		}
		if out := process.Out().String(); !strings.Contains(out, "Not started: cannot read "+socket+": ENXIO.") {
			t.Errorf("the configuration error does not name ENXIO:\n%s", out)
		}
	})
}

// A refusal to connect that the design words with a cause ends in one full stop: the refusal
// is the cause, the step and the advice, and the advice's own full stop is the last one.
// The role may hold no connection, so Postgres
// refuses its login with SQLSTATE 53300.
func TestConnectRefusalEndsInOneFullStop(t *testing.T) {
	db := servertest.NewDatabase(t)
	servertest.RunSQL(t, "postgres", "ALTER ROLE "+servertest.Quote(db.User)+" CONNECTION LIMIT 0")
	process := servertest.Start(t, servertest.Env(db.Password), "api", "--config", servertest.ConfigFile(t, servertest.Settings(t, db, "127.0.0.1:0")))
	if code := process.ExitCode(t); code == 0 {
		t.Errorf("the server started with its login refused")
	}
	const want = "Not started: Postgres has no free connections while connecting to Postgres. Free connections, or raise max_connections."
	if out := process.Out().String(); !strings.Contains(out, want+"\n") {
		t.Errorf("the refusal is not %q:\n%s", want, out)
	}
}

// refusalReason returns the reason at the end of the first line of out that starts with
// prefix, without its full stop.
func refusalReason(out, prefix string) (string, bool) {
	for _, line := range strings.Split(out, "\n") {
		if reason, ok := strings.CutPrefix(line, prefix); ok {
			return strings.TrimSuffix(reason, "."), true
		}
	}
	return "", false
}

// unixSocket listens on a socket file and returns its path. Opening a socket for reading
// fails with ENXIO, so the server's configuration reader cannot read it. The directory is
// short, because a socket path holds at most 108 bytes.
func unixSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "start")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	path := filepath.Join(dir, "c")
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return path
}
