//go:build integration

package finding_test

import (
	"net/url"
	"strings"
	"testing"
)

// However long a title's name and label are, and however alike their starts, it
// is listed once and every cursor the server gives is one it takes back.
func TestEveryCursorGivenForALongNameIsTakenBack(t *testing.T) {
	deploy := started(t)
	// One sign of three bytes reads as thirty-three bytes of letters and spaces.
	long := strings.Repeat("ﷺ", 60)
	edition := strings.Repeat("e", 60)
	// Each half reads as two numbers, and a number sorts as more than its digits.
	numbers := strings.Repeat("½ ", 80)
	deploy.put(long+"a (2001).mkv", long+"b (2001).mkv", numbers+"a (2001).mkv", numbers+"b (2001).mkv",
		"Short (2001) {edition-"+edition+"1}.mkv", "Short (2001) {edition-"+edition+"2}.mkv")
	deploy.scan()
	const films = 6
	if got := deploy.listedTitles("film"); got != films {
		t.Fatalf("the fixture made %d listed films, want %d", got, films)
	}

	for _, sort := range []string{"name", "year", "added"} {
		for _, order := range []string{"asc", "desc"} {
			query := url.Values{"sort": {sort}, "order": {order}, "limit": {"1"}}
			seen := map[any]bool{}
			for range films {
				page := deploy.page("films", query)
				for _, entry := range page.entries {
					seen[entry["id"]] = true
				}
				if len(page.next) > 1024 {
					t.Errorf("by %s %s: a cursor of %d characters", sort, order, len(page.next))
				}
				query.Set("from", page.next)
				if page.next == "" {
					break
				}
			}
			if len(seen) != films {
				t.Errorf("by %s %s, one a page: %d of the %d films", sort, order, len(seen), films)
			}
		}
	}
	for _, each := range deploy.letters("films", "asc") {
		if len(each.From) > 1024 {
			t.Errorf("letter %s: a cursor of %d characters", each.Letter, len(each.From))
		}
		deploy.page("films", url.Values{"from": {each.From}})
	}
}
