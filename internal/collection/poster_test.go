package collection

import "testing"

// A picture's address is of its version alone: that it is kept immutable, or where, never
// changes a link already given out, and a changed version always does.
func TestAPictureIsAddressedByItsVersionAlone(t *testing.T) {
	beside := PictureFile{Location: "films", Key: "a/poster.jpg", Version: "v1"}
	kept := PictureFile{Location: "made", Key: "metadata/posters/b/v1.png", Version: "v1", Immutable: true}
	if beside.Digest() == "" || beside.Digest() != kept.Digest() {
		t.Errorf("one version has addresses %q and %q, want the same", beside.Digest(), kept.Digest())
	}
	changed := beside
	changed.Version = "v2"
	if changed.Digest() == beside.Digest() {
		t.Errorf("a changed version keeps its address %q", beside.Digest())
	}
	if none := (PictureFile{Version: "v1", Immutable: true}).Digest(); none != "" {
		t.Errorf("a picture with no key has address %q, want none", none)
	}
}
