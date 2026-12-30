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
	if want := []string{"local", "nas", "s3on"}; !slices.Equal(got.embedded, want) {
		t.Fatalf("embedded = %v, want %v", got.embedded, want)
	}
	if want := []string{"nas"}; !slices.Equal(got.nasEmbedded, want) {
		t.Fatalf("nasEmbedded = %v, want %v", got.nasEmbedded, want)
	}
	if want := []string{"local", "nas", "s3auto", "s3on"}; !slices.Equal(got.beside, want) {
		t.Fatalf("beside = %v, want %v", got.beside, want)
	}
	if want := []string{"local", "s3on"}; !slices.Equal(got.activeEmbedded(true), want) {
		t.Fatalf("activeEmbedded(true) = %v, want %v", got.activeEmbedded(true), want)
	}
	if want := []string{"local", "nas", "s3on"}; !slices.Equal(got.activeEmbedded(false), want) {
		t.Fatalf("activeEmbedded(false) = %v, want %v", got.activeEmbedded(false), want)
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
	key, idx, ok := besideSubtitleKey("local", "src-1", "etag-1", []int32{1025}, validTracks)
	if !ok || idx != 1025 || key == "" {
		t.Fatalf("valid besideSubtitleKey = (%q, %d, %v), want ok with idx 1025", key, idx, ok)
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
	if _, _, ok := besideSubtitleKey("local", "src-1", "etag-1", []int32{1025}, unreadableTracks); ok {
		t.Fatal("expected unreadable beside track to be skipped")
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
	if _, _, ok := besideSubtitleKey("local", "src-1", "etag-1", []int32{1025}, imageTracks); ok {
		t.Fatal("expected beside image track to be skipped")
	}

	if _, _, ok := besideSubtitleKey("local", "src-1", "etag-1", nil, validTracks); ok {
		t.Fatal("expected empty numbers slice to be skipped")
	}
	if _, _, ok := besideSubtitleKey("local", "src-1", "etag-1", []int32{1025}, []byte("{bad")); ok {
		t.Fatal("expected corrupt JSON to be skipped")
	}
}
