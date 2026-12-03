//go:build integration

package finding_test

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"

	"jellyscale/internal/testenv/servertest"
)

// group is the titles under one letter, in name order.
type group struct {
	letter string
	titles []string
}

// checkLetters fails unless one request gives these groups in this order, each
// starting at its group's first title of the list in the same order.
func checkLetters(t *testing.T, deploy *deployment, kind, order string, groups []group) {
	t.Helper()
	var list []string
	for _, each := range groups {
		list = append(list, each.titles...)
	}
	if got := names(deploy.all(kind, "name", order, 200)); !slices.Equal(got, list) {
		t.Errorf("%s by name %s:\n got %q\nwant %q", kind, order, got, list)
		return
	}
	letters := deploy.letters(kind, order)
	var got, want []string
	for _, each := range letters {
		got = append(got, each.Letter)
	}
	for _, each := range groups {
		want = append(want, each.letter)
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s letters %s: %q, want %q", kind, order, got, want)
		return
	}
	start := 0
	for index, each := range groups {
		jumped := deploy.page(kind, url.Values{"order": {order}, "from": {letters[index].From}, "limit": {"200"}})
		// A jump answers one page, so at most the first 200 of what is left.
		if rest := names(jumped.entries); !slices.Equal(rest, list[start:min(len(list), start+200)]) {
			t.Errorf("%s %s jump to %s: starts %q, want the list from %q", kind, order, each.letter, rest, list[start])
		}
		start += len(each.titles)
	}
}

func descending(groups []group) []group {
	var out []group
	for _, each := range groups {
		titles := slices.Clone(each.titles)
		slices.Reverse(titles)
		out = append(out, group{each.letter, titles})
	}
	slices.Reverse(out)
	return out
}

// Names are compared as people read them: leading articles, accents, capitals,
// letters that don't decompose, digits, signs and other scripts.
func TestOneRequestGivesWhereEachFirstLetterStartsAsPeopleReadNames(t *testing.T) {
	films := []group{
		{"#", []string{"◆✚◆", "10 Lanterns", "The 731"}},
		{"A", []string{"A I Lights", "Æon Row", "An X Corner", "Ångström Road", "Anvil Bay"}},
		{"D", []string{"Ðawn Pier", "Đelta Walk"}},
		{"E", []string{"ECHO Hall", "Əmber Way"}},
		{"H", []string{"Ħarbour Steps"}},
		{"I", []string{"ıris Lane"}},
		{"L", []string{"Łódź Lights"}},
		{"N", []string{"ŋ Gate"}},
		{"O", []string{"Oak Hall", "Œuvre Bay", "O'Neil Dock", "Onward Pier", "An Open Gate", "Øster Gate"}},
		{"Q", []string{"Quartz Hill", "The Quiet Coast"}},
		{"S", []string{"A Small Harbour", "ẞet Row", "Straße Nine"}},
		{"T", []string{"The", "Þorn Hill", "Ŧide Mill"}},
		{"W", []string{"!Women Night"}},
		{"X", []string{"The X Ridge"}},
		{"Z", []string{"zebra Way"}},
		{"other", []string{"Квелта Орум"}},
	}
	// "A I Lights" is what the file "A.I. Lights" is named.
	shows := []group{
		{"#", []string{"10 Rooms"}},
		{"H", []string{"The Harbour"}},
		{"M", []string{"Mill"}},
		{"other", []string{"Апрель"}},
	}
	deploy := started(t)
	count := 0
	for _, each := range films {
		for _, name := range each.titles {
			file := name
			if name == "A I Lights" {
				file = "A.I. Lights"
			}
			deploy.put(file + " (2001).mkv")
			count++
		}
	}
	for _, each := range shows {
		for _, name := range each.titles {
			deploy.put(episodeKey(name+" (2001)", name+" (2001)", 1))
		}
	}
	deploy.scan()
	if got := deploy.listedTitles("film"); got != count {
		t.Fatalf("the fixture made %d listed films, want %d", got, count)
	}

	checkLetters(t, deploy, "films", "asc", films)
	checkLetters(t, deploy, "films", "desc", descending(films))
	checkLetters(t, deploy, "shows", "asc", shows)
	checkLetters(t, deploy, "shows", "desc", descending(shows))
}

var digitsOrLatin = regexp.MustCompile(`^[#A-Z]$`)

// Every name written in the Latin script lands under # or A to Z, whichever of
// the script's letters starts it.
func TestNoLatinScriptNameLandsInOther(t *testing.T) {
	deploy := started(t)
	count := 0
	for letter := rune(0); letter <= unicode.MaxRune; letter++ {
		if !unicode.IsLetter(letter) || !unicode.Is(unicode.Latin, letter) {
			continue
		}
		count++
		deploy.put(fmt.Sprintf("%c a %04d (2001).mkv", letter, count))
	}
	deploy.scan()
	if got := deploy.listedTitles("film"); got != count {
		t.Fatalf("the fixture made %d listed films, want one for each of %d letters", got, count)
	}

	letters := deploy.letters("films", "asc")
	if len(letters) == 0 {
		t.Error("no letters for the Latin-script names")
	}
	for _, each := range letters {
		if !digitsOrLatin.MatchString(each.Letter) {
			jumped := deploy.page("films", url.Values{"from": {each.From}, "limit": {"200"}})
			t.Errorf("Latin-script names under %q, want only # and A to Z; from there: %q", each.Letter, names(jumped.entries))
		}
	}
	if got := len(deploy.all("films", "name", "asc", 200)); got != count {
		t.Errorf("the list holds %d of the %d films", got, count)
	}
}

// Name order is by code point whatever locale the operator's database has: ICU's
// English order puts the Cyrillic і before я, code points put it after.
func TestNameOrderDoesNotFollowTheDatabasesLocale(t *testing.T) {
	deploy := newDeployment(t)
	servertest.DropDatabase(t, deploy.db.Name)
	servertest.RunSQL(t, "postgres", "CREATE DATABASE "+servertest.Quote(deploy.db.Name)+" OWNER "+servertest.Quote(deploy.db.User)+
		" TEMPLATE template0 LOCALE_PROVIDER icu ICU_LOCALE 'en-US'")
	if deploy.count("SELECT ('іскра' < 'якорь')::int") != 1 {
		t.Fatal("this database does not order by ICU en-US, so this check could not fail")
	}
	deploy.serve()
	deploy.signIn()
	deploy.put("іскра (2001).mkv", "якорь (2001).mkv")
	deploy.scan()

	for _, limit := range []int{200, 1} {
		if got := names(deploy.all("films", "name", "asc", limit)); !slices.Equal(got, []string{"якорь", "іскра"}) {
			t.Errorf("%d a page: %q, want code-point order, якорь first", limit, got)
		}
	}
	letters := deploy.letters("films", "asc")
	if len(letters) != 1 || letters[0].Letter != "other" {
		t.Fatalf("letters %+v, want other alone", letters)
	}
	jumped := deploy.page("films", url.Values{"from": {letters[0].From}})
	if got := names(jumped.entries); strings.Join(got, ",") != "якорь,іскра" {
		t.Errorf("the jump to other gives %q", got)
	}
}
