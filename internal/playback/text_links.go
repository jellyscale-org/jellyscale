package playback

import (
	"context"
	"errors"
	"io"
	"slices"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/transcode"
)

// TextSubtitle names the stream index (or side-file number) of a subtitle track
// offered via its per-track WebVTT link, and whether it is OCR-derived text
// read from a picture subtitle.
type TextSubtitle struct {
	Index   int  `json:"index"`
	Derived bool `json:"derived,omitempty"`
}

// textSubtitleTracks collects the deliverable text subtitles of the version
// (embedded text, beside text, and OCR-derived text from embedded PGS tracks)
// for a player that opted into unselectedText alongside webvtt. Unreadable
// tracks are omitted, and a player that did not opt in receives nil.
func textSubtitleTracks(device Device, version collection.Version, copy collection.Copy) map[string]TextSubtitle {
	if !device.offersUnselectedWebVTT() {
		return nil
	}
	tracks := map[string]TextSubtitle{}
	for _, track := range version.Tracks {
		if track.Kind != "subtitle" {
			continue
		}
		if track.Text {
			stream, ok := copyTrack(copy, track)
			if !ok || !stream.Text || stream.Unreadable {
				continue
			}
			tracks[track.ID] = TextSubtitle{Index: stream.Index}
			continue
		}
		if track.Image && !track.Beside {
			derived, ok := collection.DerivedTrack(track)
			if !ok {
				continue
			}
			stream, ok := copyTrack(copy, derived)
			if !ok || !stream.Image || stream.Unreadable {
				continue
			}
			tracks[derived.ID] = TextSubtitle{Index: stream.Index, Derived: true}
		}
	}
	return tracks
}

// markTextSubtitles marks deliverable text subtitles (and appends eligible
// OCR-derived tracks not already listed, in version declaration order) as
// webvtt while preserving in-file, bitmap-cues, and already-selected tracks.
func markTextSubtitles(subtitles []TrackSent, text map[string]TextSubtitle, version collection.Version) []TrackSent {
	if len(text) == 0 {
		return subtitles
	}
	present := make(map[string]struct{}, len(subtitles))
	for at, sent := range subtitles {
		present[sent.TrackID] = struct{}{}
		if sent.Delivery == "in-file" || sent.Delivery == "bitmap-cues" || sent.Delivery == "webvtt" {
			continue
		}
		if _, offered := text[sent.TrackID]; offered {
			subtitles[at] = TrackSent{TrackID: sent.TrackID, Delivery: "webvtt"}
		}
	}
	for _, track := range version.Tracks {
		if track.Kind != "subtitle" || !track.Image || track.Beside {
			continue
		}
		derived, ok := collection.DerivedTrack(track)
		if !ok {
			continue
		}
		if _, offered := text[derived.ID]; !offered {
			continue
		}
		if _, exists := present[derived.ID]; exists {
			continue
		}
		subtitles = append(subtitles, derivedSent(derived))
		present[derived.ID] = struct{}{}
	}
	return subtitles
}

// deliveredTextTracks returns the subset of text tracks actually delivered as
// webvtt. Tracks kept in-file on direct play are omitted so their per-track
// links are refused as unavailable.
func deliveredTextTracks(subtitles []TrackSent, text map[string]TextSubtitle) map[string]TextSubtitle {
	delivered := make(map[string]TextSubtitle, len(text))
	for _, sent := range subtitles {
		if sent.Delivery != "webvtt" {
			continue
		}
		if target, offered := text[sent.TrackID]; offered {
			delivered[sent.TrackID] = target
		}
	}
	return delivered
}

// TextSubtitle opens a text subtitle track (embedded, beside, or OCR-derived)
// offered via per-track WebVTT link by the stored plan.
func (service *Service) TextSubtitle(ctx context.Context, link Link, trackID string) (io.ReadCloser, error) {
	target, err := service.textSubtitleTarget(link, trackID)
	if err != nil {
		return nil, err
	}
	open := service.Making.OpenWebVTT
	kind := "webvtt"
	if target.Derived {
		open = service.Making.OpenDerivedWebVTT
		kind = "derived"
	}
	started := time.Now()
	waiting, cancel := context.WithTimeout(ctx, service.hold())
	body, err := open(waiting, ctx, link.TitleID, link.Plan.CopyID, link.Plan.Token, target.Index)
	cancel()
	if ctx.Err() == nil {
		outcome := "served"
		switch {
		case errors.Is(err, transcode.ErrNotYetRead):
			outcome = "pending"
		case err != nil:
			outcome = "failed"
		}
		transcode.ObserveSubtitleWait(kind, outcome, time.Since(started))
	}
	return service.subtitleResult(ctx, body, err)
}

func (service *Service) textSubtitleTarget(link Link, trackID string) (TextSubtitle, error) {
	if _, _, _, ok := collection.ParseTrackID(trackID); !ok {
		return TextSubtitle{}, TrackNotFound
	}
	if !link.Plan.textSubtitlesOffered() {
		return TextSubtitle{}, NotOffered
	}
	if !slices.Contains(link.Plan.SubtitleTracks, trackID) {
		return TextSubtitle{}, TrackNotFound
	}
	target, offered := link.Plan.TextSubtitles[trackID]
	if !offered {
		return TextSubtitle{}, TrackUnavailable
	}
	if service.Making == nil {
		service.log().Error("a text subtitle was asked of a role that can't serve it")
		return TextSubtitle{}, NotOffered
	}
	return target, nil
}

// textSubtitlesOffered reports whether per-track text subtitle links were
// offered on this playback independently of Plan.Revision.
func (plan Plan) textSubtitlesOffered() bool {
	return plan.TextSubtitlesOffered
}
