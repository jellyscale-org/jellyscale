//go:build integration

package people_test

import (
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// mixedCase writes every second letter of an id in capitals.
func mixedCase(id string) string {
	letters := []rune(id)
	capital := false
	for index, letter := range letters {
		if !unicode.IsLetter(letter) {
			continue
		}
		if capital {
			letters[index] = unicode.ToUpper(letter)
		}
		capital = !capital
	}
	return string(letters)
}

// Every account command takes an account's id in capitals, small letters or
// both, and does what it does for the id as listed.
func TestAccountCommandsTakeAnIDInAnyCase(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	first := issuer.signInAsSubject(t, base, "any-case", "first", nil)
	account := deploy.accountOf("any-case")["id"]
	for index, form := range []string{strings.ToUpper(account), mixedCase(account), strings.ToLower(account)} {
		tag := []string{"upper", "mixed", "lower"}[index]
		ok := func(args ...string) string {
			t.Helper()
			out, code := deploy.operate(append(args, "--account", form)...)
			if code != 0 {
				t.Fatalf("%v with the id in %s case: exit %d:\n%s", args, tag, code, out)
			}
			return out
		}
		credential := issuer.signInAsSubject(t, base, "any-case", tag, nil)
		if rows := parseDeviceList(t, ok("account", "devices")); !slices.ContainsFunc(rows, func(row map[string]string) bool {
			return row["id"] == deviceIDOf(t, deploy, credential)
		}) {
			t.Fatalf("account devices in %s case does not list the device", tag)
		}
		ok("account", "sign-out", "--device", deviceIDOf(t, deploy, credential))
		wantRefusal(t, "the device signed out, "+tag, me(t, base, credential), http.StatusUnauthorized, "not-signed-in", "sign-in")
		again := issuer.signInAsSubject(t, base, "any-case", tag+"-again", nil)
		ok("account", "sign-out", "--all")
		wantRefusal(t, "every device signed out, "+tag, me(t, base, again), http.StatusUnauthorized, "not-signed-in", "sign-in")
		last := issuer.signInAsSubject(t, base, "any-case", tag+"-last", nil)
		ok("account", "off")
		wantRefusal(t, "the account off, "+tag, me(t, base, last), http.StatusUnauthorized, "not-signed-in", "sign-in")
		if got := deploy.accountOf("any-case")["state"]; got != "off" {
			t.Fatalf("after account off in %s case the state is %q", tag, got)
		}
		ok("account", "on")
		if got := deploy.accountOf("any-case")["state"]; got != "active" {
			t.Fatalf("after account on in %s case the state is %q", tag, got)
		}
	}
	wantRefusal(t, "the first device", me(t, base, first), http.StatusUnauthorized, "not-signed-in", "sign-in")
}

var asksForAccounts = regexp.MustCompile(`(?i)\b(from|update|join|into)\s+(accounts|devices|provider_grants|sign_in_codes)\b`)

// An id that is not shaped like one names no account, and no command asks the
// database about it, even in a form the database itself would read as an id.
func TestAMisshapenAccountIDNamesNoAccountAndIsNeverLookedUp(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	credential := issuer.signInAsSubject(t, base, "misshapen", "first", nil)
	account := deploy.accountOf("misshapen")["id"]
	proxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	host, port, err := net.SplitHostPort(proxy.Addr())
	if err != nil {
		t.Fatal(err)
	}
	lines := servertest.WithSetting(t, deploy.lines, "database.host", host)
	lines = servertest.WithSetting(t, lines, "database.port", port)
	config := servertest.ConfigFile(t, lines)
	command := func(args ...string) (string, int) {
		return servertest.Run(t, deploy.env, append(args, "--config", config)...)
	}
	// The proxy sees the command's statements: the list's own read passes it.
	if out, code := command("account", "list"); code != 0 || !slices.ContainsFunc(proxy.Statements(), asksForAccounts.MatchString) {
		t.Fatalf("account list through the proxy: exit %d, and no read of the accounts was seen:\n%s", code, out)
	}
	seen := len(proxy.Statements())
	forms := []string{
		"not-an-id", "{" + account + "}", strings.ReplaceAll(account, "-", ""), account + " ", " " + account,
		account[:35], account + "0", "g" + account[1:],
	}
	commands := [][]string{
		{"account", "devices"}, {"account", "off"}, {"account", "on"}, {"account", "sign-out", "--all"},
		{"account", "sign-out", "--device", unknownDevice},
	}
	for _, form := range forms {
		for _, args := range commands {
			out, code := command(append(slices.Clone(args), "--account", form)...)
			if code != 1 || out != "Not done: no account has that id.\n" {
				t.Fatalf("%v with the id %q: exit %d, output %q; want exit 1 and no account", args, form, code, out)
			}
		}
	}
	for _, statement := range proxy.Statements()[seen:] {
		if asksForAccounts.MatchString(statement) {
			t.Fatalf("a misshapen id was looked up: %s", statement)
		}
	}
	assertSignedIn(t, base, "after the refused commands", credential)
}

// stacked is a base letter under count combining accents.
func stacked(count int) string { return "e" + strings.Repeat("\u0301", count) }

// ordinaryNames are names that must read exactly as given.
var ordinaryNames = []string{
	"Zoë O'Brien-Núñez",
	"王小明 テレビ 거실",
	"Дмитрий Ελένη",
	"क्\u200dषत्रिय हिन्दी",
	"ကြွေး မြန်မာ",
	"می\u200cخواهم گوشی",
	"اردو فون",
	"\u070fܫܠܡܐ",
	"\u0600١٢٣ هاتف",
	"שָׁלוֹם טלפון",
	"TV \U0001F3F4\U000E0067\U000E0062\U000E0073\U000E0063\U000E0074\U000E007F",
	"👨\u200d👩\u200d👧 room",
	stacked(8) + stacked(8),
}

// The runes that would let a name change how its line, or anything around it,
// reads: controls, line breaks, direction controls and invisible formatting.
var (
	lineBreaking = []rune{'\t', '\n', '\r', 0x07, 0x1b, 0x85, 0x2028, 0x2029}
	unseen       = []rune{
		0x061c, 0x200e, 0x200f, 0x202a, 0x202b, 0x202c, 0x202d, 0x202e, 0x2066, 0x2067, 0x2068, 0x2069,
		0x00ad, 0x200b, 0x2060, 0x2061, 0x2062, 0x2063, 0x2064, 0xfeff, 0xfff9, 0xfffa, 0xfffb,
	}
)

// A device's name is kept without what would change how it reads, in the app's
// own list and the operator's, and every ordinary name in any script is kept as
// given.
func TestADeviceNameCannotChangeHowALineReads(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	rows := map[string]string{}
	for _, ordinary := range ordinaryNames {
		rows[ordinary] = ordinary
	}
	var hidden strings.Builder
	for _, letter := range append(slices.Clone(unseen), lineBreaking...) {
		hidden.WriteString("a")
		hidden.WriteRune(letter)
	}
	rows[hidden.String()] = strings.Repeat("a", len(unseen)+len(lineBreaking))
	rows[stacked(30)+"x"] = stacked(8) + "x"
	rows["x"+strings.Repeat("\u20dd", 12)] = "x" + strings.Repeat("\u20dd", 8)
	rows["\u0301\u0301Phone"] = "Phone"
	rows["\u200c\u200d Phone \u200d\u200c"] = "Phone"
	rows["\u202e\u200b\u0301"] = ""
	rows["\u200c\u200d"] = ""
	rows[strings.Repeat("က", 70)] = strings.Repeat("က", 64)

	index := 0
	for sent, want := range rows {
		index++
		begun := beginAt(t, base)
		tag := "name-" + strings.Repeat("i", index)
		issuer.on(tag, issuer.grants(tag, issuer.claimsFor(tag, begun.nonce, nil)))
		created := begun.ph.exchangeWith(codeOf(t, begun.returnWith(t, base, tag)), map[string]any{"name": sent})
		if created.status != http.StatusCreated {
			t.Fatalf("a device named %q: status %d: %s", sent, created.status, created.body)
		}
		var wantName any
		if want != "" {
			wantName = want
		}
		if got := ownDevice(t, base, stringField(t, created.object(t), "credential"))["name"]; got != wantName {
			t.Errorf("the name %+q is kept as %+q, want %+q", sent, got, wantName)
		}
		out, code := deploy.operate("account", "devices", "--account", deploy.accountOf(tag)["id"])
		if code != 0 {
			t.Fatalf("account devices: exit %d:\n%s", code, out)
		}
		if listed := parseDeviceList(t, out); len(listed) != 1 || listed[0]["name"] != want {
			t.Errorf("the name %+q is listed to the operator as %+q, want %+q", sent, listed, want)
		}
	}
}

// A person's name and email from the provider are shown without what would
// change how they read, cut to their stated lengths, with ordinary names whole.
func TestAPersonsNameAndEmailCannotChangeHowALineReads(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	type shown struct{ sentName, sentEmail, name, email string }
	rows := []shown{
		{"  Al\u202eice\u2028Evil\tand\u2029more\u0085\u200b ", "a\u2066b\nc@example.test\u2069",
			"Alice Evil and more", "ab c@example.test"},
		{stacked(40), "\u0301person@example.test", stacked(8), "person@example.test"},
		{strings.Repeat("က", 200), strings.Repeat("b", 300), strings.Repeat("က", 128), strings.Repeat("b", 254)},
	}
	for _, ordinary := range ordinaryNames {
		rows = append(rows, shown{ordinary, "ordinary@example.test", ordinary, "ordinary@example.test"})
	}
	for index, row := range rows {
		subject := "person-" + strings.Repeat("i", index+1)
		begun := beginAt(t, base)
		claims := issuer.claimsFor(subject, begun.nonce, nil)
		claims["name"], claims["email"] = row.sentName, row.sentEmail
		issuer.on(subject, issuer.grants(subject, claims))
		begun.createdBy(t, begun.returnWith(t, base, subject))
		listed := deploy.accountOf(subject)
		if listed["name"] != row.name || listed["email"] != row.email {
			t.Errorf("the name %+q and email %+q are listed as %+q and %+q, want %+q and %+q",
				row.sentName, row.sentEmail, listed["name"], listed["email"], row.name, row.email)
		}
	}
}

// What was stored before is cleaned as it is shown, in every column of both
// lists: a break becomes a space, and the rest that would change how a line reads
// is left out.
func TestOperatorListsCleanEveryColumnAsTheyShowIt(t *testing.T) {
	issuer := newScriptedIssuer(t)
	deploy := newFakeDeployment(t, issuer.fakeProvider)
	base, _ := deploy.serve()
	issuer.signInAsSubject(t, base, "stored-before", "first", nil)
	const stored = "A\u202eB\u2028C\u2029D\u0085E\u200bF\u2066G\ufeffH\tI " + "می\u200cخواهم ကြွေး "
	const want = "AB C D EFGH I " + "می\u200cخواهم ကြွေး "
	const marks, wantMarks = "e\u0301\u0301\u0301\u0301\u0301\u0301\u0301\u0301\u0301\u0301\u0301\u0301", "e\u0301\u0301\u0301\u0301\u0301\u0301\u0301\u0301"
	servertest.RunSQL(t, deploy.db.Name, "update accounts set name = $1, email = $1, subject = $1", stored+marks)
	servertest.RunSQL(t, deploy.db.Name, "update devices set name = $1", stored+marks)
	out, code := deploy.operate("account", "list")
	if code != 0 || !utf8.ValidString(out) || strings.Count(out, "\n") != 2 {
		t.Fatalf("account list: exit %d, want a header and one line: %+q", code, out)
	}
	listed := parseAccountList(t, out)[0]
	for _, column := range []string{"subject", "name", "email"} {
		if listed[column] != want+wantMarks {
			t.Errorf("account list's %s is %+q, want %+q", column, listed[column], want+wantMarks)
		}
	}
	out, code = deploy.operate("account", "devices", "--account", listed["id"])
	if code != 0 || strings.Count(out, "\n") != 2 {
		t.Fatalf("account devices: exit %d, want a header and one line: %+q", code, out)
	}
	if got := parseDeviceList(t, out)[0]["name"]; got != want+wantMarks {
		t.Errorf("account devices' name is %+q, want %+q", got, want+wantMarks)
	}
}
