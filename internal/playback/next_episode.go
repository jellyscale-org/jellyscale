package playback

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
	"jellyscale/internal/media"
	"jellyscale/internal/people"
	"jellyscale/internal/transcode"
)

const (
	// nextEpisodeQueueSize bounds pending opportunistic next-episode requests.
	// Full means drop silently: active playback never waits on speculative work.
	nextEpisodeQueueSize = 64
	// nextEpisodeTimeout bounds one background next-episode preparation attempt.
	nextEpisodeTimeout = 5 * time.Second
)

type nextEpisodeRequest struct {
	profileID        string
	titleID          string
	versionID        string
	activeAudioID    string // Set on in-session separate-audio switches to look up track language.
	activeSubtitleID string // Set on in-session switches when an explicit subtitle was selected.
	audioLang        string
	subtitleLang     string
	subtitlesDecided bool
	subtitlesWanted  bool
	includeDefault   bool
	allowCommentary  bool
}

func nextEpisodeRequestOf(who Who, request Request, chosen candidate) nextEpisodeRequest {
	req := nextEpisodeRequest{
		profileID: who.ProfileID,
		titleID:   request.TitleID,
		versionID: chosen.version.ID,
		audioLang: request.PreferredAudioLanguage,
	}
	if request.AudioTrackID != nil || (chosen.hintAudio && request.PreferredAudioLanguage == "") {
		if chosen.picks.audio.Language != "" {
			req.audioLang = chosen.picks.audio.Language
		} else if chosen.conversion != nil && chosen.conversion.soundID != "" {
			for _, t := range chosen.version.Tracks {
				if t.ID == chosen.conversion.soundID && t.Language != "" {
					req.audioLang = t.Language
					break
				}
			}
		}
	}
	switch {
	case request.SubtitlesOff:
		req.subtitlesDecided = true
	case request.SubtitleTrackID != nil && chosen.picks.subtitle.ID != "":
		comm, _ := media.TitleFlags(chosen.picks.subtitle.Title)
		req.subtitlesDecided = true
		req.subtitlesWanted = true
		req.subtitleLang = chosen.picks.subtitle.Language
		req.includeDefault = req.subtitleLang == ""
		req.allowCommentary = chosen.picks.subtitle.Commentary || comm
	case request.PreferredSubtitleLanguage != "":
		req.subtitlesDecided = true
		req.subtitlesWanted = true
		req.subtitleLang = request.PreferredSubtitleLanguage
	}
	return req
}

func nextEpisodeRequestFromPlan(profileID, titleID, versionID string, planRaw []byte, activeAudioID string) nextEpisodeRequest {
	req := nextEpisodeRequest{
		profileID:     profileID,
		titleID:       titleID,
		versionID:     versionID,
		activeAudioID: activeAudioID,
	}
	var p Plan
	if json.Unmarshal(planRaw, &p) != nil {
		return req
	}
	if p.Escalation != nil {
		if p.Escalation.PreferredAudioLanguage != "" {
			req.audioLang = p.Escalation.PreferredAudioLanguage
		}
		if p.Escalation.SubtitlesOff {
			req.subtitlesDecided = true
		} else if (p.Escalation.SubtitleTrackID != nil || p.Escalation.KeptSubtitle != nil) && p.SelectedSubtitleTrackID != "" {
			req.activeSubtitleID = p.SelectedSubtitleTrackID
			req.subtitlesDecided = true
			req.subtitlesWanted = true
		} else if p.Escalation.PreferredSubtitleLanguage != "" {
			req.subtitlesDecided = true
			req.subtitlesWanted = true
			req.subtitleLang = p.Escalation.PreferredSubtitleLanguage
		}
	}
	return req
}

// enqueueNextEpisode hands one opportunistic next-episode preparation trigger
// to the service's bounded background worker without blocking or failing active
// playback.
func (service *Service) enqueueNextEpisode(req nextEpisodeRequest) {
	if service == nil || service.Pool == nil || len(service.SubtitlePrepLocations) == 0 {
		return
	}
	if !idShape.MatchString(req.profileID) || !idShape.MatchString(req.titleID) {
		return
	}
	service.nextEpMu.Lock()
	defer service.nextEpMu.Unlock()
	if service.nextEpClosed {
		return
	}
	service.nextEpOnce.Do(func() {
		service.nextEpCtx, service.nextEpCancel = context.WithCancel(context.Background())
		service.nextEpCh = make(chan nextEpisodeRequest, nextEpisodeQueueSize)
		service.nextEpDone = make(chan struct{})
		go func() {
			defer close(service.nextEpDone)
			service.runNextEpisodePrep()
		}()
	})
	select {
	case service.nextEpCh <- req:
	default:
	}
}

