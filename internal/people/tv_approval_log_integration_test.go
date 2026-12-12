//go:build integration

package people_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// tvLogRecords reads the JSON lines the in-process server wrote with message
// msg. The logger is injected through serveInProcess, so the records are there
// as soon as the request that made them has been answered.
func tvLogRecords(t *testing.T, out, msg string) []map[string]any {
	t.Helper()
	var found []map[string]any
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry["msg"] == msg {
			found = append(found, entry)
		}
	}
	return found
}

// The operator learns from the log that a phone's approval reached the server
// and that the TV collected it. Each record names the event in its message,
// carries its own time, the name the TV gave and only the code's last two
// letters. Nothing in either record names a person, a credential, the verifier
// or the whole code.
func TestTVApprovalAndFinishAreLoggedWithoutSecrets(t *testing.T) {
	web := newWebServer(t)
	phone := web.phone("tv-log-owner")
	tv := newTV(t, web.base)
	tv.start("Living Room TV")

	if done := approveTV(t, web.base, phone, strings.ToLower(strings.ReplaceAll(tv.code, "-", ""))); done.status != http.StatusNoContent {
		t.Fatalf("a phone approving the TV: status %d, want 204: %s", done.status, done.body)
	}
	credential := tv.signedIn("the TV collecting its sign-in")

	out := web.process.Out().String()
	approved := tvLogRecords(t, out, "A TV sign-in was approved")
	finished := tvLogRecords(t, out, "A TV sign-in finished")
	if len(approved) != 1 || len(finished) != 1 {
		t.Fatalf("want one approval and one finish record, got %d and %d:\n%s", len(approved), len(finished), out)
	}

	code := strings.ReplaceAll(tv.code, "-", "")
	masked := "…" + code[len(code)-2:]
	for _, record := range []map[string]any{approved[0], finished[0]} {
		if record["device"] != "Living Room TV" || record["code"] != masked {
			t.Fatalf("the record names device %v and code %v, want the TV's name and %q", record["device"], record["code"], masked)
		}
		if _, ok := record["time"].(string); !ok {
			t.Fatalf("the record has no time of its own: %v", record)
		}
		for _, key := range []string{"account", "profile", "email", "subject", "token", "verifier", "proof", "credential"} {
			if _, ok := record[key]; ok {
				t.Fatalf("the record names forbidden field %q: %v", key, record)
			}
		}
		for _, secret := range []string{tv.code, code, tv.verifier, credential, phone} {
			if strings.Contains(fmt.Sprint(record), secret) {
				t.Fatalf("the record names a secret %q: %v", secret, record)
			}
		}
	}
}

// A phone approving a code that no TV holds is refused as before. The new
// success records are reserved for an approval that went through: none appears
// here, and the refusal still goes through the counted refusal log.
func TestARefusedTVApprovalLogsNoSuccessRecord(t *testing.T) {
	web := newWebServer(t)
	phone := web.phone("tv-refused-owner")
	tv := newTV(t, web.base)
	tv.start("Refused TV")

	refused := approveTV(t, web.base, phone, madeUpCode(7))
	wantRefusal(t, "a phone approving a code no TV holds", refused.reply, http.StatusNotFound, "code-ended", "reload")

	out := web.process.Out().String()
	if got := tvLogRecords(t, out, "A TV sign-in was approved"); len(got) != 0 {
		t.Fatalf("a refused approval logged a success record: %v\n%s", got, out)
	}
	if got := tvLogRecords(t, out, "A TV sign-in finished"); len(got) != 0 {
		t.Fatalf("a refused approval logged a finish record: %v\n%s", got, out)
	}
	awaitLines(t, web.process, "with reason code-ended in the last minute.")
}
