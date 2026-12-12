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

// differentTVCode changes one letter of a live TV's code. It stays well formed
// but cannot be the code that TV holds.
func differentTVCode(code string) string {
	const letters = "BCDFGHJKLMNPQRSTVWXZ"
	plain := strings.ReplaceAll(code, "-", "")
	changed := letters[0]
	if changed == plain[len(plain)-1] {
		changed = letters[1]
	}
	other := plain[:len(plain)-1] + string(changed)
	return other[:4] + "-" + other[4:]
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
		wantAttributes := map[string]bool{"msg": true, "time": true, "level": true, "device": true, "code": true}
		if len(record) != len(wantAttributes) {
			t.Fatalf("the record has %d attributes, want exactly msg, time, level, device and code: %v", len(record), record)
		}
		for key := range record {
			if !wantAttributes[key] {
				t.Fatalf("the record has an unexpected attribute %q: %v", key, record)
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

	refused := approveTV(t, web.base, phone, differentTVCode(tv.code))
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

// A TV finishing with a code no TV holds, or finishing again after it collected
// its sign-in, is refused. Neither refusal writes a finish record.
func TestARefusedTVFinishLogsNoSuccessRecord(t *testing.T) {
	t.Run("a code no TV holds", func(t *testing.T) {
		web := newWebServer(t)
		tv := newTV(t, web.base)
		tv.start("Unknown TV")
		tv.code = differentTVCode(tv.code)

		wantRefusal(t, "a TV finishing with a code no TV holds", tv.finish().reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")

		out := web.process.Out().String()
		if got := tvLogRecords(t, out, "A TV sign-in finished"); len(got) != 0 {
			t.Fatalf("a refused finish logged a finish record: %v\n%s", got, out)
		}
	})

	t.Run("an approved code finished twice", func(t *testing.T) {
		web := newWebServer(t)
		phone := web.phone("tv-finish-twice-owner")
		tv := newTV(t, web.base)
		tv.start("Twice TV")
		if done := approveTV(t, web.base, phone, strings.ToLower(strings.ReplaceAll(tv.code, "-", ""))); done.status != http.StatusNoContent {
			t.Fatalf("a phone approving the TV: status %d, want 204: %s", done.status, done.body)
		}
		tv.signedIn("the TV collecting its sign-in")

		out := web.process.Out().String()
		before := len(tvLogRecords(t, out, "A TV sign-in finished"))
		if before != 1 {
			t.Fatalf("the first finish wrote %d records, want one:\n%s", before, out)
		}
		wantRefusal(t, "the TV finishing again", tv.finish().reply, http.StatusUnauthorized, "sign-in-ended", "sign-in")

		out = web.process.Out().String()
		if got := tvLogRecords(t, out, "A TV sign-in finished"); len(got) != before {
			t.Fatalf("the refused second finish wrote another record: got %d, want %d:\n%s", len(got), before, out)
		}
	})
}
