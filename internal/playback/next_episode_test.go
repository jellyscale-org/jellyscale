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

func TestEnqueueNextEpisodeSafeWhenDisabledOrFull(t *testing.T) {
	var nilSvc *Service
	nilSvc.enqueueNextEpisode(nextEpisodeRequest{profileID: uuid.NewString(), titleID: uuid.NewString()})

	svc := &Service{}
	svc.enqueueNextEpisode(nextEpisodeRequest{profileID: uuid.NewString(), titleID: uuid.NewString()})
	svc.Close(context.Background())

	// Calling enqueue after Close must be a silent no-op without panicking.
	svc.enqueueNextEpisode(nextEpisodeRequest{profileID: uuid.NewString(), titleID: uuid.NewString()})
}
