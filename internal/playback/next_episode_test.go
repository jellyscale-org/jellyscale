package playback

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
)

func TestNextEpisodeRequestOfPrecedence(t *testing.T) {
	subID := "sub-fre"
	audioID := "aud-jpn"
	who := Who{ProfileID: uuid.NewString()}
	ver := collection.Version{
		ID: uuid.NewString(),
		Tracks: []collection.Track{
			{ID: "aud-eng", Kind: "audio", Language: "eng"},
			{ID: audioID, Kind: "audio", Language: "jpn"},
			{ID: subID, Kind: "subtitle", Language: "fre", Commentary: true, Title: "Director commentary"},
		},
	}

	// Explicit picks win over soft hints.
	got := nextEpisodeRequestOf(who, Request{
		TitleID:                   uuid.NewString(),
		AudioTrackID:              &audioID,
		SubtitleTrackID:           &subID,
		PreferredAudioLanguage:    "eng",
		PreferredSubtitleLanguage: "spa",
	}, candidate{
		version: ver,
		picks: trackPicks{
			audio:    ver.Tracks[1],
			subtitle: ver.Tracks[2],
		},
	})
	if got.audioLang != "jpn" {
		t.Fatalf("audioLang = %q, want explicit pick jpn", got.audioLang)
	}
	if !got.subtitlesDecided || !got.subtitlesWanted || got.subtitleLang != "fre" || !got.allowCommentary {
		t.Fatalf("unexpected subtitle state: %+v", got)
	}

	// Unmatched soft hint preserves requested hint rather than falling back to default track.
	hinted := nextEpisodeRequestOf(who, Request{
		TitleID:                   uuid.NewString(),
		PreferredAudioLanguage:    "deu",
		PreferredSubtitleLanguage: "spa",
	}, candidate{
		version:    ver,
		conversion: &conversion{soundID: "aud-eng"},
	})
	if hinted.audioLang != "deu" {
		t.Fatalf("audioLang = %q, want requested hint deu", hinted.audioLang)
	}
	if !hinted.subtitlesDecided || !hinted.subtitlesWanted || hinted.subtitleLang != "spa" || hinted.allowCommentary {
		t.Fatalf("unexpected hinted subtitle state: %+v", hinted)
	}

	// Regional PreferredAudioLanguage hint is preserved when the matched track
	// carries only a generic base language tag.
	regional := nextEpisodeRequestOf(who, Request{
		TitleID:                uuid.NewString(),
		PreferredAudioLanguage: "pt-BR",
	}, candidate{
		version:   ver,
		hintAudio: true,
		picks: trackPicks{
			audio: collection.Track{ID: "aud-pt", Kind: "audio", Language: "pt"},
		},
	})
	if regional.audioLang != "pt-BR" {
		t.Fatalf("regional audioLang = %q, want preserved pt-BR", regional.audioLang)
	}

	// No explicit pick or hint leaves subtitles undecided so profile preferences govern.
	undecided := nextEpisodeRequestOf(who, Request{TitleID: uuid.NewString()}, candidate{
		version:    ver,
		conversion: &conversion{soundID: "aud-eng"},
	})
	if undecided.audioLang != "" || undecided.subtitlesDecided {
		t.Fatalf("unexpected undecided state: %+v", undecided)
	}
}

func TestNextEpisodeRequestFromPlan(t *testing.T) {
	subID := "sub-1"
	planRaw, err := json.Marshal(Plan{
		SelectedSubtitleTrackID: subID,
		Escalation: &EscalationContext{
			PreferredAudioLanguage:    "jpn",
			PreferredSubtitleLanguage: "eng",
			SubtitleTrackID:           &subID,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := nextEpisodeRequestFromPlan(uuid.NewString(), uuid.NewString(), uuid.NewString(), planRaw, "aud-2")
	if got.activeAudioID != "aud-2" || got.activeSubtitleID != subID || !got.subtitlesDecided || !got.subtitlesWanted {
		t.Fatalf("unexpected plan-derived request: %+v", got)
	}
	if got.audioLang != "jpn" {
		t.Fatalf("audioLang = %q, want jpn", got.audioLang)
	}
}

func TestMatchVersionTracksFindsDerivedSubtitle(t *testing.T) {
	sourcePGS := collection.Track{
		ID:       "sub-pgs-eng",
		Kind:     "subtitle",
		Codec:    "hdmv_pgs_subtitle",
		Image:    true,
		Language: "eng",
		Title:    "English PGS",
	}
	derived, ok := collection.DerivedTrack(sourcePGS)
	if !ok {
		t.Fatal("DerivedTrack returned false for eligible English PGS track")
	}
	versions := []collection.Version{{
		ID: "ver-1",
		Tracks: []collection.Track{
			{ID: "aud-jpn", Kind: "audio", Language: "jpn"},
			sourcePGS,
		},
	}}

	aud, sub, err := matchVersionTracks(versions, "ver-1", "aud-jpn", derived.ID)
	if err != nil {
		t.Fatalf("matchVersionTracks: %v", err)
	}
	if aud == nil || aud.Language != "jpn" {
		t.Fatalf("audio = %+v, want jpn", aud)
	}
	if sub == nil || sub.ID != derived.ID || sub.Language != "eng" {
		t.Fatalf("subtitle = %+v, want derived track %s (eng)", sub, derived.ID)
	}
}

func TestEnqueueNextEpisodeSafeWhenDisabledOrFull(t *testing.T) {
	var nilSvc *Service
	nilSvc.enqueueNextEpisode(nextEpisodeRequest{profileID: uuid.NewString(), titleID: uuid.NewString()})

	svc := &Service{}
	svc.enqueueNextEpisode(nextEpisodeRequest{profileID: uuid.NewString(), titleID: uuid.NewString()})
	svc.Close(context.Background())

	// Calling enqueue after Close must be a silent no-op without panicking.
	svc.enqueueNextEpisode(nextEpisodeRequest{profileID: uuid.NewString(), titleID: uuid.NewString()})
}
