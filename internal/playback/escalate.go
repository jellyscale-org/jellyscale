package playback

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
	"jellyscale/internal/people"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// bottleneckKind identifies why escalation was triggered so fallback choice
// matches the bottleneck (for example, never turning a storage-bound copy into
// a live re-encode).
type bottleneckKind string

const (
	bottleneckStarvation bottleneckKind = "starvation"
	bottleneckWorkerLost bottleneckKind = "worker-lost"
	bottleneckStore      bottleneckKind = "store"
)

func (b bottleneckKind) fallbackReason() string {
	switch b {
	case bottleneckWorkerLost:
		return "worker-lost-escalated"
	case bottleneckStore:
		return "store-escalated"
	default:
		return "starvation-escalated"
	}
}

// configKeyFor uniquely identifies a delivered configuration on a playback so
// recovery never oscillates back to a configuration that already failed.
func configKeyFor(versionID, delivery string, stream *PlanStream) string {
	if stream == nil || delivery != "hls" {
		return "file:" + versionID
	}
	return "hls:" + stream.Hash
}

// nextStreamName picks the next unused stream key on plan ("p1", "p2", ...) so
// a different encoder never overwrites or splices into an existing rendition.
func nextStreamName(plan Plan) string {
	for n := 1; ; n++ {
		name := pictureStream + strconv.Itoa(n)
		if _, exists := plan.Streams[name]; !exists {
			return name
		}
	}
}

var (
	errMoveEnded         = errors.New("playback ended before stream move committed")
	errMoveRaceLost      = errors.New("another stream move already committed")
	errMoveIncompatible  = errors.New("final candidate failed stream-move compatibility")
	errMoveAudioChanged  = errors.New("active audio track changed before stream move committed")
	errMoveAccessChanged = errors.New("title or version no longer allowed before stream move committed")
)

type streamLanguages struct {
	audioKnown       bool
	audio            string
	audioTrackID     string
	audioVersionID   string
	audioSingleTrack bool
	subtitleKnown    bool
	subtitle         string
	// subtitleFollowsSound says the wishes chose the subtitle for a sound the
	// viewer has since switched from.
	subtitleFollowsSound bool
}

func activeStreamLanguages(copies []collection.Copy, plan Plan, current PlanStream, activeAudioTrack, activeAudioRend string) streamLanguages {
	var out streamLanguages
	var src *collection.Copy
	for i := range copies {
		if plan.CopyID != "" && copies[i].ID == plan.CopyID {
			src = &copies[i]
			break
		}
	}
	if src == nil && current.ReadingID != "" {
		for i := range copies {
			if copies[i].VersionID == current.ReadingID {
				src = &copies[i]
				break
			}
		}
	}
	if src == nil {
		return out
	}
	audioCount := 0
	for _, t := range src.Reading.Tracks {
		if t.Kind == "audio" && !t.Beside {
			audioCount++
		}
	}
	out.audioSingleTrack = audioCount <= 1
	if plan.isSeparateAudio() {
		member, ok := findPlanAudioMember(plan, activeAudioTrack, activeAudioRend)
		if !ok {
			member, ok = defaultPlanAudioMember(plan)
		}
		if ok {
			out.audioTrackID = member.TrackID
			out.audioVersionID = cmp.Or(current.ReadingID, src.VersionID)
			if audioStream, hasStream := plan.Streams[member.Stream]; hasStream {
				for _, t := range src.Reading.Tracks {
					if t.Kind == "audio" && t.Index == audioStream.Spec.AudioIndex {
						out.audioKnown, out.audio = true, t.Language
						break
					}
				}
			}
		}
	} else {
		if plan.SelectedAudioTrackID != "" {
			out.audioTrackID = plan.SelectedAudioTrackID
			out.audioVersionID = cmp.Or(current.ReadingID, src.VersionID)
		}
		if current.Spec.AudioIndex < 0 {
			out.audioKnown = true
		} else {
			for _, t := range src.Reading.Tracks {
				if t.Kind == "audio" && t.Index == current.Spec.AudioIndex {
					out.audioKnown, out.audio = true, t.Language
					break
				}
			}
		}
	}
	if plan.WebVTT != nil {
		for _, t := range src.Reading.Tracks {
			if t.Kind != "subtitle" || t.Index != *plan.WebVTT {
				continue
			}
			if plan.Derived && t.Text {
				continue
			}
			if !plan.Derived && !t.Text {
				continue
			}
			out.subtitleKnown, out.subtitle = true, t.Language
			break
		}
		if !out.subtitleKnown && !plan.Derived {
			for _, file := range src.Besides {
				if !file.Usable || file.Reading == nil {
					continue
				}
				for i := 0; i < min(len(file.Reading.Tracks), len(file.Numbers)); i++ {
					t := file.Reading.Tracks[i]
					if t.Kind == "subtitle" && t.Text && file.Numbers[i] == *plan.WebVTT {
						out.subtitleKnown, out.subtitle = true, t.Language
						break
					}
				}
				if out.subtitleKnown {
					break
				}
			}
		}
	}
	if esc := plan.Escalation; esc != nil && esc.SubtitleTrackID == nil && esc.KeptSubtitle == nil && (esc.ShowSigns || esc.SubtitleMode == subtitlesWhenNeeded) {
		out.subtitleFollowsSound = out.audioTrackID != "" && out.audioTrackID != plan.SelectedAudioTrackID
	}
	return out
}

