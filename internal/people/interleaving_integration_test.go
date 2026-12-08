//go:build integration

package people_test

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// Each check here holds one server's statement on its way to Postgres and does
// the other thing meanwhile, so that the two always meet.

// starting is how a replica is started: servertest.Serve, on an address of its
// own, or deploy.public.Serve, at the address the provider returns to.
type starting func(t *testing.T, env []string, cfg string) (*servertest.Process, string)

// serveThroughProxy starts an in-process replica whose database connections go
// through a proxy of its own, and returns its address and the proxy.
func (deploy *deployment) serveThroughProxy() (string, *testenv.DBProxy) {
	deploy.t.Helper()
	base, proxy, _ := deploy.serveInProcessThroughProxy(false)
	return base, proxy
}

func (deploy *deployment) serveInProcessThroughProxy(public bool) (string, *testenv.DBProxy, apiServer) {
	deploy.t.Helper()
	proxy := testenv.NewDBProxy(deploy.t, testenv.DatabaseURL(deploy.t))
	host, port, err := net.SplitHostPort(proxy.Addr())
	if err != nil {
		deploy.t.Fatal(err)
	}
	lines := servertest.WithSetting(deploy.t, deploy.lines, "database.host", host)
	lines = servertest.WithSetting(deploy.t, lines, "database.port", port)
	base, rep := deploy.serveInProcess(servertest.ConfigFile(deploy.t, lines), public)
	return base, proxy, rep
}

// startThroughProxy starts an OS-process replica through a database proxy.
func (deploy *deployment) startThroughProxy(serve starting) (string, *testenv.DBProxy, *servertest.Process) {
	deploy.t.Helper()
	proxy := testenv.NewDBProxy(deploy.t, testenv.DatabaseURL(deploy.t))
	host, port, err := net.SplitHostPort(proxy.Addr())
	if err != nil {
		deploy.t.Fatal(err)
	}
	lines := servertest.WithSetting(deploy.t, deploy.lines, "database.host", host)
	lines = servertest.WithSetting(deploy.t, lines, "database.port", port)
	process, base := serve(deploy.t, deploy.env, servertest.ConfigFile(deploy.t, lines))
	return base, proxy, process
}

// servePublicThroughProxy is serveThroughProxy at the address the provider returns to.
func (deploy *deployment) servePublicThroughProxy() (string, *testenv.DBProxy) {
	deploy.t.Helper()
	base, proxy, _ := deploy.serveInProcessThroughProxy(true)
	return base, proxy
}

// holdStatement keeps the first statement holding text from reaching Postgres
// until release, and what Postgres sends on its connection meanwhile from the
// server: as a frozen or cut-off process does, the server learns only at release
// that Postgres ended a transaction left idle. held is closed when the server
// has sent the statement.
func holdStatement(t *testing.T, proxy *testenv.DBProxy, text string) (held <-chan struct{}, release func()) {
	t.Helper()
	arrived, until := make(chan struct{}), make(chan struct{})
	release = sync.OnceFunc(func() { close(until) })
	t.Cleanup(release)
	proxy.OnStatement(
		func(sent []byte) bool { return bytes.Contains(sent, []byte(text)) },
		func() {
			close(arrived)
			<-until
		},
		func() { <-until })
	return arrived, release
}

func closed(channel <-chan struct{}) func() bool {
	return func() bool {
		select {
		case <-channel:
			return true
		default:
			return false
		}
	}
}

// awaitHeld returns as soon as the server sends the held statement: a held
// transaction has only a few seconds. A check may be a minute away.
func awaitHeld(t *testing.T, what string, held <-chan struct{}) {
	t.Helper()
	select {
	case <-held:
	case <-time.After(10 * time.Minute):
		t.Fatalf("%s did not happen within 10 minutes", what)
	}
}

// leaseTries is how often a replica has asked for the right to check sign-ins.
func leaseTries(proxy *testenv.DBProxy) int {
	tries := 0
	for _, statement := range proxy.Statements() {
		if strings.Contains(statement, "pg_try_advisory_lock(hashtextextended") {
			tries++
		}
	}
	return tries
}

// One replica at a time checks sign-ins: a second one, started while the first
// is in the middle of a renewal, sends the provider nothing.
func TestOnlyOneReplicaChecksSignInsAtATime(t *testing.T) {
	deploy := newDeployment(t)
	base, first := deploy.servePublicThroughProxy()
	signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	proxy := deploy.provider.Proxy()
	held, release := holdStatement(t, first, "failing_since = NULL")
	deploy.makeChecksDue()
	waitFor(t, "the first replica to be held at the end of its renewal", closed(held))

	_, second := deploy.serveThroughProxy()
	// Its second try shows that its first pass is over.
	waitFor(t, "the second replica's first pass", func() bool {
		return proxy.RefreshCount() > 1 || leaseTries(second) >= 2
	})
	if sent := proxy.RefreshCount(); sent != 1 {
		t.Fatalf("two replicas sent the provider %d renewals of one sign-in, want 1", sent)
	}
	release()
}

