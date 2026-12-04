//go:build integration

package main_test

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// A configuration file that is a directory is named by its errno, not by the
// library's prose about reading it.
func TestConfigurationDirectoryIsNamedInFixedWords(t *testing.T) {
	db := servertest.NewDatabase(t)
	directory := filepath.Join(t.TempDir(), "a-directory")
	if err := os.Mkdir(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	process := servertest.Start(t, servertest.Env(db.Password), "api", "--config", directory)
	if code := process.ExitCode(t); code == 0 {
		t.Errorf("the server started with a directory as its configuration")
	}
	out := process.Out().String()
	if !strings.Contains(out, "Not started: cannot read "+directory+": EISDIR.") {
		t.Errorf("the directory was not named by its errno:\n%s", out)
	}
	if strings.Contains(out, "is a directory") {
		t.Errorf("library error text was printed:\n%s", out)
	}
}

// A refused connection is named by the address, and neither the tracer nor
// the refusal writes a library error into the output.
func TestRefusedConnectionPrintsNoLibraryText(t *testing.T) {
	db := servertest.NewDatabase(t)
	port := servertest.ClosedPort(t)
	lines := servertest.WithLine(servertest.Settings(t, db, "127.0.0.1:0"), 2, fmt.Sprintf("database.port = %d", port))
	process := servertest.Start(t, servertest.Env(db.Password), "api", "--config", servertest.ConfigFile(t, lines))
	if code := process.ExitCode(t); code == 0 {
		t.Errorf("the server started with no Postgres at the configured port")
	}
	out := process.Out().String()
	want := fmt.Sprintf("Not started: cannot reach Postgres at 127.0.0.1:%d: the host refused the connection. Check database.host, database.port and that Postgres is running.", port)
	if !strings.Contains(out, want) {
		t.Errorf("the refusal does not name the address and cause:\n%s", out)
	}
	for _, forbidden := range []string{"dial tcp", "connection refused", "connect: ", "failed to connect"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("library text %q was printed:\n%s", forbidden, out)
		}
	}
}

// A Postgres that accepts a connection and never answers is bounded: the start
// ends with the fixed address message, not a hang and not library text.
func TestSilentPostgresStopsTheStart(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); _ = listener.Close() })
	go func() {
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				<-done
				_ = connection.Close()
			}()
		}
	}()
	address := listener.Addr().(*net.TCPAddr)
	db := servertest.NewDatabase(t)
	lines := servertest.Settings(t, db, "127.0.0.1:0")
	lines = servertest.WithLine(lines, 1, "database.host = "+address.IP.String())
	lines = servertest.WithLine(lines, 2, fmt.Sprintf("database.port = %d", address.Port))
	process := servertest.Start(t, servertest.Env(db.Password), "api", "--config", servertest.ConfigFile(t, lines))
	if code := process.ExitCode(t); code == 0 {
		t.Errorf("the server started on a Postgres that never answered")
	}
	out := process.Out().String()
	want := fmt.Sprintf("Not started: cannot reach Postgres at %s:%d: it did not answer within 5 seconds. Check database.host, database.port, firewalls and that Postgres is running.", address.IP, address.Port)
	if !strings.Contains(out, want) {
		t.Errorf("the refusal does not name the address and timeout:\n%s", out)
	}
	for _, forbidden := range []string{"i/o timeout", "context deadline", "test set-up stop:", "dial tcp"} {
		if strings.Contains(out, forbidden) {
			t.Errorf("library text %q was printed:\n%s", forbidden, out)
		}
	}
}