func candidateAudioLanguage(cand candidate) string {
	if cand.conversion == nil || cand.conversion.soundID == "" {
		return ""
	}
	for _, t := range cand.version.Tracks {
		if t.ID == cand.conversion.soundID {
			return t.Language
		}
	}
	return ""
}

// streamMoveCompatible enforces identical streamStartMs, duration, subtitle
// links, and delivered audio/subtitle languages between the active stream and a
// candidate replacement so an in-session HLS reload never shifts cues,
// timeline bounds, or spoken/subtitle language. The one exception: once the
// viewer has switched sound, a subtitle the wishes chose is chosen again.
func streamMoveCompatible(currentPlan Plan, current PlanStream, currentDurationMs int64, currentLangs streamLanguages, cand candidate) bool {
	if cand.conversion == nil {
		return false
	}
	conv := cand.conversion
	if conv.streamStartMs != current.StreamStartMs {
		return false
	}
	candDurationMs := candidateDurationMs(conv)
	if currentDurationMs <= 0 || candDurationMs != currentDurationMs {
		return false
	}
	sameWebVTT := currentPlan.WebVTT == nil && cand.webVTT == nil ||
		currentPlan.WebVTT != nil && cand.webVTT != nil && *currentPlan.WebVTT == *cand.webVTT
	if !currentLangs.subtitleFollowsSound && !sameWebVTT {
		return false
	}
	if currentPlan.Derived != cand.picks.subtitle.Derived {
		return false
	}
	if !maps.Equal(currentPlan.Bitmap, cand.bitmap) {
		return false
	}
	if currentPlan.SubtitleTracks != nil || currentPlan.TextSubtitles != nil {
		_, subs := tracksInStream(cand.version, cand.picks, conv.soundID)
		markCues(subs, cand.bitmap)
		subs = markTextSubtitles(subs, cand.textSubtitles, cand.version)
		if currentPlan.SubtitleTracks != nil {
			candSubs := make([]string, len(subs))
			for i, s := range subs {
				candSubs[i] = s.TrackID
			}
			if !slices.Equal(currentPlan.SubtitleTracks, candSubs) {
				return false
			}
		}
		if !maps.Equal(currentPlan.TextSubtitles, deliveredTextTracks(subs, cand.textSubtitles)) {
			return false
		}
	}
	if currentLangs.audioKnown && candidateAudioLanguage(cand) != currentLangs.audio {
		return false
	}
	if currentLangs.audioTrackID != "" {
		if strings.EqualFold(cand.version.ID, currentLangs.audioVersionID) {
			if conv.soundID != currentLangs.audioTrackID {
				return false
			}
		} else if !currentLangs.audioSingleTrack && (!currentLangs.audioKnown || currentLangs.audio == "") {
			// Untagged multi-track audio has no language identity to match across versions.
			return false
		}
	}
	if !currentLangs.subtitleFollowsSound && currentLangs.subtitleKnown && cand.picks.subtitle.Language != currentLangs.subtitle {
		return false
	}
	return true
}

func candidateDurationMs(conv *conversion) int64 {
	if conv == nil {
		return 0
	}
	if conv.lengthMs > 0 {
		return conv.lengthMs
	}
	if conv.layout.Count() > 0 {
		return conv.layout.End / ticksPerMs
	}
	return 0
}

// escalationAllowed enforces bottleneck rules,
// anti-oscillation history, stream timeline/subtitle/language invariants, and
// explicit lock boundaries for one candidate during an in-session HLS stream
// move.
func escalationAllowed(cand candidate, currentPlan Plan, current PlanStream, currentDurationMs int64, currentLangs streamLanguages, bottleneck bottleneckKind, esc EscalationContext, blocked map[string]bool) bool {
	if cand.refusal != "" || cand.conversion == nil {
		return false
	}
	if esc.RenditionID != nil {
		return false
	}
	if esc.VersionID != "" && !strings.EqualFold(cand.version.ID, esc.VersionID) {
		return false
	}
	if !streamMoveCompatible(currentPlan, current, currentDurationMs, currentLangs, cand) {
		return false
	}
	conv := cand.conversion
	if bottleneck == bottleneckStore {
		if conv.reencoded && !conv.prepared {
			return false
		}
		if !current.Reencoded && conv.reencoded {
			return false
		}
	}
	hash := conv.made.Hash()
	if blocked["hls:"+hash] {
		return false
	}
	if esc.MaxBitrate > 0 {
		if conv.reencoded {
			if !spec.CapHolds(esc.MaxBitrate, conv.made.VideoBitrate+conv.made.SoundBitrate()) {
				return false
			}
		} else if !cand.copy.Peak.Measured() || !spec.CapHolds(esc.MaxBitrate, copyRate(cand.copy.Peak, conv.made)) {
			return false
		}
	}
	return true
}

