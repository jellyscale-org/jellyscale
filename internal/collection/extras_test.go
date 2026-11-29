package collection

import "testing"

// A year after an extra word is not the extra's number: a film named by such a
// word and its year is a film.
func TestAFilmNamedByAnExtraWordAndItsYearIsAFilm(t *testing.T) {
	for stem, extra := range map[string]bool{"Interview 2007": false, "Trailer 2": true, "sample": true} {
		if got := isExtraName(stem, "", nil); got != extra {
			t.Errorf("%q read as an extra: %v; want %v", stem, got, extra)
		}
	}
}
