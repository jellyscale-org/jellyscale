//go:build integration

package playback

import (
	"context"
	"testing"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// A ready prepared picture is not traded for a live encode because of the
// preferred language: one that carries its own sound is sent, the wish unmet,
// and a video-only one is sent with the preferred sound beside it.
func TestThePreferredLanguageKeepsAReadyPreparedPicture(t *testing.T) {
	zero := int64(0)
	hdr := media.Picture{Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160, BitDepth: 10,
		Transfer: "smpte2084", FrameRate: 24, LengthMs: seededLengthMs}
	eng := media.Track{Index: 1, Kind: "audio", Codec: "aac", Profile: "LC", Channels: 2, SampleRate: 48000, Language: "eng", Default: true, StartTicks: &zero}
	fra := eng
	fra.Index, fra.Language, fra.Default = 2, "fra", false

	for name, each := range map[string]struct {
		device Device
		paired bool // the rendition is video-only
	}{
		"a rendition with its own sound": {combinedAACDevice(), false},
		"a video-only rendition":         {sepAACDevice(), true},
	} {
		t.Run(name, func(t *testing.T) {
			pool := ownPlaybackPool(t)
			ctx := context.Background()
			title, versions := seedFilm(t, pool, hdr, eng, fra)
			version := versions[0]
			copies, _, err := collection.Copies(ctx, pool, title)
			if err != nil || len(copies) != 1 {
				t.Fatalf("copies = %v (%v)", copies, err)
			}
			_, length, measured, _, err := collection.PictureLength(ctx, pool, version.ID, copies[0].Reading.Picture, version.LengthMs)
			if err != nil {
				t.Fatal(err)
			}
			rendition, ok := transcode.PreparedSpecForAudio(version.ID, copies[0], length, measured, eng.Index)
			if each.paired {
				rendition, ok = transcode.PreparedVideoSpec(version.ID, copies[0], length, measured)
			}
			if !ok {
				t.Fatal("no rendition is prepared of this film")
			}
			if _, err := pool.Exec(ctx, `INSERT INTO prepared_renditions (spec_hash, source_id, generation, segments, made, ready_at, kept_at)
				VALUES ($1, 's', 0, $2, $2, now(), now())`, rendition.Hash(), spec.EncodedLayout(length).Count()); err != nil {
				t.Fatal(err)
			}
			seedWorker(t, pool)

			started, err := explainService(pool).Start(ctx, seedViewer(t, pool),
				Request{TitleID: title, Versions: versions, Device: each.device, PreferredAudioLanguage: "fra"})
			if err != nil {
				t.Fatal(err)
			}
			plan := readPlanFor(t, pool, started.ID)
			stream, want := pictureStream, ""
			if each.paired {
				stream = videoStream
				for _, track := range version.Tracks {
					if track.Language == "fra" {
						want = track.ID
					}
				}
			}
			if got := plan.Streams[stream].Hash; got != rendition.Hash() {
				t.Errorf("the picture is %+v, want the ready rendition %s", plan.Streams[stream], rendition.Hash())
			}
			if started.SelectedAudioTrackID != want {
				t.Errorf("selectedAudioTrackId = %q, want %q", started.SelectedAudioTrackID, want)
			}
		})
	}
}