// rankEscalationCandidates orders valid HLS escalation candidates using Play's
// fidelity ranking with two starvation-aware rules:
//   - untouched sustainable copies follow Play's bestPictureFirst ranking;
//   - among re-encodes, HDR stays ahead of SDR, and within the same range an
//     already-ready prepared rendition ranks ahead of new live encoding work.
func rankEscalationCandidates(device Device, cands []candidate) []int {
	order := bestPictureFirst(device, cands)
	if len(order) <= 1 {
		return order
	}
	slices.SortStableFunc(order, func(leftIdx, rightIdx int) int {
		left, right := cands[leftIdx], cands[rightIdx]
		leftDel, rightDel := deliveredBy(device, left), deliveredBy(device, right)
		if leftDel.kept != rightDel.kept {
			if leftDel.kept {
				return -1
			}
			return 1
		}
		if leftDel.kept {
			return leftDel.compare(rightDel)
		}
		if order := firstTrue(leftDel.hdr, rightDel.hdr); order != 0 {
			return order
		}
		leftPrep := left.conversion != nil && left.conversion.prepared
		rightPrep := right.conversion != nil && right.conversion.prepared
		if order := firstTrue(leftPrep, rightPrep); order != 0 {
			return order
		}
		if order := cmp.Compare(rightDel.pixels, leftDel.pixels); order != 0 {
			return order
		}
		return 0
	})
	return order
}

// soundPlaying describes the sound the playback sends now, and is the kept one
// where the version it plays no longer lists that track.
func soundPlaying(versions []collection.Version, playing streamLanguages, kept people.KeptTrack) people.KeptTrack {
	for _, version := range versions {
		if !strings.EqualFold(version.ID, playing.audioVersionID) {
			continue
		}
		for _, track := range version.Tracks {
			if track.ID == playing.audioTrackID {
				return Described(track)
			}
		}
	}
	return kept
}

