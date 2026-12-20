package transcode

import (
	"slices"
	"testing"
)

// A viewer's film ahead is that of the viewer a helper is for: the one with the least of it among those whose film the
// rows show. Viewers the rows say nothing of are no one's measure: their film may have been made before its rows were swept.
func TestAheadOfIsTheLeastFilmMadeAmongViewersTheRowsShow(t *testing.T) {
	for _, tc := range []struct {
		name  string
		needs []viewerNeed
		want  int
	}{
		{"no viewer", nil, aheadUnknown},
		{"one viewer", []viewerNeed{{at: 10, end: 17, covered: true}}, 7},
		{"the viewer with less of it of two", []viewerNeed{{at: 0, end: 9, covered: true}, {at: 20, end: 22, covered: true}}, 2},
		{"a viewer the rows say nothing of is not counted", []viewerNeed{{at: 0, end: 9, covered: true}, {at: 40, end: 40}}, 9},
		{"viewers the rows say nothing of only", []viewerNeed{{at: 40, end: 40}}, aheadUnknown},
		{"a viewer at the end of its made film has none ahead", []viewerNeed{{at: 5, end: 5, covered: true}}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := aheadOf(tc.needs); got != tc.want {
				t.Errorf("aheadOf = %d, want %d", got, tc.want)
			}
		})
	}
}

// A helper gives way to a viewer only a margin needier than the viewer it serves, and never where it is Kept for a
// viewer near the end of its made film, or where the asker's film ahead is not known.
func TestAHelperGivesWayOnlyToAViewerAMarginNeedierThanItsOwn(t *testing.T) {
	helper := capJob{Helper: true, Ahead: 8}
	for _, tc := range []struct {
		name  string
		job   capJob
		asker int
		gives bool
	}{
		{"a margin more", helper, 8 - helperMargin, true},
		{"a segment short of a margin", helper, 8 - helperMargin + 1, false},
		{"as much", helper, 8, false},
		{"less", helper, 12, false},
		{"far more", helper, 0, true},
		{"queued", capJob{Helper: true, Ahead: 8}, 0, true},
		{"running", capJob{Helper: true, Ahead: 8, Worker: "w1"}, 0, true},
		{"kept for a viewer near the end of its film", capJob{Helper: true, Ahead: 8, Kept: true}, 0, false},
		{"a prepared rendition has no viewer to give way for", capJob{Helper: true, Prepare: true, Ahead: aheadUnknown}, 0, false},
		{"a viewer's own job is no helper", capJob{Ahead: 8}, 0, false},
		{"viewers not known to be short of film", capJob{Helper: true, Ahead: aheadUnknown}, 0, true},
		{"an asker not known to be short of film", helper, aheadUnknown, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.job.givesWay(tc.asker); got != tc.gives {
				t.Errorf("givesWay(%d) = %v, want %v", tc.asker, got, tc.gives)
			}
		})
	}
}

func TestClaimsBeforeOrdersViewerJobsThenHelpersByFilmAheadThenPreparedRenditions(t *testing.T) {
	viewer := capJob{ID: 1}
	deep, shallow := capJob{ID: 2, Helper: true, Ahead: 9}, capJob{ID: 3, Helper: true, Ahead: 2}
	prepared := capJob{ID: 4, Helper: true, Prepare: true, Ahead: aheadUnknown}
	for _, tc := range []struct {
		name         string
		first, after capJob
	}{
		{"a viewer's job before a helper", viewer, shallow},
		{"a helper before a prepared rendition", deep, prepared},
		{"the helper with less film ahead before the one with more", shallow, deep},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !claimsBefore(tc.first, tc.after) || claimsBefore(tc.after, tc.first) {
				t.Errorf("claimsBefore(%+v, %+v) = %v, and the other way about %v", tc.first, tc.after, claimsBefore(tc.first, tc.after), claimsBefore(tc.after, tc.first))
			}
		})
	}
	// Equals stay in the order they were queued, whatever the sort.
	queued := []capJob{{ID: 5, Helper: true, Ahead: 3}, {ID: 6, Helper: true, Ahead: 3}, {ID: 7, Helper: true, Ahead: 1}, {ID: 8}}
	slices.SortStableFunc(queued, func(a, b capJob) int {
		switch {
		case claimsBefore(a, b):
			return -1
		case claimsBefore(b, a):
			return 1
		}
		return 0
	})
	var got []int64
	for _, j := range queued {
		got = append(got, j.ID)
	}
	if want := []int64{8, 7, 5, 6}; !slices.Equal(got, want) {
		t.Errorf("claimed in the order %v, want %v", got, want)
	}
}

