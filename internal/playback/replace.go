package playback

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"

	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

type replacedPlayback struct {
	id   string
	plan Plan
}

// liveTitlePlaybacks returns the viewer's live playbacks of titleID on their
// device, most recently reported first, so a track switch replacing one can
// free its unshared work and reuse its unchanged-worker admission baseline.
func (service *Service) liveTitlePlaybacks(ctx context.Context, who Who, titleID string) ([]replacedPlayback, error) {
	if service.Pool == nil || who.DeviceID == "" || who.ProfileID == "" || titleID == "" {
		return nil, nil
	}
	rows, err := service.Pool.Query(ctx, `SELECT id::text, plan FROM playbacks
		WHERE device_id = $1::uuid AND profile_id = $2::uuid AND title_id = $3::uuid AND `+liveSQL(4)+`
		ORDER BY reported_at DESC, id DESC`,
		who.DeviceID, who.ProfileID, titleID, service.silenceMs())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []replacedPlayback
	for rows.Next() {
		var id string
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		var plan Plan
		if err := json.Unmarshal(raw, &plan); err != nil {
			slog.Warn("decoding live playback plan failed; skipping replacement candidate", "playback", id, "device", who.DeviceID, "error", err)
			continue
		}
		found = append(found, replacedPlayback{id: id, plan: plan})
	}
	return found, rows.Err()
}

// primaryVideoStream returns the playback plan's video stream ("v" for separate
// video and audio, "p" for combined delivery).
func primaryVideoStream(plan Plan) (PlanStream, bool) {
	if plan.SeparateAudio {
		s, ok := plan.Streams[videoStream]
		return s, ok
	}
	s, ok := plan.Streams[pictureStream]
	return s, ok
}

// replacementFor returns the live playback on the same device and title that
// made replaces, if any. Its session and spec hash exclude the replaced
// playback's own unshared jobs from counting as busy; its admitted worker
// baseline is attached only when made is no heavier than what was admitted.
func replacementFor(live []replacedPlayback, made spec.Spec) *transcode.Replacement {
	newMem, _, newPriceErr := made.Price()
	var roomOnly *transcode.Replacement
	for _, each := range live {
		if each.plan.Delivery != "hls" {
			continue
		}
		stream, ok := each.plan.activePlanStream()
		if !ok {
			continue
		}
		if roomOnly == nil {
			roomOnly = &transcode.Replacement{PlaySessionID: each.id, SpecHash: stream.Hash}
		}
		if stream.Admitted == nil || stream.OutputVersion != spec.OutputVersion {
			continue
		}
		if !compatibleReplacement(stream.Spec, made, newMem, newPriceErr) {
			continue
		}
		return &transcode.Replacement{
			PlaySessionID: each.id,
			SpecHash:      stream.Hash,
			Admitted:      stream.Admitted,
		}
	}
	return roomOnly
}

// audioReplacementFor returns the replaced playback's session ID without a
// single SpecHash filter so readCapacity marks any unshared audio job belonging
// to that session as Own during replacement admission (including at audioBound).
func audioReplacementFor(live []replacedPlayback) *transcode.Replacement {
	for _, each := range live {
		if each.plan.Delivery == "hls" {
			return &transcode.Replacement{PlaySessionID: each.id}
		}
	}
	return nil
}

// compatibleReplacement reports whether next stays within the cost, memory,
// shareability, and capacity-class envelope of the live conversion prev it
// replaces. Switching audio or subtitles on a playing title stays inside this
// envelope; upgrading to a heavier rendition, copy-to-reencode, or on-demand
// prepared above live does not.
func compatibleReplacement(prev, next spec.Spec, nextMem int64, nextPriceErr error) bool {
	if nextPriceErr != nil {
		return false
	}
	prevMem, _, prevPriceErr := prev.Price()
	if prevPriceErr != nil {
		return false
	}
	if next.Cost() > prev.Cost()+1e-9 {
		return false
	}
	if nextMem > prevMem {
		return false
	}
	if !next.Copy && next.Recode != "" && prev.Recode == "" {
		return false
	}
	if prev.Encoder != next.Encoder {
		return false
	}
	return compatibleClass(prev.CapacityClass(), next.CapacityClass())
}

// compatibleClass allows the same capacity class or a step from a prepared
// class down to its live counterpart, preventing cross-class capacity leakage
// (for example, an SDR class rating waiving a lowered tone-map class rating).
func compatibleClass(prev, next string) bool {
	if prev == next {
		return true
	}
	return strings.HasPrefix(prev, "prepared-") && strings.HasPrefix(next, "live-") &&
		strings.TrimPrefix(prev, "prepared-") == strings.TrimPrefix(next, "live-")
}
