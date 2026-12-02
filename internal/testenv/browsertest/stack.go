package browsertest

import (
	"fmt"
	"strings"
	"testing"

	"jellyscale/internal/testenv/pocketid"
	"jellyscale/internal/testenv/servertest"
)

// Stack is one installation for one check: its own database, PocketID and
// server, configured as an operator would, and the Front a browser reaches the
// server at. Its sign-in address is the Front's HTTPS one.
type Stack struct {
	t        *testing.T
	DB       servertest.Database
	Provider *pocketid.Provider
	Front    *Front
	Server   *servertest.Process
	outputs  []*servertest.Output // What each server that was started has written.
	Viewers  string               // The group at the provider whose members may sign in.
	members  []string
	Env      []string
	Config   string
}

// StartStack starts the stack and has the Front forward to the server.
func StartStack(t *testing.T) *Stack {
	t.Helper()
	db := servertest.NewDatabase(t)
	provider := pocketid.Start(t)
	front := NewFront(t)
	stack := &Stack{t: t, DB: db, Provider: provider, Front: front, Viewers: provider.CreateGroup("viewers")}
	clientID, secret := provider.CreateClient(front.HTTPS+"/api/v1/sign-in/return", stack.Viewers)
	// A fixed port, so that a server started again is at the address the Front forwards to.
	lines := servertest.Settings(t, db, fmt.Sprintf("127.0.0.1:%d", servertest.ClosedPort(t)))
	lines = servertest.WithSetting(t, lines, "publicAddress", front.HTTPS)
	lines = servertest.WithSetting(t, lines, "identity.issuer", provider.Issuer)
	lines = servertest.WithSetting(t, lines, "identity.clientId", clientID)
	stack.Config = servertest.ConfigFile(t, lines)
	stack.Env = servertest.WithEnv(t, servertest.Env(db.Password), "JELLYSCALE_IDENTITY_CLIENT_SECRET", secret)
	stack.StartServer()
	return stack
}

// StartServer starts the server on the stack's database and has the Front forward to it.
func (stack *Stack) StartServer() {
	stack.t.Helper()
	process, address := servertest.Serve(stack.t, stack.Env, stack.Config)
	stack.Server = process
	stack.outputs = append(stack.outputs, process.Out())
	stack.Front.Forward(stack.t, address)
}

// ServerLog is what every server of the stack has written, in the order they started.
func (stack *Stack) ServerLog() string {
	var log strings.Builder
	for _, output := range stack.outputs {
		log.WriteString(output.String())
	}
	return log.String()
}

// StopServer ends the server, so that the Front has nothing to forward to.
func (stack *Stack) StopServer() {
	stack.Server.Kill()
}

// Viewer makes a person the provider lets in, and returns their id there.
func (stack *Stack) Viewer(name string) string {
	id := stack.Provider.CreateUser(name, name+"@example.test")
	stack.members = append(stack.members, id)
	stack.Provider.SetGroupMembers(stack.Viewers, stack.members...)
	return id
}