// escalationCandidates expands every allowed version into concrete HLS
// candidates using Play's own assessment, track-pick, cap, and re-encode gates,
// enumerating all automatic re-encode options (not just the top one) so
// previously failed or unsustainable options are skipped cleanly.
func (service *Service) escalationCandidates(ctx context.Context, who Who, esc EscalationContext, versions []collection.Version, copies []collection.Copy, checking []string, currentPlan Plan, current PlanStream, currentDurationMs int64, currentLangs streamLanguages, bottleneck bottleneckKind, blocked map[string]bool) ([]candidate, error) {
	if esc.VersionID != "" {
		versions = slices.DeleteFunc(slices.Clone(versions), func(v collection.Version) bool {
			return !strings.EqualFold(v.ID, esc.VersionID)
		})
	}
	if len(versions) == 0 {
		return nil, nil
	}
	// Escalation moves to a combined muxed stream (p1, ...), so ask for one, or service.candidates may select a
	// video-only prepared rendition.
	device := esc.Device
	device.combinedOnly = true
	req := Request{
		Versions:                  versions,
		Device:                    device,
		VersionID:                 esc.VersionID,
		AudioTrackID:              esc.AudioTrackID,
		SubtitleTrackID:           esc.SubtitleTrackID,
		PreferredAudioLanguage:    esc.PreferredAudioLanguage,
		PreferredSubtitleLanguage: esc.PreferredSubtitleLanguage,
		SubtitleMode:              esc.SubtitleMode,
		ShowSigns:                 esc.ShowSigns,
		MaxBitrate:                esc.MaxBitrate,
	}
	if esc.KeptSubtitle != nil {
		req.kept = &keptChoice{subtitle: esc.KeptSubtitle, failed: map[failedPick]bool{}}
	}
	type versionCandidate struct {
		cand candidate
		req  Request
	}
	var base []versionCandidate
	if currentLangs.audioTrackID != "" {
		// Pin the viewer's currently playing audio track on the current version
		// across every move (separate or combined, tagged or untagged, and even
		// after an in-session switch supersedes an explicit Play pick).
		sameID := currentLangs.audioTrackID
		sameVersions := slices.DeleteFunc(slices.Clone(versions), func(v collection.Version) bool {
			return !strings.EqualFold(v.ID, currentLangs.audioVersionID)
		})
		if len(sameVersions) > 0 {
			sameReq := req
			sameReq.Versions = sameVersions
			sameReq.VersionID = currentLangs.audioVersionID
			sameReq.AudioTrackID = &sameID
			sameBase, err := service.candidates(ctx, who, sameReq, copies, checking)
			if err != nil {
				return nil, err
			}
			for _, c := range sameBase {
				base = append(base, versionCandidate{cand: c, req: sameReq})
			}
		}
		taggedMatch := currentLangs.audioKnown && currentLangs.audio != ""
		// An explicit audio pick is held by one version only, so its move never leaves that version.
		if esc.VersionID == "" && esc.AudioTrackID == nil && (taggedMatch || currentLangs.audioSingleTrack) {
			otherVersions := slices.DeleteFunc(slices.Clone(versions), func(v collection.Version) bool {
				return strings.EqualFold(v.ID, currentLangs.audioVersionID)
			})
			if len(otherVersions) > 0 {
				otherReq := req
				otherReq.Versions = otherVersions
				otherReq.PreferredAudioLanguage = currentLangs.audio
				if esc.KeptSound != nil {
					// What plays now is what counts: the viewer may have changed the
					// sound since Play. Its purpose counts, not its language alone.
					sound := soundPlaying(versions, currentLangs, *esc.KeptSound)
					otherReq.kept = &keptChoice{audio: &sound, subtitle: esc.KeptSubtitle, failed: map[failedPick]bool{}}
				}
				otherBase, err := service.candidates(ctx, who, otherReq, copies, checking)
				if err != nil {
					return nil, err
				}
				for _, c := range otherBase {
					base = append(base, versionCandidate{cand: c, req: otherReq})
				}
			}
		}
	} else {
		plain, err := service.candidates(ctx, who, req, copies, checking)
		if err != nil {
			return nil, err
		}
		for _, c := range plain {
			base = append(base, versionCandidate{cand: c, req: req})
		}
	}
	var out []candidate
	for _, vc := range base {
		each, candReq := vc.cand, vc.req.with(vc.cand.picked)
		if each.copy.ID == "" {
			continue
		}
		if each.conversion != nil {
			if blocked["hls:"+each.conversion.made.Hash()] && each.conversion.cpuFallback != nil && !blocked["hls:"+each.conversion.cpuFallback.made.Hash()] {
				each.conversion = each.conversion.cpuFallback
			}
			if escalationAllowed(each, currentPlan, current, currentDurationMs, currentLangs, bottleneck, esc, blocked) {
				out = append(out, each)
			}
		} else if each.conversion == nil && each.refusal == "" {
			// A Direct Play candidate cannot replace an HLS link directly, so
			// also consider its HLS copy when allowed.
			hintedCopy := each
			if candReq.hasHints() {
				softPicksConverted(candReq, &hintedCopy)
			}
			copied, err := service.converts(ctx, candReq.Device, each.version, each.copy, hintedCopy.picks)
			if err != nil {
				return nil, err
			}
			if copied != nil {
				hintedCopy.conversion = copied
				if hintedCopy.webVTT == nil {
					hintedCopy.offerWebVTT()
				}
				if escalationAllowed(hintedCopy, currentPlan, current, currentDurationMs, currentLangs, bottleneck, esc, blocked) {
					out = append(out, hintedCopy)
				}
			}
		}
		// Expand all remaining automatic re-encode options for this version so
		// lower sustainable HDR sizes and ready prepared renditions are weighed
		// alongside the top option.
		if candReq.Device.reencodeFact(each.version, each.copy) != "" {
			continue
		}
		if bottleneck == bottleneckStore && !current.Reencoded {
			continue
		}
		failures, err := service.reencodeFailuresFor(ctx, who.DeviceID, candReq.Device, each.version.ID)
		if err != nil {
			return nil, err
		}
		opts := automaticReencodeOptions(candReq.Device, *each.copy.Reading.Picture, candReq.MaxBitrate, failures)
		seen := map[string]bool{}
		if each.conversion != nil {
			seen[each.conversion.made.Hash()] = true
		}
		hinted := each
		hinted.refusal, hinted.cause, hinted.inputs, hinted.conversion, hinted.fallbacks = "", cause{}, nil, nil, nil
		if candReq.hasHints() {
			softPicksConverted(candReq, &hinted)
		}
		for _, opt := range opts {
			var hdrFallback Refusal
			if current.Reencoded && opt.target == sdrTarget && !strings.EqualFold(each.copy.Reading.Picture.HDR(), "sdr") {
				if bottleneck == bottleneckStarvation {
					hdrFallback = MachinesBusy
				} else {
					hdrFallback = MachinesTooSlow
				}
			}
			conv, err := service.reencodesWithFailures(ctx, candReq.Device, each.version, each.copy, hinted.picks,
				opt.boxWidth, opt.boxHeight, candReq.MaxBitrate, false, opt.target, failures, hdrFallback)
			if err != nil {
				return nil, err
			}
			if conv == nil {
				continue
			}
			if !conv.prepared && hinted.hintAudio && candReq.AudioTrackID == nil {
				fb, plain, _, ok, err := readyPreparedFallback(candReq, hinted,
					func(p trackPicks) (*conversion, []reencodeOption, error) {
						c, err := service.reencodesWithFailures(ctx, candReq.Device, each.version, each.copy, p,
							opt.boxWidth, opt.boxHeight, candReq.MaxBitrate, false, opt.target, failures, hdrFallback)
						return c, nil, err
					},
					func(*conversion) bool { return true })
				if err != nil {
					return nil, err
				}
				if ok {
					trial := fb
					trial.conversion = plain
					applyReencodeAudio(candReq, &trial)
					if trial.webVTT == nil {
						trial.offerWebVTT()
					}
					if trial.refusal == "" && !seen[plain.made.Hash()] && escalationAllowed(trial, currentPlan, current, currentDurationMs, currentLangs, bottleneck, esc, blocked) {
						seen[plain.made.Hash()] = true
						out = append(out, trial)
					}
				}
			}
			trial := hinted
			trial.conversion = conv
			applyReencodeAudio(candReq, &trial)
			if trial.webVTT == nil {
				trial.offerWebVTT()
				if trial.refusal == TrackUnavailable && trial.hintWebVTT {
					trial.refusal, trial.cause, trial.unavailableSubtitle = "", cause{}, ""
					trial.clearHintSubtitle()
				}
			}
			if trial.refusal != "" {
				continue
			}
			if conv.onDemand != nil && blocked["hls:"+conv.onDemand.made.Hash()] {
				conv.onDemand = nil
			}
			if blocked["hls:"+conv.made.Hash()] && conv.cpuFallback != nil && !blocked["hls:"+conv.cpuFallback.made.Hash()] {
				conv = conv.cpuFallback
				trial.conversion = conv
			}
			hash := conv.made.Hash()
			if seen[hash] || !escalationAllowed(trial, currentPlan, current, currentDurationMs, currentLangs, bottleneck, esc, blocked) {
				continue
			}
			seen[hash] = true
			out = append(out, trial)
		}
	}
	return out, nil
}

