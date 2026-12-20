package transcode

import "testing"

// A run of the made pieces ends at the first gap, and is stepped when some job's
// film starts past that gap within a chunk of it: the film another worker of a
// shared pair made, which the run steps over once its own film reaches it.
func TestARunIsSteppedWhenFilmIsStoredJustPastItsFirstGap(t *testing.T) {
	for _, each := range []struct {
		name    string
		pieces  []madePiece
		from    int
		end     int
		covered bool
		stepped bool
	}{
		{"nothing stored", nil, 0, 0, false, false},
		{"the run alone", []madePiece{{0, 3}}, 0, 3, true, false},
		{"film a segment past the gap", []madePiece{{0, 3}, {4, 5}}, 0, 3, true, true},
		{"film at the far end of a chunk past the gap", []madePiece{{0, 3}, {7, 9}}, 0, 3, true, true},
		{"film a segment beyond a chunk past the gap", []madePiece{{0, 3}, {8, 10}}, 0, 3, true, false},
		{"film that adjoins the run extends it and is no step", []madePiece{{0, 3}, {3, 6}}, 0, 6, true, false},
		{"film past the run it extends", []madePiece{{0, 3}, {3, 6}, {8, 9}}, 0, 6, true, true},
		{"film inside the run", []madePiece{{0, 6}, {2, 4}}, 0, 6, true, false},
		{"film just past a place nothing covers", []madePiece{{3, 5}}, 0, 0, false, true},
		{"film past a run that begins mid-film, with film behind it too", []madePiece{{0, 3}, {10, 12}, {13, 15}}, 10, 12, true, true},
		{"film only behind a run that begins mid-film", []madePiece{{0, 3}, {10, 12}}, 10, 12, true, false},
	} {
		end, covered, stepped := runFrom(each.pieces, each.from)
		if end != each.end || covered != each.covered || stepped != each.stepped {
			t.Errorf("%s: the run from %d of %v ends at %d (covered %v, stepped %v), want %d (covered %v, stepped %v)",
				each.name, each.from, each.pieces, end, covered, stepped, each.end, each.covered, each.stepped)
		}
	}
}
