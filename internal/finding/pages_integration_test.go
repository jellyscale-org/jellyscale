//go:build integration

package finding_test

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// publishedLimit is the largest and the default page size the served contract
// states for a list.
func publishedLimit(t *testing.T, deploy *deployment, path string) (maximum, standard int) {
	t.Helper()
	var contract struct {
		Paths map[string]map[string]struct {
			WhoMayCall string   `json:"x-who-may-call"`
			Refusals   []string `json:"x-refusals"`
			Parameters []struct {
				Name   string `json:"name"`
				Schema struct {
					Maximum int `json:"maximum"`
					Default int `json:"default"`
				} `json:"schema"`
			} `json:"parameters"`
		} `json:"paths"`
	}
	deploy.decode("/api/v1/contract", &contract)
	operation, published := contract.Paths[path]["get"]
	if !published {
		t.Fatalf("the contract publishes no GET %s", path)
	}
	if operation.WhoMayCall != "signed-in-device" || !slices.Contains(operation.Refusals, "invalid-request") || !slices.Contains(operation.Refusals, "not-signed-in") {
		t.Errorf("the contract's %s: who may call %q, refusals %v", path, operation.WhoMayCall, operation.Refusals)
	}
	for _, parameter := range operation.Parameters {
		if parameter.Name == "limit" {
			return parameter.Schema.Maximum, parameter.Schema.Default
		}
	}
	t.Fatalf("the contract states no limit for %s", path)
	return 0, 0
}

// Lists come in pages no larger than the contract states, and following next
// reads every title once, even while titles come and go between two pages.
func TestListsComeInPagesThatNeitherRepeatNorSkipATitle(t *testing.T) {
	deploy := started(t)
	var want []string
	for number := 1; number <= 450; number++ {
		name := fmt.Sprintf("Page %04d", number)
		deploy.put(name + " (2001).mkv")
		want = append(want, name)
	}
	deploy.scan()

	var identity struct {
		Versions []struct {
			Operations []string `json:"operations"`
		} `json:"versions"`
	}
	deploy.decode("/api", &identity)
	for _, operation := range []string{"listFilms", "listFilmLetters", "listShows", "listShowLetters"} {
		if len(identity.Versions) == 0 || !slices.Contains(identity.Versions[0].Operations, operation) {
			t.Errorf("identity does not offer %s: %+v", operation, identity.Versions)
		}
	}
	for _, path := range []string{"/api/{version}/films", "/api/{version}/shows"} {
		if maximum, standard := publishedLimit(t, deploy, path); maximum != 200 || standard != 60 {
			t.Errorf("the contract states a largest page of %d and a default of %d for %s, want 200 and 60", maximum, standard, path)
		}
	}

	byName := url.Values{}
	first := deploy.page("films", byName)
	if len(first.entries) != 60 || first.next == "" {
		t.Fatalf("a page with no limit holds %d entries with next %q, want 60 and more to come", len(first.entries), first.next)
	}
	if largest := deploy.page("films", url.Values{"limit": {"200"}}); len(largest.entries) != 200 {
		t.Errorf("the largest page holds %d entries, want 200", len(largest.entries))
	}
	if got := names(deploy.all("films", "name", "asc", 60)); !slices.Equal(got, want) {
		t.Errorf("450 films read 60 a page: %d entries, want each once in order; got %v", len(got), got)
	}

	// A title is added before the pages read so far. Later one that was read goes,
	// and so does the one next points at.
	seen := names(first.entries)
	deploy.put("Aaa Newcomer (2001).mkv")
	deploy.scan()
	second := deploy.page("films", url.Values{"from": {first.next}})
	seen = append(seen, names(second.entries)...)
	deploy.remove("Page 0002 (2001).mkv")
	deploy.remove("Page 0121 (2001).mkv")
	deploy.scan()
	cursor := second.next
	for cursor != "" {
		next := deploy.page("films", url.Values{"from": {cursor}})
		seen = append(seen, names(next.entries)...)
		cursor = next.next
		if len(seen) > 2*len(want) {
			t.Fatal("the list never ended")
		}
	}
	kept := slices.DeleteFunc(slices.Clone(want), func(name string) bool { return name == "Page 0121" })
	if !slices.Equal(seen, kept) {
		t.Errorf("pages read while titles came and went: %d entries, want each of the other 449 once: %v", len(seen), seen)
	}

	// The padding changes nothing but the length: a shorter padded cursor is taken.
	if got := deploy.get("/api/v1/films?" + url.Values{"from": {padded(t, first.next, 900)}}.Encode()); got.status != http.StatusOK {
		t.Errorf("a padded cursor under 1024 characters: status %d, want 200: %s", got.status, got.body)
	}
	refused := map[string]url.Values{
		"limit 0":                    {"limit": {"0"}},
		"limit 201":                  {"limit": {"201"}},
		"a limit that is no number":  {"limit": {"many"}},
		"an unknown sort":            {"sort": {"rating"}},
		"a sort in capitals":         {"sort": {"Name"}},
		"an unknown order":           {"order": {"up"}},
		"a parameter given twice":    {"limit": {"10", "10"}},
		"a cursor that is none":      {"from": {"not-a-cursor"}},
		"a cursor longer than 1024":  {"from": {padded(t, first.next, 1025)}},
		"a cursor of another sort":   {"sort": {"year"}, "from": {first.next}},
		"a cursor of another order":  {"order": {"desc"}, "from": {first.next}},
		"a cursor of added, by name": {"from": {deploy.page("films", url.Values{"sort": {"added"}}).next}},
	}
	for label, query := range refused {
		got := deploy.get("/api/v1/films?" + query.Encode())
		wantInvalid(t, label, got)
	}
	wantInvalid(t, "letters in an unknown order", deploy.get("/api/v1/films/letters?order=up"))
	if got := deploy.get("/api/v1/films?limit=" + strconv.Itoa(1)); got.status != http.StatusOK {
		t.Errorf("the smallest page: status %d, want 200: %s", got.status, got.body)
	}
}

// padded is the cursor with spaces inside its JSON, which keep what it says, until
// it is at least length characters. A cursor is base64url of JSON.
func padded(t *testing.T, cursor string, length int) string {
	t.Helper()
	content, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(cursor, "="))
	if err != nil || !json.Valid(content) {
		t.Fatalf("the cursor %q is not base64url of JSON: %v", cursor, err)
	}
	spaces := base64.RawURLEncoding.DecodedLen(length) + 1 - len(content)
	longer := string(content[:1]) + strings.Repeat(" ", max(spaces, 0)) + string(content[1:])
	return base64.RawURLEncoding.EncodeToString([]byte(longer))
}

func wantInvalid(t *testing.T, label string, got answer) {
	t.Helper()
	var refusal struct {
		Reason string `json:"reason"`
		Action string `json:"action"`
	}
	_ = json.Unmarshal(got.body, &refusal)
	if got.status != http.StatusBadRequest || refusal.Reason != "invalid-request" || refusal.Action != "update-app" {
		t.Errorf("%s: %d %s, want 400 invalid-request", label, got.status, got.body)
	}
}
