package collection

import (
	"testing"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/watch"
)

func TestLocationStorageClassAndSubtitlePrepPolicy(t *testing.T) {
	tests := []struct {
		name         string
		loc          Location
		wantClass    string
		wantEmbedded bool
		wantBeside   bool
	}{
		{
			name:         "s3 auto skips full-file embedded prep",
			loc:          Location{Kind: "s3"},
			wantClass:    StorageS3,
			wantEmbedded: false,
			wantBeside:   true,
		},
		{
			name:         "s3 on opts into embedded prep",
			loc:          Location{Kind: "s3", PrepareSubtitles: SubtitlePrepOn},
			wantClass:    StorageS3,
			wantEmbedded: true,
			wantBeside:   true,
		},
		{
			name:         "s3 off disables all proactive prep",
			loc:          Location{Kind: "s3", PrepareSubtitles: SubtitlePrepOff},
			wantClass:    StorageS3,
			wantEmbedded: false,
			wantBeside:   false,
		},
		{
			name: "local ext4 auto enables embedded and beside",
			loc: Location{
				Kind:    "disk",
				Path:    "/media/local",
				ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
			},
			wantClass:    StorageLocal,
			wantEmbedded: true,
			wantBeside:   true,
		},
		{
			name: "nfs mount classifies as nas with auto enabled",
			loc: Location{
				Kind:    "disk",
				Path:    "/media/nas",
				ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: false, FSType: "nfs"} },
			},
			wantClass:    StorageNAS,
			wantEmbedded: true,
			wantBeside:   true,
		},
		{
			name: "cifs mount classifies as nas",
			loc: Location{
				Kind:    "disk",
				Path:    "/media/smb",
				ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: false, FSType: "cifs"} },
			},
			wantClass:    StorageNAS,
			wantEmbedded: true,
			wantBeside:   true,
		},
		{
			name: "fuse mount classifies as nas",
			loc: Location{
				Kind:    "disk",
				Path:    "/media/fuse",
				ProbeFS: func(string) watch.Capability { return watch.Capability{Watchable: false, FSType: "fuse"} },
			},
			wantClass:    StorageNAS,
			wantEmbedded: true,
			wantBeside:   true,
		},
		{
			name: "local disk off disables all proactive prep",
			loc: Location{
				Kind:             "disk",
				Path:             "/media/local",
				PrepareSubtitles: SubtitlePrepOff,
				ProbeFS:          func(string) watch.Capability { return watch.Capability{Watchable: true, FSType: "ext4"} },
			},
			wantClass:    StorageLocal,
			wantEmbedded: false,
			wantBeside:   false,
		},
		{
			name:         "disk with empty path defaults to local",
			loc:          Location{Kind: "disk"},
			wantClass:    StorageLocal,
			wantEmbedded: true,
			wantBeside:   true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.loc.StorageClass(); got != tc.wantClass {
				t.Errorf("StorageClass() = %q, want %q", got, tc.wantClass)
			}
			embedded, beside := tc.loc.SubtitlePrepPolicy()
			if embedded != tc.wantEmbedded || beside != tc.wantBeside {
				t.Errorf("SubtitlePrepPolicy() = (%v, %v), want (%v, %v)", embedded, beside, tc.wantEmbedded, tc.wantBeside)
			}
		})
	}
}

func TestFirstEmbeddedTextIndex(t *testing.T) {
	reading := media.Reading{
		Tracks: []media.Track{
			{Index: 1, Kind: "audio", Codec: "aac"},
			{Index: 2, Kind: "subtitle", Text: true, Beside: true},
			{Index: 3, Kind: "subtitle", Text: true, Unreadable: true},
			{Index: 4, Kind: "subtitle", Image: true},
			{Index: 5, Kind: "subtitle", Text: true},
			{Index: 6, Kind: "subtitle", Text: true},
		},
	}
	if got := firstEmbeddedTextIndex(reading); got != 5 {
		t.Fatalf("firstEmbeddedTextIndex() = %d, want 5", got)
	}
	if got := firstEmbeddedTextIndex(media.Reading{}); got != -1 {
		t.Fatalf("empty reading firstEmbeddedTextIndex() = %d, want -1", got)
	}
}

