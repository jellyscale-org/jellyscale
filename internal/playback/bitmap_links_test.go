package playback

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/transcode"
)

// bitmapLink is a link of the film of pictureFixture whose plan gives the picture
// subtitles as cues, with Making available unless a check leaves it out.
func bitmapLink(revision int, listed []string, cues map[string]int, making *transcode.Jobs) (*Service, Link) {
	return &Service{Making: making}, Link{
		TitleID: "title",
		Plan: Plan{
			Revision:       revision,
			CopyID:         "copy",
			Token:          "token",
			Bitmap:         cues,
			SubtitleTracks: listed,
		},
	}
}

// A manifest or pack is served only for a track the playback lists and the plan
// gives as cues: a malformed id or one the playback does not list is not found,
// a listed one the plan does not give as cues is unavailable, and an older plan
// or a role with no Making does not offer them.
func TestABitmapCueLinkAnswersWhatThePlanOffers(t *testing.T) {
	cues := map[string]int{"list.2": 3}
	listed := []string{"list.1", "list.2"}
	for _, test := range []struct {
		name     string
		trackID  string
		revision int
		listed   []string
		cues     map[string]int
		making   *transcode.Jobs
		want     error
		stream   int
	}{
		{"a malformed id", "not-a-track-id", bitmapPlanRevision, listed, cues, &transcode.Jobs{}, TrackNotFound, 0},
		{"a plan from before bitmap cues", "list.2", bitmapPlanRevision - 1, listed, cues, &transcode.Jobs{}, NotOffered, 0},
		{"a track the playback does not list", "list.3", bitmapPlanRevision, listed, cues, &transcode.Jobs{}, TrackNotFound, 0},
		{"a listed track the plan does not give as cues", "list.1", bitmapPlanRevision, listed, cues, &transcode.Jobs{}, TrackUnavailable, 0},
		{"a listed cue track with no Making", "list.2", bitmapPlanRevision, listed, cues, nil, NotOffered, 0},
		{"a listed cue track", "list.2", bitmapPlanRevision, listed, cues, &transcode.Jobs{}, nil, 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			service, link := bitmapLink(test.revision, test.listed, test.cues, test.making)
			stream, err := service.bitmapStream(link, test.trackID)
			if !errors.Is(err, test.want) || stream != test.stream {
				t.Errorf("bitmapStream(%q) = %d, %v; want %d, %v", test.trackID, stream, err, test.stream, test.want)
			}
		})
	}
}

// What a link is answered when its cues cannot be opened: a track or window that
// cannot be read or does not exist is told so, and anything else is a wait.
func TestABitmapCueRefusalIsAWaitUnlessTheTrackOrWindowSaysOtherwise(t *testing.T) {
	for _, test := range []struct {
		name  string
		cause error
		want  error
	}{
		{"no error", nil, nil},
		{"unreadable", transcode.ErrUnreadable, TrackUnavailable},
		{"no such window", transcode.ErrNoSuchWindow, Invalid},
		{"not read yet", transcode.ErrNotYetRead, SubtitlePending},
		{"no worker", transcode.ErrNoSubtitleWorker, WaitAgain},
		{"job failed", transcode.ErrJobFailed, WaitAgain},
		{"another failure", errors.New("store is away"), WaitAgain},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := bitmapRefusal(context.Background(), test.cause); !errors.Is(got, test.want) {
				t.Errorf("a refusal for %v is %v, want %v", test.cause, got, test.want)
			}
		})
	}
}

// A plan that gives cues records which subtitle tracks the playback lists,
// including one with no cues, so a track it does not list is not found rather
// than unavailable. The plan is revision 9 whenever the app listed cues, even
// when the film has no readable picture subtitle to give.
func TestAPlanOfBitmapCuesRecordsTheSubtitleTracksListed(t *testing.T) {
	request, version, copy := drawing(cuesAndText, "")
	each := assess(request, version, []collection.Copy{copy})
	started := answer(request, each, nil, 0)
	plan := planOf(each, started)
	wantTracks := make([]string, len(started.Subtitles))
	for at, sent := range started.Subtitles {
		wantTracks[at] = sent.TrackID
	}
	if !reflect.DeepEqual(wantTracks, []string{"list.1", "list.2", "list.3", "list.4"}) {
		t.Fatalf("the answer lists subtitle tracks %v, want every subtitle", wantTracks)
	}
	if plan.Revision != bitmapPlanRevision || !reflect.DeepEqual(plan.SubtitleTracks, wantTracks) || !reflect.DeepEqual(plan.Bitmap, cueStreams) {
		t.Errorf("the plan is revision %d with bitmap %v and subtitle tracks %v, want revision %d, %v and %v",
			plan.Revision, plan.Bitmap, plan.SubtitleTracks, bitmapPlanRevision, cueStreams, wantTracks)
	}
	raw, err := json.Marshal(plan)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	if _, listed := fields["subtitleTracks"]; !listed {
		t.Errorf("the stored plan of revision %d has no subtitleTracks field: %s", plan.Revision, raw)
	}

	// The film's only subtitle tracks are text, so the cue map is empty but present.
	textVersion := version
	textVersion.Tracks = slices.DeleteFunc(slices.Clone(version.Tracks), func(track collection.Track) bool { return track.Image })
	textRequest := request
	textRequest.Versions = []collection.Version{textVersion}
	each = assess(textRequest, textVersion, []collection.Copy{copy})
	if each.refusal != "" || each.bitmap == nil || len(each.bitmap) != 0 {
		t.Fatalf("the text-only film is refused %q with bitmap %v, want no refusal and an empty cue map", each.refusal, each.bitmap)
	}
	started = answer(textRequest, each, nil, 0)
	plan = planOf(each, started)
	if plan.Revision != bitmapPlanRevision || plan.Bitmap == nil || len(plan.Bitmap) != 0 || !reflect.DeepEqual(plan.SubtitleTracks, []string{"list.1"}) {
		t.Errorf("the plan is revision %d with bitmap %v and subtitle tracks %v, want revision %d, empty cues and [list.1]",
			plan.Revision, plan.Bitmap, plan.SubtitleTracks, bitmapPlanRevision)
	}

	// Picture subtitles kept in-file on direct play are listed in SubtitleTracks
	// but absent from plan.Bitmap, so cue requests are refused TrackUnavailable.
	nativeReq, nativeVer, nativeCopy := drawing(cuesAndText, "list.2", pictures...)
	each = assess(nativeReq, nativeVer, []collection.Copy{nativeCopy})
	started = answer(nativeReq, each, nil, 0)
	plan = planOf(each, started)
	if plan.Revision != bitmapPlanRevision || plan.Bitmap == nil || len(plan.Bitmap) != 0 {
		t.Fatalf("native direct play plan = revision %d bitmap %v, want revision %d and empty bitmap map",
			plan.Revision, plan.Bitmap, bitmapPlanRevision)
	}
	service := &Service{Making: &transcode.Jobs{}}
	if _, err := service.bitmapStream(Link{TitleID: "title", Plan: plan}, "list.2"); !errors.Is(err, TrackUnavailable) {
		t.Errorf("bitmapStream(in-file list.2) err = %v, want TrackUnavailable", err)
	}
}