// escalate moves an unlocked live HLS playback to the highest-fidelity
// sustainable HLS alternative from the viewer's current position without
// splicing encoders inside one rendition or oscillating back to a failed
// configuration. It returns escalated=true if this call (or a concurrent
// replica) moved the active stream forward, applied=true only when this call
// committed the move, and lockedRendition=true if an explicit renditionId lock
// prohibited automatic downgrade.
func (service *Service) escalate(ctx context.Context, link Link, bottleneck bottleneckKind, because cause) (escalated bool, applied bool, lockedRendition bool, err error) {
	if service.Pool == nil || link.Plan.Delivery != "hls" || link.Plan.Escalation == nil {
		return false, false, false, nil
	}
	esc := *link.Plan.Escalation
	esc.Device.within = smallerBox(esc.MaxPicture, esc.ServerPicture)
	if link.Plan.WebVTT != nil && !esc.Device.drawsWebVTT() {
		// Pre-upgrade playbacks could omit device.subtitles and still receive
		// WebVTT; honor the plan's active WebVTT delivery across a stream move.
		esc.Device.Subtitles.ExternalText = []string{"webvtt"}
	}
	if esc.RenditionID != nil {
		return false, false, true, nil
	}
	activeName := link.Plan.activeStream()
	current, ok := link.Plan.Streams[activeName]
	if !ok {
		return false, false, false, nil
	}

	for attempt := 1; ; attempt++ {
		var currentVersionID string
		var failedConfigs []string
		var profileID, deviceID string
		var positionMs int64
		var latestPlanRaw []byte
		var deliveredAudioTrack, deliveredHLSRend *string
		err = service.Pool.QueryRow(ctx, `SELECT version_id::text, failed_configs, profile_id::text, device_id::text,
				COALESCE(reported_position_ms, position_ms, file_start_ms), plan,
				delivered_audio_track_id, delivered_hls_rendition_id
			FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL`, link.PlaybackID).
			Scan(&currentVersionID, &failedConfigs, &profileID, &deviceID, &positionMs, &latestPlanRaw, &deliveredAudioTrack, &deliveredHLSRend)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, false, false, Ended
		}
		if err != nil {
			return false, false, false, err
		}
		var activeAudioTrack, activeAudioRend string
		if deliveredAudioTrack != nil {
			activeAudioTrack = *deliveredAudioTrack
		}
		if deliveredHLSRend != nil {
			activeAudioRend = *deliveredHLSRend
		}
		var latestPlan Plan
		if err := json.Unmarshal(latestPlanRaw, &latestPlan); err != nil {
			return false, false, false, err
		}
		if latestPlan.activeStream() != activeName {
			// Another replica already escalated this playback off activeName.
			return true, false, false, nil
		}

		currentKey := configKeyFor(currentVersionID, latestPlan.Delivery, &current)
		blocked := make(map[string]bool, len(failedConfigs)+2)
		for _, k := range failedConfigs {
			blocked[k] = true
		}
		blocked[currentKey] = true
		var currentFallbackHash string
		if current.Fallback != nil && current.Fallback.Hash != "" {
			currentFallbackHash = current.Fallback.Hash
			blocked["hls:"+currentFallbackHash] = true
		}

		versions, err := collection.Versions(ctx, service.Pool, link.TitleID)
		if err != nil {
			return false, false, false, err
		}
		allowedVersions, titleOK, err := finding.AllowedVersionIDs(ctx, service.Pool, profileID, link.TitleID)
		if err != nil {
			return false, false, false, err
		}
		if !titleOK {
			return false, false, false, service.end(ctx, link, AccessChanged, cause{code: string(AccessChanged), why: string(AccessChanged)})
		}
		if allowedVersions != nil {
			filtered := make([]collection.Version, 0, len(versions))
			for _, v := range versions {
				if allowedVersions[strings.ToLower(v.ID)] {
					filtered = append(filtered, v)
				}
			}
			versions = filtered
			if len(versions) == 0 {
				return false, false, false, nil
			}
		}
		copies, checking, err := collection.Copies(ctx, service.Pool, link.TitleID)
		if err != nil {
			return false, false, false, err
		}
		currentDurationMs := current.LengthMs
		if currentDurationMs <= 0 && !current.Reencoded {
			if cut, known, cutErr := service.index(ctx, current, fallbackAllowed(current)); cutErr == nil && known {
				currentDurationMs = cut.layout.End / ticksPerMs
			}
		}
		currentLangs := activeStreamLanguages(copies, latestPlan, current, activeAudioTrack, activeAudioRend)
		who := Who{DeviceID: deviceID, ProfileID: profileID}
		cands, err := service.escalationCandidates(ctx, who, esc, versions, copies, checking, latestPlan, current, currentDurationMs, currentLangs, bottleneck, blocked)
		if err != nil {
			return false, false, false, err
		}
		order := rankEscalationCandidates(esc.Device, cands)
		if len(order) == 0 {
			return false, false, false, nil
		}

		req := Request{
			TitleID:                   link.TitleID,
			Versions:                  versions,
			VersionID:                 esc.VersionID,
			AudioTrackID:              esc.AudioTrackID,
			SubtitleTrackID:           esc.SubtitleTrackID,
			PreferredAudioLanguage:    esc.PreferredAudioLanguage,
			PreferredSubtitleLanguage: esc.PreferredSubtitleLanguage,
			SubtitleMode:              esc.SubtitleMode,
			ShowSigns:                 esc.ShowSigns,
			Device:                    esc.Device,
			MaxBitrate:                esc.MaxBitrate,
			MaxPicture:                esc.MaxPicture,
			ServerPicture:             esc.ServerPicture,
		}

		var triedFailed []string
		audioChanged := false
		for _, idx := range order {
			chosen := cands[idx]
			if chosen.webVTT != nil {
				cached := false
				if service.Making != nil {
					var cacheErr error
					cached, cacheErr = service.Making.CachedWebVTT(ctx, link.TitleID, chosen.copy.ID, chosen.copy.Token, *chosen.webVTT, chosen.picks.subtitle.Derived)
					if cacheErr != nil {
						service.linkLog(link).Warn("checking cached subtitle before stream move failed", "error", cacheErr)
					}
				}
				if !cached {
					alive, err := service.workerAlive(ctx)
					if !alive || err != nil {
						// Never strip the viewer's subtitle; skip this candidate.
						continue
					}
				}
			}
			startMs := max(positionMs, chosen.copy.StartMs)
			if length := chosen.version.LengthMs; length != nil {
				startMs = min(startMs, chosen.copy.StartMs+*length)
			}
			// Never wait on joining workers during escalation: pick a ready
			// sustainable alternative now.
			req := req.with(chosen.picked)
			commit := func(tx pgx.Tx, final *conversion) error {
				return service.commitEscalationTx(ctx, tx, link, activeName, current.Hash, currentFallbackHash, currentKey, triedFailed, currentDurationMs, currentLangs, req, chosen, final, startMs, bottleneck, because)
			}
			if chosen.conversion.prepared {
				var kept bool
				err = pgx.BeginFunc(ctx, service.Pool, func(tx pgx.Tx) error {
					var selErr error
					kept, selErr = transcode.SelectPreparedIn(ctx, tx, chosen.conversion.made.Hash())
					if selErr != nil || !kept {
						return selErr
					}
					return commit(tx, chosen.conversion)
				})
				if errors.Is(err, errMoveEnded) {
					return false, false, false, Ended
				}
				if errors.Is(err, errMoveAccessChanged) {
					return false, false, false, service.end(ctx, link, AccessChanged, cause{code: string(AccessChanged), why: string(AccessChanged)})
				}
				if errors.Is(err, errMoveRaceLost) {
					return true, false, false, nil
				}
				if errors.Is(err, errMoveAudioChanged) {
					audioChanged = true
					break
				}
				if errors.Is(err, errMoveIncompatible) {
					triedFailed = append(triedFailed, "hls:"+chosen.conversion.made.Hash())
					continue
				}
				if err != nil {
					return false, false, false, err
				}
				if !kept {
					triedFailed = append(triedFailed, "hls:"+chosen.conversion.made.Hash())
					continue
				}
				return true, true, false, nil
			}
			_, refusal, _, _, _, err := service.reserve(ctx, who, link.TitleID, chosen.conversion, startMs, link.PlaybackID, false, commit, noJoinWait(), false)
			if errors.Is(err, errMoveEnded) {
				return false, false, false, Ended
			}
			if errors.Is(err, errMoveAccessChanged) {
				return false, false, false, service.end(ctx, link, AccessChanged, cause{code: string(AccessChanged), why: string(AccessChanged)})
			}
			if errors.Is(err, errMoveRaceLost) {
				return true, false, false, nil
			}
			if errors.Is(err, errMoveAudioChanged) {
				audioChanged = true
				break
			}
			if errors.Is(err, errMoveIncompatible) {
				triedFailed = append(triedFailed, "hls:"+chosen.conversion.made.Hash())
				if chosen.conversion.onDemand != nil {
					triedFailed = append(triedFailed, "hls:"+chosen.conversion.onDemand.made.Hash())
				}
				continue
			}
			if err != nil {
				return false, false, false, err
			}
			if refusal == "" {
				return true, true, false, nil
			}
			triedFailed = append(triedFailed, "hls:"+chosen.conversion.made.Hash())
			if chosen.conversion.onDemand != nil {
				triedFailed = append(triedFailed, "hls:"+chosen.conversion.onDemand.made.Hash())
			}
		}
		if !audioChanged {
			return false, false, false, nil
		}
		if attempt == attemptsPerCandidate {
			return false, false, false, WaitAgain
		}
	}
}