// displace stops the fewest helpers that give the room, the ones whose viewers have the most film ahead first.
func TestDisplaceStopsTheFewestHelpersThatMakeRoomTheDeepestFirst(t *testing.T) {
	const cost = 0.8
	node := func(id string, cores float64) capNode { return capNode{ID: id, Cores: cores} }
	asker := capJob{Cost: cost, Spec: "asker", Helper: true}
	held := func(id int64, worker string, ahead int) capJob {
		return capJob{ID: id, Worker: worker, Cost: cost, Spec: "film-" + worker, Helper: true, Ahead: ahead}
	}
	// A viewer's own job fills the worker it runs on, and is never a helper's to give.
	viewer := func(worker string, cores float64) capJob {
		return capJob{ID: 100, Worker: worker, Cost: cores, Spec: "viewer"}
	}
	for _, tc := range []struct {
		name   string
		nodes  []capNode
		jobs   []capJob
		wanted capJob
		barred map[string]bool
		ahead  int
		stop   []int64 // nil: no room can be made.
	}{
		{
			name:  "one stop where one makes the room: the helper of the viewer with the most film ahead",
			nodes: []capNode{node("w1", cost), node("w2", cost)}, jobs: []capJob{held(1, "w1", 7), held(2, "w2", 9)},
			wanted: asker, ahead: 2, stop: []int64{2},
		},
		{
			name:  "of equal depth, the newest",
			nodes: []capNode{node("w1", cost), node("w2", cost)}, jobs: []capJob{held(3, "w1", 9), held(7, "w2", 9)},
			wanted: asker, ahead: 2, stop: []int64{7},
		},
		{
			name:  "a helper of viewers not known to be short of film goes first",
			nodes: []capNode{node("w1", cost), node("w2", cost)}, jobs: []capJob{held(1, "w1", 9), held(2, "w2", aheadUnknown)},
			wanted: asker, ahead: 2, stop: []int64{2},
		},
		{
			name:   "two stops where one does not make the room, the deepest first",
			nodes:  []capNode{node("w1", 2*cost)},
			jobs:   []capJob{held(1, "w1", 9), held(2, "w1", 7)},
			wanted: capJob{Cost: 2 * cost, Spec: "asker", Helper: true}, ahead: 2, stop: []int64{1, 2},
		},
		{
			name:   "a helper stopped for room on a worker the asker is barred from is spared",
			nodes:  []capNode{node("w1", cost), node("w2", cost)},
			jobs:   []capJob{held(1, "w1", 9), held(2, "w2", 8)},
			wanted: asker, barred: map[string]bool{"w1": true}, ahead: 2, stop: []int64{2},
		},
		{
			name:   "a queued helper holds a room too, and gives it up as a running one does",
			nodes:  []capNode{node("w1", cost), node("w2", cost)},
			jobs:   []capJob{{ID: 5, Cost: cost, Spec: "film-w1", Helper: true, Ahead: 9}, held(2, "w2", 7)},
			wanted: asker, ahead: 2, stop: []int64{5},
		},
		{
			name:   "a viewer's own job is not given up: where only helpers of viewers within a margin stand, no room is made",
			nodes:  []capNode{node("w1", cost), node("w2", cost)},
			jobs:   []capJob{viewer("w1", cost), held(2, "w2", 5)},
			wanted: asker, ahead: 2,
		},
		{
			name:   "no helper a margin deeper than the asker",
			nodes:  []capNode{node("w1", cost), node("w2", cost)},
			jobs:   []capJob{held(1, "w1", 5), held(2, "w2", 4)},
			wanted: asker, ahead: 2,
		},
		{
			name:   "a helper kept for a viewer near the end of its film stays",
			nodes:  []capNode{node("w1", cost), node("w2", cost)},
			jobs:   []capJob{{ID: 1, Worker: "w1", Cost: cost, Spec: "film-w1", Helper: true, Ahead: 9, Kept: true}, held(2, "w2", 3)},
			wanted: asker, ahead: 2,
		},
		{
			name:   "an asker whose film ahead is not known takes no helper's room",
			nodes:  []capNode{node("w1", cost), node("w2", cost)},
			jobs:   []capJob{held(1, "w1", 9), held(2, "w2", 9)},
			wanted: asker, ahead: aheadUnknown,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stop, used, ok := displace(tc.nodes, tc.jobs, tc.wanted, tc.barred, tc.ahead)
			if ok != (tc.stop != nil) {
				t.Fatalf("displace = %v, %v, %v, want room made: %v", stop, used, ok, tc.stop != nil)
			}
			if !slices.Equal(stop, tc.stop) {
				t.Errorf("stopped %v, want %v", stop, tc.stop)
			}
		})
	}
}
