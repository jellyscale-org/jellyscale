package collection

import (
	"context"
	"testing"

	"jellyscale/internal/store"
)

// answers is a location that answers a Stat and a Holds as it is told.
type answers struct {
	store.Store
	stat  error
	holds bool
	asked error
}

func (a answers) Stat(context.Context, string) (store.Object, error) { return store.Object{}, a.stat }
func (a answers) Holds(context.Context) (bool, error)                { return a.holds, a.asked }

// Only a definite "no such file" in a location that holds others is a missing
// file. Everything else returns before the database is touched.
func TestNothingIsRecordedWithoutADefiniteAnswer(t *testing.T) {
	for _, each := range []struct {
		name  string
		files answers
	}{
		{"the file is there", answers{holds: true}},
		{"storage that does not answer", answers{stat: store.ErrUnreachable, holds: true}},
		{"storage that is slow", answers{stat: store.ErrTimeout, holds: true}},
		{"storage that refuses", answers{stat: store.ErrRefused, holds: true}},
		{"a location that lists nothing", answers{stat: store.ErrNotFound}},
		{"a location that cannot be listed", answers{stat: store.ErrNotFound, holds: true, asked: store.ErrTimeout}},
		{"a look that was given up", answers{stat: context.DeadlineExceeded, holds: true}},
	} {
		if RecordIfGone(context.Background(), nil, each.files, "films", "a.mkv", "token") {
			t.Errorf("%s: recorded", each.name)
		}
	}
}

func TestLooksInFlightOnOneLocationAreBounded(t *testing.T) {
	looker := &Looker{}
	for range looksPerLocation {
		if !looker.take("slow") {
			t.Fatal("a look within the bound was refused")
		}
	}
	if looker.take("slow") {
		t.Fatal("a look past the bound was started")
	}
	if !looker.take("other") {
		t.Fatal("slow storage stopped the looks at another location")
	}
	looker.release("slow")
	if !looker.take("slow") {
		t.Fatal("a look that ended freed no room")
	}
}