func TestNeedsProactiveImages(t *testing.T) {
	indexedCues := library.ImageCues{
		2: {Codec: "pgs", Points: [][4]int64{{10_000_000, 100, 16, 0}}},
	}
	cases := []struct {
		name           string
		container      string
		tracks         []media.Track
		cues           library.ImageCues
		preferred      []string
		includeDefault bool
		want           bool
	}{
		{
			name:      "indexed mkv bitmap track is skipped even when forced and default",
			container: "mkv",
			tracks: []media.Track{
				{Index: 2, Kind: "subtitle", Image: true, Forced: true, Default: true, Language: "eng"},
			},
			cues:           indexedCues,
			includeDefault: true,
			want:           false,
		},
		{
			name:      "cue-less forced bitmap track qualifies",
			container: "mkv",
			tracks: []media.Track{
				{Index: 3, Kind: "subtitle", Image: true, Forced: true, Language: "spa"},
			},
			cues:      library.ImageCues{},
			preferred: []string{"eng"},
			want:      true,
		},
		{
			name:      "cue-less title-forced bitmap track qualifies",
			container: "mpegts",
			tracks: []media.Track{
				{Index: 3, Kind: "subtitle", Image: true, Title: "Forced"},
			},
			includeDefault: true,
			want:           true,
		},
		{
			name:      "cue-less sdh bitmap track qualifies with preferred languages",
			container: "mpegts",
			tracks: []media.Track{
				{Index: 3, Kind: "subtitle", Image: true, HearingImpaired: true, Language: "fra"},
			},
			preferred: []string{"eng"},
			want:      true,
		},
		{
			name:      "cue-less sdh-from-title bitmap track qualifies",
			container: "mkv",
			tracks: []media.Track{
				{Index: 3, Kind: "subtitle", Image: true, HearingImpairedFromTitle: true, Title: "English (SDH)"},
			},
			cues:           library.ImageCues{},
			includeDefault: true,
			want:           true,
		},
		{
			name:      "cue-less default bitmap track qualifies when includeDefault is true",
			container: "mkv",
			tracks: []media.Track{
				{Index: 3, Kind: "subtitle", Image: true, Default: true, Language: "jpn"},
			},
			cues:           library.ImageCues{},
			includeDefault: true,
			want:           true,
		},
		{
			name:      "cue-less non-preferred default bitmap track skipped when all active profiles set preferred language",
			container: "mkv",
			tracks: []media.Track{
				{Index: 3, Kind: "subtitle", Image: true, Default: true, Language: "jpn"},
			},
			cues:           library.ImageCues{},
			preferred:      []string{"en"},
			includeDefault: false,
			want:           false,
		},
		{
			name:      "cue-less default bitmap track kept when mixed profiles include one without preferred language",
			container: "mkv",
			tracks: []media.Track{
				{Index: 3, Kind: "subtitle", Image: true, Default: true, Language: "jpn"},
			},
			cues:           library.ImageCues{},
			preferred:      []string{"en"},
			includeDefault: true,
			want:           true,
		},
		{
			name:      "cue-less preferred language bitmap track qualifies on base match",
			container: "mkv",
			tracks: []media.Track{
				{Index: 3, Kind: "subtitle", Image: true, Language: "por-BR"},
			},
			cues:      library.ImageCues{},
			preferred: []string{"pt"},
			want:      true,
		},
		{
			name:      "plain non-default non-preferred cue-less bitmap track skipped",
			container: "mkv",
			tracks: []media.Track{
				{Index: 3, Kind: "subtitle", Image: true, Language: "deu", Title: "Commentary"},
			},
			cues:           library.ImageCues{},
			includeDefault: true,
			want:           false,
		},
		{
			name:      "unreadable, beside, and fingerprinted bitmap tracks skipped",
			container: "mpegts",
			tracks: []media.Track{
				{Index: 2, Kind: "subtitle", Image: true, Default: true, Unreadable: true},
				{Index: 3, Kind: "subtitle", Image: true, Default: true, Beside: true},
				{Index: 4, Kind: "subtitle", Image: true, Default: true, Fingerprint: "abc"},
			},
			includeDefault: true,
			want:           false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := needsProactiveImages(tc.container, media.Reading{Tracks: tc.tracks}, tc.cues, tc.preferred, tc.includeDefault)
			if got != tc.want {
				t.Errorf("needsProactiveImages() = %v, want %v", got, tc.want)
			}
		})
	}
}