func (service *Service) commitEscalationTx(
	ctx context.Context,
	tx pgx.Tx,
	link Link,
	expectedActive, oldHash, oldFallbackHash, currentKey string,
	triedFailed []string,
	currentDurationMs int64,
	currentLangs streamLanguages,
	req Request,
	chosen candidate,
	final *conversion,
	startMs int64,
	bottleneck bottleneckKind,
	because cause,
) error {
	playbackID := link.PlaybackID
	var planRaw []byte
	var existingFailed []string
	var existingLost []string
	var profileID string
	var curDeliveredTrack, curDeliveredRend *string
	err := tx.QueryRow(ctx, `SELECT plan, failed_configs, COALESCE(fallback_lost, '{}'),
			profile_id::text, delivered_audio_track_id, delivered_hls_rendition_id
		FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL FOR UPDATE`, playbackID).
		Scan(&planRaw, &existingFailed, &existingLost, &profileID, &curDeliveredTrack, &curDeliveredRend)
	if errors.Is(err, pgx.ErrNoRows) {
		return errMoveEnded
	}
	if err != nil {
		return err
	}
	var rec recordedPlan
	if err := json.Unmarshal(planRaw, &rec); err != nil {
		return err
	}
	if rec.activeStream() != expectedActive {
		return errMoveRaceLost
	}
	allowed, err := finding.PlaybackTitleAllowedIn(ctx, tx, profileID, req.TitleID, chosen.version.ID)
	if err != nil {
		return err
	}
	if !allowed {
		return errMoveAccessChanged
	}
	var curTrack, curRend string
	if curDeliveredTrack != nil {
		curTrack = *curDeliveredTrack
	}
	if curDeliveredRend != nil {
		curRend = *curDeliveredRend
	}
	if rec.Plan.isSeparateAudio() && currentLangs.audioTrackID != "" {
		curMember, ok := findPlanAudioMember(rec.Plan, curTrack, curRend)
		if !ok {
			curMember, ok = defaultPlanAudioMember(rec.Plan)
		}
		if !ok || curMember.TrackID != currentLangs.audioTrackID {
			return errMoveAudioChanged
		}
	}

	currentStream := rec.Plan.Streams[expectedActive]
	if currentStream.Fallback != nil && currentStream.Fallback.Hash != "" {
		oldFallbackHash = currentStream.Fallback.Hash
	}
	if currentStream.LengthMs > 0 {
		currentDurationMs = currentStream.LengthMs
	}

	chosen.conversion = final
	// As at Play: the subtitle wishes are decided against the sound the move sends.
	chosen.settleSubtitle(req, true)
	if !streamMoveCompatible(rec.Plan, currentStream, currentDurationMs, currentLangs, chosen) {
		return errMoveIncompatible
	}
	started := answer(req, chosen, nil, startMs)
	started.Why = namedLimits(req.MaxPicture, req.ServerPicture, started.Why)
	nextPlan := planOf(chosen, started)
	nextName := nextStreamName(rec.Plan)
	newStream := nextPlan.Streams[pictureStream]
	if newStream.LengthMs <= 0 {
		newStream.LengthMs = candidateDurationMs(final)
	}

	// Preserve existing streams (never splice encoders into an existing key)
	// and keep the original Play decision's PlannedHow and Escalation locks.
	// Transition cleanly from separate-audio to combined so main.m3u8, active
	// stream routing, and selectedAudioTrackId stay consistent.
	wasSeparate := rec.Plan.isSeparateAudio()
	merged := rec.Plan
	if merged.Streams == nil {
		merged.Streams = map[string]PlanStream{}
	}
	merged.Streams[nextName] = newStream
	merged.ActiveStream = nextName
	merged.Revision = max(merged.Revision, escalationPlanRevision, nextPlan.Revision)
	merged.Delivery = "hls"
	merged.SeparateAudio = false
	merged.AudioGroups = nil
	merged.CombinedReason = ""
	merged.Location = nextPlan.Location
	merged.Key = nextPlan.Key
	merged.Token = nextPlan.Token
	merged.Size = nextPlan.Size
	merged.Extension = nextPlan.Extension
	merged.MimeType = nextPlan.MimeType
	merged.CopyID = nextPlan.CopyID
	merged.StartMs = startMs
	merged.WebVTT = nextPlan.WebVTT
	merged.Derived = nextPlan.Derived
	merged.Bitmap = nextPlan.Bitmap
	merged.BitmapOffered = nextPlan.BitmapOffered
	merged.TextSubtitles = nextPlan.TextSubtitles
	merged.TextSubtitlesOffered = nextPlan.TextSubtitlesOffered
	merged.SubtitleTracks = nextPlan.SubtitleTracks
	merged.Reencoded = nextPlan.Reencoded
	merged.BoundedFallback = nextPlan.BoundedFallback
	merged.SelectedAudioTrackID = nextPlan.SelectedAudioTrackID
	merged.SelectedSubtitleTrackID = nextPlan.SelectedSubtitleTrackID
	merged.SubtitleWishes = nextPlan.SubtitleWishes
	if merged.PlannedHow == nil {
		planned := HowOf(started)
		merged.PlannedHow = &planned
	}
	rec.Plan = merged

	newHow := HowOf(started)
	newHowRaw, err := json.Marshal(newHow)
	if err != nil {
		return err
	}
	newPlanRaw, err := json.Marshal(rec)
	if err != nil {
		return err
	}

	failed := slices.Clone(existingFailed)
	toBlock := append([]string{currentKey}, triedFailed...)
	if oldFallbackHash != "" {
		toBlock = append(toBlock, "hls:"+oldFallbackHash)
	}
	for _, k := range toBlock {
		if k != "" && !slices.Contains(failed, k) {
			failed = append(failed, k)
		}
	}
	lost := slices.Clone(existingLost)
	if chosen.copy.Reading.Picture != nil {
		for _, item := range lostProperties(*chosen.copy.Reading.Picture, final.made, true) {
			if !slices.Contains(lost, item) {
				lost = append(lost, item)
			}
		}
	}

	if _, err := tx.Exec(ctx, `UPDATE playbacks SET
			version_id = $2::uuid,
			plan = $3::jsonb,
			file_start_ms = $4,
			length_ms = $5,
			delivery_revision = delivery_revision + 1,
			delivered_how = $6::jsonb,
			delivered_audio_track_id = NULL,
			delivered_hls_rendition_id = NULL,
			fallback_reason = $7,
			fallback_lost = $8,
			failed_configs = $9,
			incident_used_ms = NULL,
			incident_at = NULL,
			incident_count = 0,
			healthy_since = NULL,
			healthy_from_ms = NULL,
			made_ms = NULL,
			made_at = NULL,
			recovery_ms = NULL,
			recovery_at = NULL,
			spent_ms = NULL,
			spent_at = NULL,
			behind_warned_at = NULL,
			behind_flagged_at = NULL
		WHERE id = $1::uuid`,
		playbackID, chosen.version.ID, newPlanRaw, chosen.copy.StartMs, chosen.version.LengthMs,
		newHowRaw, bottleneck.fallbackReason(), lost, failed); err != nil {
		return err
	}
	// Retire this playback's viewing of every superseded stream spec (including
	// never-watched separate-audio specs and any fallback spec) so in-flight
	// asks cannot start work on retired renditions and unshared workers are
	// freed without interrupting the new stream or other viewers.
	if service.Making != nil {
		stopped := map[string]bool{newStream.Hash: true}
		retireHash := func(hash, readingID string) error {
			if hash == "" || stopped[hash] {
				return nil
			}
			stopped[hash] = true
			return service.Making.RetireSpecTx(ctx, tx, playbackID, profileID, compact(readingID), hash)
		}
		if err := retireHash(oldHash, currentStream.ReadingID); err != nil {
			return fmt.Errorf("stopping retired stream spec: %w", err)
		}
		if err := retireHash(oldFallbackHash, currentStream.ReadingID); err != nil {
			return fmt.Errorf("stopping retired stream spec: %w", err)
		}
		if wasSeparate {
			for _, st := range rec.Plan.Streams {
				if st.Spec.AudioOnly {
					if err := retireHash(st.Hash, st.ReadingID); err != nil {
						return fmt.Errorf("stopping retired audio stream spec: %w", err)
					}
				}
			}
		}
	}
	service.linkLog(link).Warn("playback escalated to a new rendition stream",
		"from_stream", expectedActive, "to_stream", nextName,
		"from_spec", oldHash, "to_spec", newStream.Hash, "version", chosen.version.ID,
		"position_ms", startMs, "bottleneck", string(bottleneck), "cause", because.why,
		"prepared", final.prepared, "codec", newHow.Picture.Codec, "shown", newHow.Picture.Shown,
		"width", newHow.Picture.Width, "height", newHow.Picture.Height)
	return nil
}
