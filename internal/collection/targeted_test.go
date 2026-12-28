package collection

import (
	"slices"
	"testing"
	"time"

	"jellyscale/internal/store"
)

func TestNormalizeHintFolder(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"", "", true},
		{".", "", true},
		{"/", "", true},
		{"./", "", true},
		{"Films/Cobalt Lantern (2024)", "Films/Cobalt Lantern (2024)", true},
		{"/Films/Cobalt Lantern (2024)/", "Films/Cobalt Lantern (2024)", true},
		{"Films/./Cobalt Lantern (2024)", "Films/Cobalt Lantern (2024)", true},
		{"Films/Cobalt Lantern (2024)/BDMV", "Films/Cobalt Lantern (2024)", true},
		{"Films/Cobalt Lantern (2024)/BDMV/STREAM", "Films/Cobalt Lantern (2024)", true},
		{"Films/Cobalt Lantern (2024)/bdmv/stream", "Films/Cobalt Lantern (2024)", true},
		{"Films/Cobalt Lantern (2024)/VIDEO_TS", "Films/Cobalt Lantern (2024)", true},
		{"Films/Cobalt Lantern (2024)/video_ts", "Films/Cobalt Lantern (2024)", true},
		{"BDMV/STREAM", "", true},
		{"Films/Cobalt Lantern (2024)/Extras", "Films/Cobalt Lantern (2024)", true},
		{"Films/Cobalt Lantern (2024)/Trailers", "Films/Cobalt Lantern (2024)", true},
		{"Films/Cobalt Lantern (2024)/Sample", "Films/Cobalt Lantern (2024)", true},
		{"Films/Cobalt Lantern (2024)/Extras/Behind the Scenes", "Films/Cobalt Lantern (2024)", true},
		{"Shows/Harbor Glass/Extras", "Shows/Harbor Glass", true},
		{"Shows/Harbor Glass/Season 01/Extras", "Shows/Harbor Glass/Season 01", true},
		{"Extras", "Extras", true},
		{"Extras/Bonus", "Extras/Bonus", true},
		{"..", "", false},
		{"../outside", "", false},
		{"Films/../../outside", "", false},
		{"Films/bad\x00name", "", false},
		{"Films/\xffbad", "", false},
	}
	for _, tc := range cases {
		got, ok := normalizeHintFolder(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("normalizeHintFolder(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestEscapeLike(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"Films/Plain", "Films/Plain"},
		{"Shows/My_Show", `Shows/My\_Show`},
		{"Films/100%", `Films/100\%`},
		{`Films/a\b_c%d`, `Films/a\\b\_c\%d`},
	}
	for _, tc := range cases {
		if got := escapeLike(tc.in); got != tc.want {
			t.Errorf("escapeLike(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestStabilitySnapshotAndCheck(t *testing.T) {
	objects := []store.Object{
		{Key: "Films/Cobalt Lantern (2024)/Cobalt Lantern (2024).mkv", Size: 1000, ETag: "e1"},
		{Key: "Films/Cobalt Lantern (2024)/Cobalt Lantern (2024).en.srt", Size: 120, ETag: "s1"},
		{Key: "Films/Cobalt Lantern (2024)/poster.jpg", Size: 500, ETag: "p1"},
		{Key: "Films/Cobalt Lantern (2024)/.hidden.mkv", Size: 999, ETag: "h1"},
		{Key: "Films/Cobalt Lantern (2024)/copy.mkv.part", Size: 400, ETag: "t1"},
		{Key: "Films/Cobalt Lantern (2024)/copy.mkv.tmp", Size: 400, ETag: "t2"},
		{Key: "Films/Cobalt Lantern (2024)/copy.mkv.!qB", Size: 400, ETag: "t3"},
		{Key: "Films/Cobalt Lantern (2024)/copy.mkv.crdownload", Size: 400, ETag: "t4"},
		{Key: "Films/Cobalt Lantern (2024)/copy.mkv.partial~", Size: 400, ETag: "t5"},
	}
	snap := stabilitySnapshot(objects)
	if len(snap) != 3 {
		t.Fatalf("stabilitySnapshot kept %d entries (%v), want 3 media-relevant non-dot files", len(snap), snap)
	}
	if !snapshotStable(snap, snap) {
		t.Fatal("identical non-empty snapshot should be stable")
	}
	if snapshotStable(nil, snap) {
		t.Fatal("nil previous snapshot must not be stable")
	}
	if snapshotStable(snap, nil) {
		t.Fatal("empty current snapshot must not be stable")
	}

	grown := map[string]observedFile{}
	for k, v := range snap {
		grown[k] = v
	}
	grown["Films/Cobalt Lantern (2024)/Cobalt Lantern (2024).mkv"] = observedFile{Size: 2000, ETag: "e1"}
	if snapshotStable(snap, grown) {
		t.Fatal("size change must not be stable")
	}

	retouched := map[string]observedFile{}
	for k, v := range snap {
		retouched[k] = v
	}
	retouched["Films/Cobalt Lantern (2024)/Cobalt Lantern (2024).mkv"] = observedFile{Size: 1000, ETag: "e2"}
	if snapshotStable(snap, retouched) {
		t.Fatal("ETag change must not be stable")
	}

	added := map[string]observedFile{}
	for k, v := range snap {
		added[k] = v
	}
	added["Films/Cobalt Lantern (2024)/Cobalt Lantern (2024).es.srt"] = observedFile{Size: 80, ETag: "s2"}
	if snapshotStable(snap, added) {
		t.Fatal("newly appeared file must not be stable")
	}

	emptyFile := map[string]observedFile{
		"Films/Cobalt Lantern (2024)/Cobalt Lantern (2024).mkv": {Size: 0, ETag: "e0"},
	}
	if snapshotStable(emptyFile, emptyFile) {
		t.Fatal("zero-size file must not be stable")
	}
}

func TestStabilityBackoffSchedule(t *testing.T) {
	scanner := &Scanner{}
	got := []time.Duration{
		scanner.stabilityBackoff(0),
		scanner.stabilityBackoff(1),
		scanner.stabilityBackoff(2),
		scanner.stabilityBackoff(3),
		scanner.stabilityBackoff(10),
	}
	want := []time.Duration{1500 * time.Millisecond, 5 * time.Second, 15 * time.Second, 30 * time.Second, 30 * time.Second}
	if !slices.Equal(got, want) {
		t.Fatalf("stabilityBackoff = %v, want %v", got, want)
	}
}

func TestFilterRootOnly(t *testing.T) {
	objs := []store.Object{
		{Key: "Root Film (2024).mkv", Size: 100},
		{Key: "poster.png", Size: 50},
		{Key: "Sub/Nested Film (2024).mkv", Size: 200},
	}
	skipped := []store.Skipped{
		{Key: "link", Kind: "link"},
		{Key: "Sub/bad", Kind: "unreadable"},
	}
	gotObjs, gotSkipped := filterRootOnly(objs, skipped)
	if len(gotObjs) != 2 || gotObjs[0].Key != "Root Film (2024).mkv" || gotObjs[1].Key != "poster.png" {
		t.Fatalf("filterRootOnly objects = %v, want only root entries", gotObjs)
	}
	if len(gotSkipped) != 1 || gotSkipped[0].Key != "link" {
		t.Fatalf("filterRootOnly skipped = %v, want only root skipped entries", gotSkipped)
	}
}

func TestNilHubSafety(t *testing.T) {
	var hub *Hub
	ch, stop := hub.Subscribe(HintNotify)
	if ch != nil {
		t.Fatal("nil Hub Subscribe should return nil channel")
	}
	stop()
	hub.fire(HintNotify)
}
