package collection

import (
	"encoding/json"
	"slices"
	"testing"

	"jellyscale/internal/media"
	"jellyscale/internal/watch"
)

func TestClassifyBackfillLocations(t *testing.T) {
	locations := []Location{
		{
			Name:    "local",
			Kind:    "disk",
			Path:    "/media/local",
			ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
		},
		{
			Name:    "nas",
			Kind:    "disk",
			Path:    "/media/nas",
			ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: false, FSType: "nfs"} },
		},
		{
			Name: "s3auto",
			Kind: "s3",
		},
		{
			Name:             "s3on",
			Kind:             "s3",
			PrepareSubtitles: SubtitlePrepOn,
		},
		{
			Name:             "off",
			Kind:             "disk",
			Path:             "/media/off",
			PrepareSubtitles: SubtitlePrepOff,
			ProbeFS:          func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
		},
	}

	got := classifyBackfillLocations(locations)
	if want := []string{"local", "s3on"}; !slices.Equal(got.nonNASEmbedded, want) {
		t.Fatalf("nonNASEmbedded = %v, want %v", got.nonNASEmbedded, want)
	}
	if want := []string{"nas"}; !slices.Equal(got.nasEmbedded, want) {
		t.Fatalf("nasEmbedded = %v, want %v", got.nasEmbedded, want)
	}
	if want := []string{"local", "nas", "s3auto", "s3on"}; !slices.Equal(got.beside, want) {
		t.Fatalf("beside = %v, want %v", got.beside, want)
	}
	if !got.anyEnabled() {
		t.Fatal("expected anyEnabled() = true")
	}
	if classifyBackfillLocations(locations[4:]).anyEnabled() {
		t.Fatal("expected anyEnabled() = false when all locations are off")
	}
}

func TestBackfillCursorCloneIsolatesNASMap(t *testing.T) {
	orig := backfillCursor{
		embeddedAfter:     "id-1",
		besideAfterSource: "src-1",
		besideAfterKey:    "k-1",
	}
	orig.setEmbeddedAfter("nas1", true, "nas-id-1")
	cloned := orig.clone()
	cloned.setEmbeddedAfter("nas1", true, "nas-id-2")
	cloned.setEmbeddedAfter("nas2", true, "nas-id-3")
	cloned.embeddedAfter = "id-2"

	if got := orig.getEmbeddedAfter("nas1", true); got != "nas-id-1" {
		t.Fatalf("orig nas1 cursor mutated to %q, want nas-id-1", got)
	}
	if got := orig.getEmbeddedAfter("nas2", true); got != "" {
		t.Fatalf("orig nas2 cursor mutated to %q, want empty", got)
	}
	if orig.embeddedAfter != "id-1" {
		t.Fatalf("orig embeddedAfter mutated to %q, want id-1", orig.embeddedAfter)
	}
}

func TestBesideSubtitleKey(t *testing.T) {
	validTracks, err := json.Marshal(media.Reading{
		Tracks: []media.Track{{
			Index:       0,
			Kind:        "subtitle",
			Codec:       "subrip",
			Language:    "eng",
			Text:        true,
			Beside:      true,
			Key:         "harbor.eng.srt",
			Version:     "v1",
			Fingerprint: "fp-v1",
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	key, idx, ok, corrupt := besideSubtitleKey("local", "src-1", "etag-1", []int32{1025}, validTracks)
	if !ok || corrupt || idx != 1025 || key == "" {
		t.Fatalf("valid besideSubtitleKey = (%q, %d, %v, %v), want ok with idx 1025", key, idx, ok, corrupt)
	}

	unreadableTracks, err := json.Marshal(media.Reading{
		Tracks: []media.Track{{
			Index:      0,
			Kind:       "subtitle",
			Text:       true,
			Beside:     true,
			Unreadable: true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok, corrupt := besideSubtitleKey("local", "src-1", "etag-1", []int32{1025}, unreadableTracks); ok || corrupt {
		t.Fatalf("unreadable beside track got ok=%v corrupt=%v, want false, false", ok, corrupt)
	}

	imageTracks, err := json.Marshal(media.Reading{
		Tracks: []media.Track{{
			Index:  0,
			Kind:   "subtitle",
			Image:  true,
			Beside: true,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, ok, corrupt := besideSubtitleKey("local", "src-1", "etag-1", []int32{1025}, imageTracks); ok || corrupt {
		t.Fatalf("image beside track got ok=%v corrupt=%v, want false, false", ok, corrupt)
	}

	if _, _, ok, corrupt := besideSubtitleKey("local", "src-1", "etag-1", nil, validTracks); ok || corrupt {
		t.Fatalf("empty numbers got ok=%v corrupt=%v, want false, false", ok, corrupt)
	}
	if _, _, ok, corrupt := besideSubtitleKey("local", "src-1", "etag-1", []int32{1025}, []byte("{bad")); ok || !corrupt {
		t.Fatalf("corrupt JSON got ok=%v corrupt=%v, want false, true", ok, corrupt)
	}
}