func (service *Service) closeNextEpisode(ctx context.Context) {
	service.nextEpMu.Lock()
	if !service.nextEpClosed {
		service.nextEpClosed = true
		if service.nextEpCancel != nil {
			service.nextEpCancel()
		}
		if service.nextEpCh != nil {
			close(service.nextEpCh)
		}
	}
	done := service.nextEpDone
	service.nextEpMu.Unlock()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (service *Service) runNextEpisodePrep() {
	for {
		select {
		case <-service.nextEpCtx.Done():
			return
		case req, ok := <-service.nextEpCh:
			if !ok || service.nextEpCtx.Err() != nil {
				return
			}
			ctx, cancel := context.WithTimeout(service.nextEpCtx, nextEpisodeTimeout)
			if err := service.prepareNextEpisode(ctx, req); err != nil && ctx.Err() == nil {
				service.log().Warn("opportunistic next-episode preparation failed", "error", err)
			}
			cancel()
		}
	}
}

// prepareNextEpisode resolves the next canonical regular episode following
// req.titleID, enforces profile access and version approvals, resolves the
// viewer's current audio/subtitle preferences, and enqueues strictly
// lower-priority preparation jobs reusing existing jobs and watermarks.
func (service *Service) prepareNextEpisode(ctx context.Context, req nextEpisodeRequest) error {
	if service.Pool == nil || len(service.SubtitlePrepLocations) == 0 {
		return nil
	}
	nextID, err := collection.NextListedEpisode(ctx, service.Pool, req.titleID)
	if err != nil || nextID == "" {
		return err
	}
	allowedVersions, allowed, err := finding.AllowedVersionIDs(ctx, service.Pool, req.profileID, nextID)
	if err != nil || !allowed {
		return err
	}
	resolved, ok, err := service.resolveNextEpisodePreferences(ctx, req)
	if err != nil || !ok {
		return err
	}
	_, candidate, err := collection.EnqueueEpisodeSubtitles(ctx, service.Pool, collection.SubtitlePrepRequest{
		EpisodeID:       nextID,
		AllowedVersions: allowedVersions,
		AudioLanguage:   resolved.audioLang,
		SubtitleLang:    resolved.subtitleLang,
		SubtitlesWanted: resolved.subtitlesWanted,
		IncludeDefault:  resolved.includeDefault,
		AllowCommentary: resolved.allowCommentary,
		Priority:        transcode.SubtitlePriorityNextEpisode,
		Locations:       service.SubtitlePrepLocations,
		MadeBudget:      service.MadeBudget,
	})
	if err != nil || candidate == nil {
		return err
	}
	if service.MadeBudget <= 0 || candidate.AudioIndex < 0 || !slices.Contains(service.Prepare, candidate.Copy.Location) {
		return nil
	}
	_, lengthTicks, measured, _, err := collection.PictureLength(ctx, service.Pool, candidate.VersionID, candidate.Copy.Reading.Picture, candidate.LengthMs)
	if err != nil {
		return err
	}
	_, err = transcode.EnsurePreparedAudioForLanguage(ctx, service.Pool, service.MadeBudget, candidate.VersionID, candidate.Copy, lengthTicks, measured, candidate.AudioIndex)
	return err
}

func (service *Service) resolveNextEpisodePreferences(ctx context.Context, req nextEpisodeRequest) (nextEpisodeRequest, bool, error) {
	resolved := req
	// Always verify the account is still enabled and the profile has not been
	// removed, even when episode picks/hints already settled both languages.
	prefs, err := people.ProfileLanguagePreferences(ctx, service.Pool, req.profileID)
	if errors.Is(err, people.NotSignedIn) {
		return resolved, false, nil
	}
	if err != nil {
		return resolved, false, err
	}
	if (req.activeAudioID != "" || req.activeSubtitleID != "") && req.titleID != "" && req.versionID != "" {
		audioTrack, subTrack, err := service.tracksForVersion(ctx, req.titleID, req.versionID, req.activeAudioID, req.activeSubtitleID)
		if err != nil {
			return resolved, false, err
		}
		if audioTrack != nil && audioTrack.Language != "" {
			resolved.audioLang = audioTrack.Language
		}
		if subTrack != nil {
			comm, _ := media.TitleFlags(subTrack.Title)
			resolved.subtitleLang = subTrack.Language
			resolved.includeDefault = subTrack.Language == ""
			resolved.allowCommentary = subTrack.Commentary || comm
		}
	}
	if resolved.audioLang == "" && prefs.AudioMode == people.AudioPreferred && prefs.PreferredAudioLanguage != nil {
		resolved.audioLang = *prefs.PreferredAudioLanguage
	}
	if !resolved.subtitlesDecided {
		resolved.subtitlesDecided = true
		if prefs.SubtitleMode == people.SubtitlesOff {
			resolved.subtitlesWanted = false
		} else {
			resolved.subtitlesWanted = true
			if prefs.PreferredSubtitleLanguage != nil {
				resolved.subtitleLang = *prefs.PreferredSubtitleLanguage
			}
			resolved.includeDefault = resolved.subtitleLang == ""
		}
	}
	return resolved, true, nil
}

func (service *Service) tracksForVersion(ctx context.Context, titleID, versionID, audioID, subtitleID string) (audio, subtitle *collection.Track, err error) {
	if !idShape.MatchString(titleID) || !idShape.MatchString(versionID) {
		return nil, nil, nil
	}
	versions, err := collection.Versions(ctx, service.Pool, titleID)
	if err != nil {
		return nil, nil, err
	}
	return matchVersionTracks(versions, versionID, audioID, subtitleID)
}

func matchVersionTracks(versions []collection.Version, versionID, audioID, subtitleID string) (audio, subtitle *collection.Track, err error) {
	for _, v := range versions {
		if !strings.EqualFold(v.ID, versionID) {
			continue
		}
		for i := range v.Tracks {
			t := &v.Tracks[i]
			if audioID != "" && strings.EqualFold(t.ID, audioID) {
				audio = t
			}
			if subtitleID != "" {
				if strings.EqualFold(t.ID, subtitleID) {
					subtitle = t
				} else if derived, ok := collection.DerivedTrack(*t); ok && strings.EqualFold(derived.ID, subtitleID) {
					d := derived
					subtitle = &d
				}
			}
		}
		break
	}
	return audio, subtitle, nil
}
