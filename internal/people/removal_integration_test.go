//go:build integration

package people_test

import (
	"net/http"
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// leave takes a person out of a group at the provider.
func (deploy *deployment) leave(group, person string) {
	deploy.t.Helper()
	kept := []string{}
	for _, member := range deploy.members[group] {
		if member != person {
			kept = append(kept, member)
		}
	}
	deploy.members[group] = kept
	deploy.provider.SetGroupMembers(group, kept...)
}

// makeChecksDue marks every kept provider grant as due now, so the server's
// periodic check runs each one at its next pass. The hourly interval itself is
// not waited for: see the report's unchecked list.
func (deploy *deployment) makeChecksDue() {
	deploy.t.Helper()
	servertest.RunSQL(deploy.t, deploy.db.Name, "update provider_grants set check_at = now()")
}

// A person removed from the provider's group, and one shut out there, lose
// their devices at the next periodic check, with nothing done in jellyscale.
func TestRemovedPersonLosesAccessAtTheNextCheck(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	removed, shutOut := deploy.viewer("viewer-a"), deploy.viewer("viewer-b")
	removedCredential, _ := signIn(t, base, deploy.provider.Person(removed))
	shutOutCredential, _ := signIn(t, base, deploy.provider.Person(shutOut))
	deploy.leave(deploy.viewers, removed)
	deploy.provider.UpdateUser(shutOut, "viewer-b", "viewer-b@example.test", true)
	deploy.makeChecksDue()
	waitFor(t, "the removed person's device to end", func() bool {
		return me(t, base, removedCredential).status == http.StatusUnauthorized
	})
	waitFor(t, "the shut-out person's device to end", func() bool {
		return me(t, base, shutOutCredential).status == http.StatusUnauthorized
	})
}

// A provider that can't be reached is never taken as a removal: the check
// records the failure, and the device keeps working.
func TestProviderOutageIsNeverTakenAsRemoval(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	proxy := deploy.provider.Proxy()
	proxy.Down(true)
	defer proxy.Down(false)
	deploy.makeChecksDue()
	waitFor(t, "the check to record the outage", func() bool {
		return strings.Contains(deploy.listedAccounts(), "failing since")
	})
	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("an outage ended the device: status %d, want 200: %s", got.status, got.body)
	}
}
