//go:build integration

package people_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// An account belongs to the person the provider names, through a rename and a
// reused email: it is made at the first sign-in with nothing for the operator to
// do, it is kept through a rename, and a new person who takes an old address
// gets an account of their own.
func TestAccountBelongsToThePersonNotTheirNameOrEmail(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	subject := deploy.viewer("viewer-a")
	signIn(t, base, deploy.provider.Person(subject))
	first := deploy.accountOf(subject)["id"]

	deploy.provider.UpdateUser(subject, "viewer-a-renamed", "viewer-a-renamed@example.test", false)
	signIn(t, base, deploy.provider.Person(subject))
	if got := deploy.accountOf(subject)["id"]; got != first {
		t.Fatalf("after a rename the person's account is %s, was %s", got, first)
	}

	newcomer := deploy.provider.CreateUser("viewer-c", "viewer-a@example.test")
	deploy.join(deploy.viewers, newcomer)
	credential, _ := signIn(t, base, deploy.provider.Person(newcomer))
	if got := deploy.accountOf(newcomer)["id"]; got == first {
		t.Fatalf("a person with a reused email was given the account %s of another person", got)
	}
	if got := deploy.accountOf(subject)["id"]; got != first {
		t.Fatalf("the first person's account changed to %s after a reused email", got)
	}
	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("the reused-email person's device: status %d, want 200: %s", got.status, got.body)
	}
}

// Only members of the operator group are operators, and a member who leaves the
// group stops being one at the next periodic check, with their device still signed in.
func TestOnlyMembersOfTheOperatorGroupAreOperators(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	operator, viewer := deploy.operator("viewer-op"), deploy.viewer("viewer-a")
	operatorCredential, _ := signIn(t, base, deploy.provider.Person(operator))
	viewerCredential, _ := signIn(t, base, deploy.provider.Person(viewer))
	if got := me(t, base, operatorCredential).object(t)["isOperator"]; got != true {
		t.Fatalf("an operator-group member's device says isOperator %v, want true", got)
	}
	if got := me(t, base, viewerCredential).object(t)["isOperator"]; got != false {
		t.Fatalf("a viewer's device says isOperator %v, want false", got)
	}

	refreshes := deploy.provider.Proxy().RefreshCount()
	deploy.leave(deploy.operators, operator)
	deploy.makeChecksDue()
	waitFor(t, "the periodic check to reach the provider", func() bool {
		return deploy.provider.Proxy().RefreshCount() > refreshes && deploy.checksSettled()
	})
	got := me(t, base, operatorCredential)
	if got.status != http.StatusOK || got.object(t)["isOperator"] != false {
		t.Fatalf("after leaving the operator group: status %d, want 200 with isOperator false: %s", got.status, got.body)
	}
}

// The configuration takes the client secret from the environment only: a secret
// written in the file is refused without being printed, and a start without it
// in the environment says so.
func TestProviderSecretStaysInTheEnvironment(t *testing.T) {
	const secret = "integration-secret-value-that-must-not-print"
	base := servertest.Settings(t, servertest.Database{Name: "jellyscale", User: "jellyscale"}, "127.0.0.1:0")
	t.Run("a secret written in the file is refused and not printed", func(t *testing.T) {
		lines := append(slices.Clone(base), "identity.clientSecret = "+secret)
		out, code := runServer(t, servertest.Env("integration-database-password"), lines)
		if code == 0 {
			t.Fatalf("the server started with a secret in its file:\n%s", out)
		}
		if want := fmt.Sprintf("Not started: setting identity.clientSecret is at line %d of", len(lines)); !strings.Contains(out, want) {
			t.Fatalf("the refusal does not name the line (%q):\n%s", want, out)
		}
		if !strings.Contains(out, "set JELLYSCALE_IDENTITY_CLIENT_SECRET in the environment instead") {
			t.Fatalf("the refusal does not say where the secret goes:\n%s", out)
		}
		if strings.Contains(out, secret) {
			t.Fatalf("the refusal prints the secret:\n%s", out)
		}
	})
	t.Run("a start without the secret in the environment says so", func(t *testing.T) {
		env := servertest.WithoutEnv(servertest.Env("integration-database-password"), "JELLYSCALE_IDENTITY_CLIENT_SECRET")
		out, code := runServer(t, env, base)
		if code == 0 {
			t.Fatalf("the server started without its client secret:\n%s", out)
		}
		if !strings.Contains(out, "Not started: environment variable JELLYSCALE_IDENTITY_CLIENT_SECRET is not set.") {
			t.Fatalf("the start does not name the missing secret:\n%s", out)
		}
	})
}
