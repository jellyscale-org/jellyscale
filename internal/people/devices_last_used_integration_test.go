//go:build integration

package people_test

import (
	"net/http"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// The stored last-use time is written only when a request finds it more than five
// minutes old. So a device that is used is never more than five minutes behind its
// last request, and a device used often is not written on every request. Each use
// is ten seconds either side of the threshold, so the check pins five minutes and
// not a range around it. The list shows the stored time, so it must show the
// written one too.
func TestALastUseIsWrittenOnlyWhenTheStoredTimeIsMoreThanFiveMinutesOld(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	id := deviceIDOf(t, deploy, credential)

	setLastUsed(t, deploy, id, "5 minutes 10 seconds")
	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("a use of the device five minutes and ten seconds after its last use: status %d, want 200: %s", got.status, got.body)
	}
	if !storedWithin(t, deploy, id, "5 minutes") {
		t.Fatalf("a use five minutes and ten seconds after the last one did not write the stored time")
	}
	if age := lastUsedAge(t, base, credential); age > 5*time.Minute {
		t.Fatalf("the list shows the device last used %v ago after a use, want within five minutes", age)
	}

	setLastUsed(t, deploy, id, "4 minutes 50 seconds")
	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("a use of the device four minutes and fifty seconds after its last use: status %d, want 200: %s", got.status, got.body)
	}
	if storedWithin(t, deploy, id, "4 minutes 45 seconds") {
		t.Fatalf("a use four minutes and fifty seconds after the last one wrote the stored time, want it left as it was")
	}
}

// A last-use write the database refuses is logged with its cause, and the request
// that made it is still served on its read: the device is still signed in.
func TestAFailedLastUseWriteIsLoggedAndNeverFailsTheRequest(t *testing.T) {
	deploy := newDeployment(t)
	base, process := deploy.serve()
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	id := deviceIDOf(t, deploy, credential)
	setLastUsed(t, deploy, id, "6 minutes")

	// A trigger on the stored time refuses each write. The cleanup is registered
	// before the trigger is made, so nothing it adds outlives the check.
	t.Cleanup(func() {
		servertest.RunSQL(t, deploy.db.Name, "DROP FUNCTION IF EXISTS refuse_last_use() CASCADE")
	})
	servertest.RunSQL(t, deploy.db.Name, `CREATE FUNCTION refuse_last_use() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  RAISE EXCEPTION 'the check refuses the last-use write' USING ERRCODE = 'XX001';
END $$;
CREATE TRIGGER refuse_last_use BEFORE UPDATE OF last_used_at ON devices FOR EACH ROW EXECUTE FUNCTION refuse_last_use();`)

	if got := me(t, base, credential); got.status != http.StatusOK {
		t.Fatalf("a request whose last-use write was refused: status %d, want 200: %s", got.status, got.body)
	}
	// The count of a failure is written a minute after its first event.
	awaitLines(t, process, "Failed SQLSTATE XX001 in ")
	assertSignedIn(t, base, "after the refused write", credential)
}

// A last-use write that stalls never fails the request that made it. The write is
// held before it reaches the database, for as long as the check needs; the request
// still answers 200 within the app's wait, so the write has a limit of its own and
// does not share the request's.
func TestAStalledLastUseWriteNeverFailsTheRequest(t *testing.T) {
	deploy := newDeployment(t)
	base, _ := deploy.serve()
	stalledBase, replica := deploy.serveThroughProxy(freeAddress(t))
	credential, _ := signIn(t, base, deploy.provider.Person(deploy.viewer("viewer-a")))
	id := deviceIDOf(t, deploy, credential)
	setLastUsed(t, deploy, id, "6 minutes")

	held, release := holdStatement(t, replica, "SET last_used_at")
	answers := startAnswer(http.MethodGet, stalledBase+"/api/v1/me", bearer(credential))
	awaitStep(t, "the device's use", held, answers)
	answer := <-answers
	if answer.err != nil {
		t.Fatalf("the request while its last-use write stalls gave no answer: %v", answer.err)
	}
	if answer.answer.status != http.StatusOK {
		t.Fatalf("the request while its last-use write stalls: status %d, want 200: %s", answer.answer.status, answer.answer.body)
	}
	release()
}
