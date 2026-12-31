package finding

import (
	"testing"

	"jellyscale/internal/collection"
)

func TestProviderSetFillPrecedence(t *testing.T) {
	ownPoster := collection.PictureFile{Location: "films", Key: "own/poster.jpg", Version: "own-poster"}
	ownWide := collection.WidePicture{
		PictureFile: collection.PictureFile{Location: "films", Key: "own/landscape.jpg", Version: "own-wide"},
		Width:       1920, Height: 1080, Lettering: true,
	}
	chosenPoster := collection.PictureFile{Location: "made", Key: "metadata/posters/id/sha.png", Version: "chosen-poster", Immutable: true}
	chosenWide := collection.WidePicture{
		PictureFile: collection.PictureFile{Location: "made", Key: "metadata/backdrops/id/sha.png", Version: "chosen-wide", Immutable: true},
		Width:       1280, Height: 720, Lettering: false,
	}

	tests := []struct {
		name       string
		set        providerSet
		poster     collection.PictureFile
		wide       collection.WidePicture
		wantPoster collection.PictureFile
		wantWide   collection.WidePicture
	}{
		{
			name:       "automatic prefers local when both present",
			set:        providerSet{chosenByHand: false, poster: chosenPoster, wide: chosenWide},
			poster:     ownPoster,
			wide:       ownWide,
			wantPoster: ownPoster,
			wantWide:   ownWide,
		},
		{
			name:       "automatic fills only missing local kind",
			set:        providerSet{chosenByHand: false, poster: chosenPoster, wide: chosenWide},
			poster:     ownPoster,
			wantPoster: ownPoster,
			wantWide:   chosenWide,
		},
		{
			name:       "automatic fills both when no local pictures exist",
			set:        providerSet{chosenByHand: false, poster: chosenPoster, wide: chosenWide},
			wantPoster: chosenPoster,
			wantWide:   chosenWide,
		},
		{
			name:       "manual overrides both local pictures",
			set:        providerSet{chosenByHand: true, poster: chosenPoster, wide: chosenWide},
			poster:     ownPoster,
			wide:       ownWide,
			wantPoster: chosenPoster,
			wantWide:   chosenWide,
		},
		{
			name:       "manual omits missing wide instead of keeping local wide",
			set:        providerSet{chosenByHand: true, poster: chosenPoster},
			poster:     ownPoster,
			wide:       ownWide,
			wantPoster: chosenPoster,
			wantWide:   collection.WidePicture{},
		},
		{
			name:       "manual omits missing poster instead of keeping local poster",
			set:        providerSet{chosenByHand: true, wide: chosenWide},
			poster:     ownPoster,
			wide:       ownWide,
			wantPoster: collection.PictureFile{},
			wantWide:   chosenWide,
		},
		{
			name:       "manual with no provider pictures clears both local pictures",
			set:        providerSet{chosenByHand: true},
			poster:     ownPoster,
			wide:       ownWide,
			wantPoster: collection.PictureFile{},
			wantWide:   collection.WidePicture{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotPoster := tc.poster
			gotWide := tc.wide
			tc.set.fill(&gotPoster, &gotWide)
			if gotPoster != tc.wantPoster {
				t.Errorf("poster = %+v, want %+v", gotPoster, tc.wantPoster)
			}
			if gotWide != tc.wantWide {
				t.Errorf("wide = %+v, want %+v", gotWide, tc.wantWide)
			}
		})
	}
}