// The provider's verdict on an older sign-in is not applied once the person has
// signed in again: the newer sign-in is checked instead, and nothing ends.
func TestVerdictOnAnOlderSignInDoesNotEndANewerOne(t *testing.T) {
	deploy := newDeployment(t)
	base, replica := deploy.servePublicThroughProxy()
	subject := deploy.viewer("viewer-a")
	first, _ := signIn(t, base, deploy.provider.Person(subject))
	ph, code := codeFor(t, base, deploy, subject)
	// The app takes its code only after the next check, up to a minute away.
	servertest.RunSQL(t, deploy.db.Name, "update sign_in_codes set expires_at = now() + interval '10 minutes'")
	proxy := deploy.provider.Proxy()

	// Held before the verdict takes the account, while the new device is made.
	held, release := holdStatement(t, replica, "accounts WHERE id = $1 FOR UPDATE")
	proxy.AnswerNextToken(http.StatusBadRequest, `{"error":"access_denied"}`)
	deploy.makeChecksDue()
	awaitHeld(t, "the verdict to be about to apply", held)
	created := ph.exchange(code)
	if created.status != http.StatusCreated {
		t.Fatalf("the newer sign-in: status %d, want 201: %s", created.status, created.body)
	}
	second := stringField(t, created.object(t), "credential")
	release()

	waitFor(t, "the verdict to be dealt with", func() bool {
		return proxy.RefreshCount() >= 2 || deploy.grants() == 0
	})
	assertSignedIn(t, base, "after a verdict on the older sign-in", first, second)
}

// An account signed out while one of its devices is being made does not keep
// that device: the operator's command waits for it and ends it too.
func TestSignOutDuringADeviceBeingMadeEndsThatDevice(t *testing.T) {
	deploy := newDeployment(t)
	base, replica := deploy.servePublicThroughProxy()
	subject := deploy.viewer("viewer-a")
	ph, code := codeFor(t, base, deploy, subject)
	account := deploy.accountOf(subject)["id"]

	held, release := holdStatement(t, replica, "INSERT INTO devices")
	body, err := json.Marshal(map[string]string{"code": code, "verifier": ph.verifier})
	if err != nil {
		t.Fatal(err)
	}
	type answered struct {
		status     int
		credential string
	}
	device := make(chan answered, 1)
	go func() {
		response, err := appClient.Post(base+"/api/v1/devices", "application/json", bytes.NewReader(body))
		if err != nil {
			device <- answered{}
			return
		}
		defer response.Body.Close()
		var made struct {
			Credential string `json:"credential"`
		}
		_ = json.NewDecoder(response.Body).Decode(&made)
		device <- answered{status: response.StatusCode, credential: made.Credential}
	}()
	servertest.WaitUntil(t, "the device to be about to be stored", closed(held))
	// The command signs in to the database as a user of its own, with the
	// server's rights, which tells its sessions from every other.
	user, password := servertest.NewRole(t)
	servertest.RunSQL(t, "postgres", "GRANT "+servertest.Quote(deploy.db.User)+" TO "+servertest.Quote(user))
	env := servertest.WithEnv(t, deploy.env, "JELLYSCALE_DATABASE_PASSWORD", password)
	lines := servertest.WithSetting(t, deploy.lines, "database.user", user)
	command := servertest.Start(t, env, "account", "sign-out", "--account", account, "--all", "--config", servertest.ConfigFile(t, lines))
	servertest.WaitUntil(t, "the operator's command waiting for the account's row", func() bool {
		return servertest.CountRows(t, deploy.db.Name, `select count(*) from pg_stat_activity where usename = $1
			and wait_event_type = 'Lock' and wait_event in ('transactionid', 'tuple')`, user) == 1
	})
	release()

	if status := command.ExitCode(t); status != 0 {
		t.Fatalf("account sign-out exited %d:\n%s", status, command.Out().String())
	}
	made := <-device
	if made.status != http.StatusCreated {
		t.Fatalf("the device being made: status %d, want 201", made.status)
	}
	if got := me(t, base, made.credential); got.status != http.StatusUnauthorized {
		t.Fatalf("a device made during the sign-out: status %d, want 401: %s", got.status, got.body)
	}
}
