package collection

import (
	"strings"
	"testing"
	"unicode/utf16"
)

// utf16LE is s as a little-endian UTF-16 file with its byte order mark.
func utf16LE(s string) string {
	out := []byte{0xff, 0xfe}
	for _, unit := range utf16.Encode([]rune(s)) {
		out = append(out, byte(unit), byte(unit>>8))
	}
	return string(out)
}

func TestReadNFO(t *testing.T) {
	const movie = `<?xml version="1.0" encoding="utf-8"?><movie><title>T</title>` +
		`<uniqueid type="tmdb" default="true">101</uniqueid><uniqueid type="imdb">tt0000101</uniqueid></movie>`
	both := nfoFile{TMDB: "101", IMDb: "tt0000101"}
	for _, check := range []struct {
		name, root, body string
		want             nfoFile
	}{
		{"uniqueid", "movie", movie, both},
		{"byte order mark", "movie", "\ufeff" + movie, both},
		{"UTF-16", "movie", utf16LE(strings.Replace(movie, "utf-8", "utf-16", 1)), both},
		{"Latin-1", "movie", `<?xml version="1.0" encoding="ISO-8859-1"?><movie><title>` + "Am\xe9lie" +
			`</title><tmdbid>101</tmdbid></movie>`, nfoFile{TMDB: "101"}},
		{"URL after the XML", "movie", movie + "\nhttps://example.invalid/title/tt9999999/ & more", both},
		{"older tags", "movie", `<movie><tmdbid> 101 </tmdbid><imdb_id>TT0000101</imdb_id></movie>`, both},
		{"a film's tt id", "movie", `<movie><id>tt0000101</id></movie>`, nfoFile{IMDb: "tt0000101"}},
		{"a film's bare number", "movie", `<movie><id>5555</id></movie>`, nfoFile{}},
		{"a show's TVDB numbers", "tvshow", `<tvshow><id>5555</id><uniqueid type="tvdb" default="true">5555</uniqueid>` +
			`<tvdbid>5555</tvdbid><uniqueid type="TMDB">101</uniqueid></tvshow>`, nfoFile{TMDB: "101"}},
		{"a show's id is never read", "tvshow", `<tvshow><id>tt0000101</id></tvshow>`, nfoFile{}},
		{"ids of others inside it", "movie", `<movie><actor><tmdbid>7</tmdbid></actor>` +
			`<set><uniqueid type="tmdb">8</uniqueid></set><ratings/></movie>`, nfoFile{}},
		{"two values of one kind", "movie", `<movie><tmdbid>101</tmdbid><uniqueid type="tmdb">102</uniqueid></movie>`,
			nfoFile{Conflicting: true}},
		{"the same value twice", "movie", `<movie><tmdbid>101</tmdbid><uniqueid type="tmdb">101</uniqueid></movie>`,
			nfoFile{TMDB: "101"}},
		{"not an id", "movie", `<movie><tmdbid>-4</tmdbid><imdbid>nm0000101</imdbid></movie>`, nfoFile{}},
		{"an episode's", "movie", `<episodedetails><tmdbid>101</tmdbid></episodedetails>`, nfoFile{}},
		{"a release's text", "movie", "  ___ RELEASE <<< NOTES >>>\nhttps://example.invalid/title/tt0000101/", nfoFile{}},
		{"a URL alone", "movie", "https://example.invalid/movie/101", nfoFile{}},
		{"empty", "movie", "", nfoFile{}},
	} {
		got, err := readNFO([]byte(check.body), check.root)
		if err != nil || got != check.want {
			t.Errorf("%s: got %+v, %v; want %+v", check.name, got, err, check.want)
		}
	}
}

// A file that starts as XML and is broken or hostile gives no identifier at
// all, not even one read before the fault.
func TestReadNFORefusesBrokenAndHostileFiles(t *testing.T) {
	const id = `<tmdbid>101</tmdbid>`
	for name, body := range map[string]string{
		"cut short":   `<movie>` + id,
		"stray end":   `<movie>` + id + `</title></movie>`,
		"stray &":     `<movie>` + id + `<plot>a & b</plot></movie>`,
		"not UTF-8":   `<movie>` + id + "<title>Am\xe9lie</title></movie>",
		"no encoding": `<?xml version="1.0" encoding="nonsense"?><movie>` + id + `</movie>`,
		"external entity": `<!DOCTYPE movie [<!ENTITY x SYSTEM "file:///etc/passwd">]><movie>` + id +
			`<plot>&x;</plot></movie>`,
		"entity as an id": `<!DOCTYPE movie [<!ENTITY x "101">]><movie><tmdbid>&x;</tmdbid></movie>`,
		"billion laughs": `<!DOCTYPE movie [<!ENTITY a "aaaaaaaaaa"><!ENTITY b "&a;&a;&a;&a;&a;&a;&a;&a;&a;&a;">]>` +
			`<movie><tmdbid>&b;</tmdbid></movie>`,
		"deep nesting": `<movie>` + strings.Repeat("<a>", 100_000),
	} {
		got, err := readNFO([]byte(body), "movie")
		if err == nil || got != (nfoFile{}) {
			t.Errorf("%s: got %+v, %v; want nothing and an error", name, got, err)
		}
	}
}
