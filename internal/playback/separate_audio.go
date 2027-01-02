package playback

import (
	"fmt"
	"slices"
	"strings"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/spec"
	"jellyscale/internal/transcode"
)

// Stream names for separate video and audio HLS delivery.
const (
	videoStream = "v"
)

// PlanAudioGroup is one codec-homogeneous EXT-X-MEDIA TYPE=AUDIO group and the
// #EXT-X-STREAM-INF attributes pairing it with the shared video-only stream.
type PlanAudioGroup struct {
	GroupID    string            `json:"groupId"`
	AudioCodec string            `json:"audioCodec"`
	Variant    string            `json:"variant"`
	Members    []PlanAudioMember `json:"members"`
}

// PlanAudioMember is one playable EXT-X-MEDIA entry inside a PlanAudioGroup.
type PlanAudioMember struct {
	Stream          string `json:"stream"`
	TrackID         string `json:"trackId"`
	HLSRenditionID  string `json:"hlsRenditionId"`
	Name            string `json:"name"`
	Language        string `json:"language"`
	Codec           string `json:"codec"`
	Channels        int    `json:"channels"`
	ChannelsAttr    string `json:"channelsAttr"`
	Default         bool   `json:"default"`
	Autoselect      bool   `json:"autoselect"`
	Characteristics string `json:"characteristics,omitempty"`
}

func (device Device) audioOverHLS() []AudioCapability {
	if device.HLS != nil && device.HLS.Audio != nil {
		return device.HLS.Audio
	}
	return device.Audio
}

// AudioHLSRendition mirrors one playable EXT-X-MEDIA entry for a track across
// one compatible codec GROUP-ID.
type AudioHLSRendition struct {
	HLSRenditionID string `json:"hlsRenditionId"`
	GroupID        string `json:"groupId"`
	Name           string `json:"name"`
	Codec          string `json:"codec"`
	Channels       int    `json:"channels"`
}

// separateAudioMember is one playable logical audio track inside a
// separate-audio plan.
type separateAudioMember struct {
	pos          int
	track        collection.Track
	readingTrack media.Track
	stream       spec.Stream
	nativeCopy   bool
	isSelected   bool
	isCommentary bool
	isAD         bool
	lang         string
	name         string
	charAttr     string
}

// separateAudioPlan holds the video-only spec, all playable audio streams,
// codec groups, and TrackDelivery metadata for a separate-AV HLS playback.
type separateAudioPlan struct {
	videoSpec       spec.Spec
	videoFallback   *spec.Spec
	streams         map[string]PlanStream
	groups          []PlanAudioGroup
	selectedStream  string
	selectedGroupID string
	selectedRendID  string
	trackEntries    map[string]TrackSent
	primaryVariant  string
	videoAdmitted   *transcode.AdmittedBasis
	audioAdmitted   *transcode.AdmittedBasis
	// stereo is this plan with its surround sound converted to stereo instead,
	// or nil where nothing was made surround for sound apart.
	stereo *separateAudioPlan
}

// planSeparateAudio decides whether a converted HLS playback should be served
// as separate video (v) and audio (a<n>) streams. When
// staying combined, it returns nil and a fixed fallback reason for explain and
// simulate.
func planSeparateAudio(device Device, version collection.Version, found collection.Copy, converted *conversion, maxBitrate int64) (*separateAudioPlan, string) {
	// A re-encoded picture plans its converted sound for the combined stream, as
	// stereo AAC; sent apart with no data cap, it is converted as this device
	// takes it instead. Where that is surround, the stereo plan is kept too, for
	// when the larger sound cannot be started.
	ownSound := converted.reencoded && maxBitrate == 0 && converted.made.AudioCopy == ""
	plan, reason := planSound(device, version, found, converted, maxBitrate, ownSound)
	if ownSound && plan != nil && plan.streams[plan.selectedStream].Spec.AudioEncodeChannels > convertedAudioChannels {
		plan.stereo, _ = planSound(device, version, found, converted, maxBitrate, false)
	}
	return plan, reason
}

// planSound plans the streams. ownSound converts the sound as the device takes
// it rather than as the combined stream would.
func planSound(device Device, version collection.Version, found collection.Copy, converted *conversion, maxBitrate int64, ownSound bool) (*separateAudioPlan, string) {
	if (converted.prepared || converted.made.Prepared) && !converted.preparedVideo {
		return nil, "prepared-rendition"
	}
	if converted.made.AudioIndex < 0 {
		return nil, "no-audio"
	}
	if !isSupportedSeparateAudioCodec(converted.sound.Codec) {
		return nil, "audio-codec-combined"
	}
	if maxBitrate > 0 && (converted.made.AudioCopy != "" || (converted.made.AudioEncode != "" && converted.made.AudioEncode != "aac")) {
		return nil, "capped-audio"
	}
	videoStartTicks := converted.firstKeyframe
	if !converted.reencoded && len(found.Keyframes) > 0 {
		videoStartTicks = found.Keyframes[0]
	}
	source := spec.Source{
		ID:           compact(found.ID),
		ETag:         found.Token,
		Container:    found.Container,
		Size:         found.Size,
		RunTimeTicks: lengthOf(version) * ticksPerMs,
		Streams:      found.Reading.Streams(),
	}
	if !converted.reencoded {
		source.Keyframes = found.Keyframes
		source.VideoEnd = found.VideoEndTicks
	}

	selectedPos := slices.IndexFunc(version.Tracks, func(t collection.Track) bool { return t.ID == converted.soundID })
	if selectedPos < 0 || selectedPos >= len(found.Reading.Tracks) {
		return nil, "no-audio"
	}
	selectedTrack := version.Tracks[selectedPos]
	// For a prepared separate video-only rendition, keep reusing the prepared
	// video by encoding a misaligned or unknown-start audio track onto the
	// shared regular grid instead of abandoning the video for combined delivery.
	if converted.made.AudioCopy != "" && !converted.preparedVideo && !audioTrackAligned(found, selectedPos, selectedTrack, videoStartTicks) {
		return nil, "audio-start-offset"
	}

	var members []separateAudioMember
	excluded := map[string]TrackSent{}
	for pos, track := range version.Tracks {
		if track.Kind != "audio" || track.Beside {
			continue
		}
		if pos >= len(found.Reading.Tracks) {
			excluded[track.ID] = TrackSent{TrackID: track.ID, Delivery: "unavailable", Reason: "not-yet"}
			continue
		}
		rt := found.Reading.Tracks[pos]
		st := rt.Stream()
		isSelected := track.ID == converted.soundID
		if !isSelected && device.cannot(version.ID, track.ID) {
			excluded[track.ID] = TrackSent{TrackID: track.ID, Delivery: "unavailable", Reason: "cannot-play"}
			continue
		}
		copyable := canCopySeparateAudio(device, st, track, maxBitrate)
		aligned := audioTrackAligned(found, pos, track, videoStartTicks)
		if !isSelected {
			// Lossless, immersive, or non-group codecs that the device can play
			// natively and misaligned copyable tracks stay new-play so switching
			// never silently degrades fidelity or breaks the shared timeline origin.
			if isLosslessOrPassthroughAudio(track.Codec) && !copyable {
				excluded[track.ID] = TrackSent{TrackID: track.ID, Delivery: "unavailable", Reason: "not-yet"}
				continue
			}
			if copyable && !isSupportedSeparateAudioCodec(track.Codec) {
				excluded[track.ID] = TrackSent{TrackID: track.ID, Delivery: "unavailable", Reason: "not-yet"}
				continue
			}
			if copyable && !aligned {
				excluded[track.ID] = TrackSent{TrackID: track.ID, Delivery: "unavailable", Reason: "not-yet"}
				continue
			}
		}
		commFlag, adFlag := media.TitleFlags(track.Title)
		isCommentary := track.Commentary || commFlag
		isAD := track.AudioDescription || adFlag
		charAttr := ""
		if isAD {
			charAttr = "public.accessibility.describes-video"
		}
		members = append(members, separateAudioMember{
			pos:          pos,
			track:        track,
			readingTrack: rt,
			stream:       st,
			nativeCopy:   copyable && aligned && (!isSelected || converted.made.AudioCopy != ""),
			isSelected:   isSelected,
			isCommentary: isCommentary,
			isAD:         isAD,
			lang:         spec.BCP47Language(track.Language),
			name:         audioDisplayName(track, isCommentary, isAD),
			charAttr:     charAttr,
		})
	}

	if len(members) == 0 {
		return nil, "no-audio"
	}
	if !converted.reencoded && len(members) <= 1 {
		return nil, "single-audio-copy"
	}

	// Disambiguate display names against final assigned names so every
	// EXT-X-MEDIA entry in a GROUP-ID has a unique NAME even when a track title
	// matches a generated suffix like "2".
	usedNames := map[string]bool{}
	for i := range members {
		base := members[i].name
		name := base
		for n := 2; usedNames[name]; n++ {
			name = fmt.Sprintf("%s (%d)", base, n)
		}
		members[i].name = name
		usedNames[name] = true
	}

	// Choose compatible codec groups (each codec gets its own GROUP-ID so
	// incompatible codecs never share a group).
	primaryCodec := converted.sound.Codec
	if ownSound {
		primaryCodec, _, _ = device.convertedSound(selectedTrack)
	}
	groupCodecs := chooseAudioGroupCodecs(device, members, primaryCodec, maxBitrate)
	if len(groupCodecs) == 0 {
		return nil, "no-supported-audio-group"
	}
	multiGroup := len(groupCodecs) > 1

	// Build video-only spec: AudioIndex=-1, zero audio fields so audio changes
	// never alter video identity.
	videoSpec := converted.made
	if converted.preparedVideo {
		videoSpec.Prepared = true
	}
	videoSpec.AudioIndex = -1
	videoSpec.AudioCopy = ""
	videoSpec.AudioEncode = ""
	videoSpec.AudioEncodeChannels = 0
	videoSpec.AudioBitrate = 0
	videoSpec.AudioOnly = false
	videoSpec.AudioLayout = ""
	videoSpec.AudioOriginTicks = nil
	var videoFallback *spec.Spec
	if converted.fallback != nil {
		fb := *converted.fallback
		fb.AudioIndex = -1
		fb.AudioCopy = ""
		fb.AudioEncode = ""
		fb.AudioEncodeChannels = 0
		fb.AudioBitrate = 0
		fb.AudioOnly = false
		fb.AudioLayout = ""
		fb.AudioOriginTicks = nil
		videoFallback = &fb
	}

	var originPtr *int64
	if !converted.reencoded && len(found.Keyframes) > 0 {
		orig := found.Keyframes[0]
		originPtr = &orig
	}

	streams := map[string]PlanStream{}
	groups := make([]PlanAudioGroup, 0, len(groupCodecs))
	byTrack := map[string][]AudioHLSRendition{}
	selectedStream, selectedGroupID, selectedRendID := "", "", ""
	audioIdx := 0

	for _, gCodec := range groupCodecs {
		groupID := "audio-" + gCodec
		rfcCodec := spec.AudioCodecString(spec.Stream{Codec: gCodec, Profile: "LC"})
		if rfcCodec == "" {
			continue
		}
		groupMembers := make([]PlanAudioMember, 0, len(members))
		var maxAudioBitrate int64
		for _, m := range members {
			streamName := fmt.Sprintf("a%d", audioIdx)
			audioIdx++

			ap := spec.AudioParams{
				SourceID:    compact(found.ID),
				AudioIndex:  m.readingTrack.Index,
				LengthMs:    converted.lengthMs,
				CopyLayout:  !converted.reencoded,
				OriginTicks: originPtr,
			}
			var channels int
			var bitrate int64
			copiedHere := m.nativeCopy && strings.EqualFold(m.track.Codec, gCodec) && maxBitrate == 0
			if copiedHere {
				ap.AudioCodecs = []string{m.track.Codec}
				ap.MaxAudioChannels = m.track.Channels
				channels = m.track.Channels
				bitrate = m.readingTrack.BitRate
				if bitrate <= 0 {
					bitrate = 640_000
				}
			} else {
				encChannels, encBitrate := encodeTargetForGroup(device, gCodec, m.track.Channels)
				matchesPlanned := !ownSound && gCodec == converted.sound.Codec && (converted.made.AudioEncode == "" || converted.made.AudioEncode == gCodec)
				if matchesPlanned && (maxBitrate > 0 || m.isSelected) {
					if converted.made.AudioEncodeChannels > 0 {
						encChannels = converted.made.AudioEncodeChannels
					} else if converted.sound.Channels > 0 {
						encChannels = converted.sound.Channels
					} else {
						encChannels = convertedAudioChannels
					}
					if converted.made.AudioBitrate > 0 && (converted.made.AudioEncode != "" || encChannels <= 2) {
						encBitrate = converted.made.AudioBitrate
					} else if encChannels <= 2 {
						encBitrate = convertedAudioBitrate
					} else if gCodec == "eac3" || gCodec == "ac3" {
						encBitrate = surroundBitrate
					} else {
						encBitrate = aacSurroundBitrate
					}
					if !m.isSelected && m.track.Channels > 0 && m.track.Channels <= 2 && encChannels > 2 {
						encChannels = convertedAudioChannels
						encBitrate = convertedAudioBitrate
					}
				}
				ap.AudioEncode = gCodec
				ap.AudioChannels = encChannels
				ap.AudioBitrate = encBitrate
				channels = encChannels
				bitrate = encBitrate
			}
			audioSpec, err := spec.NewAudioSpec(version.ID, ap, source)
			if err != nil {
				return nil, "audio-layout-unavailable"
			}
			// If NewAudioSpec did not copy when we expected a copy (for example
			// unknown bitrate exceeding the safety cap), align reported metadata.
			if audioSpec.AudioCopy == "" && copiedHere {
				copiedHere = false
				encChannels, encBitrate := encodeTargetForGroup(device, gCodec, m.track.Channels)
				channels, bitrate = encChannels, encBitrate
			}
			if bitrate > maxAudioBitrate {
				maxAudioBitrate = bitrate
			}
			channelsAttr := formatChannelsAttr(m.track, m.readingTrack.Profile, copiedHere, channels)
			stableID := m.track.ID
			if multiGroup {
				stableID = m.track.ID + "." + gCodec
			}
			autoselect := !m.isCommentary || m.isSelected
			streams[streamName] = PlanStream{
				Spec:          audioSpec,
				Hash:          audioSpec.Hash(),
				OutputVersion: spec.OutputVersion,
				ReadingID:     version.ID,
				IndexDigest:   converted.digest,
				LengthMs:      converted.lengthMs,
				Estimated:     converted.estimated,
				StreamStartMs: converted.streamStartMs,
			}
			groupMembers = append(groupMembers, PlanAudioMember{
				Stream:          streamName,
				TrackID:         m.track.ID,
				HLSRenditionID:  stableID,
				Name:            m.name,
				Language:        m.lang,
				Codec:           gCodec,
				Channels:        channels,
				ChannelsAttr:    channelsAttr,
				Default:         m.isSelected,
				Autoselect:      autoselect,
				Characteristics: m.charAttr,
			})
			byTrack[m.track.ID] = append(byTrack[m.track.ID], AudioHLSRendition{
				HLSRenditionID: stableID,
				GroupID:        groupID,
				Name:           m.name,
				Codec:          gCodec,
				Channels:       channels,
			})
			if m.isSelected && selectedStream == "" {
				selectedStream = streamName
				selectedGroupID = groupID
				selectedRendID = stableID
			}
		}
		variant := spec.VideoStreamInf(videoSpec, source, rfcCodec, groupID, maxAudioBitrate)
		groups = append(groups, PlanAudioGroup{
			GroupID:    groupID,
			AudioCodec: rfcCodec,
			Variant:    variant,
			Members:    groupMembers,
		})
	}

	if len(groups) == 0 || selectedStream == "" {
		return nil, "no-audio"
	}

	// Prefer the group matching the selected sound's codec as the primary group
	// mirrored at the top level of TrackDelivery.
	primaryIdx := 0
	for i, g := range groups {
		if strings.TrimPrefix(g.GroupID, "audio-") == primaryCodec {
			primaryIdx = i
			for _, m := range g.Members {
				if m.Default {
					selectedStream = m.Stream
					selectedGroupID = g.GroupID
					selectedRendID = m.HLSRenditionID
				}
			}
			break
		}
	}

	streams[videoStream] = PlanStream{
		Spec:          videoSpec,
		Hash:          videoSpec.Hash(),
		OutputVersion: spec.OutputVersion,
		ReadingID:     version.ID,
		IndexDigest:   converted.digest,
		LengthMs:      converted.lengthMs,
		Estimated:     converted.estimated,
		Reencoded:     converted.reencoded,
		StreamStartMs: converted.streamStartMs,
		Variant:       groups[primaryIdx].Variant,
	}
	if videoFallback != nil {
		streams[videoStream] = setFallback(streams[videoStream], *videoFallback, found.Reading.Picture)
	}

	trackEntries := map[string]TrackSent{}
	for id, entry := range excluded {
		trackEntries[id] = entry
	}
	// Order hlsRenditions primary-first so clients can read the default/selected
	// group entry at index 0.
	for _, m := range members {
		all := byTrack[m.track.ID]
		ordered := make([]AudioHLSRendition, 0, len(all))
		for _, r := range all {
			if r.GroupID == groups[primaryIdx].GroupID {
				ordered = append(ordered, r)
			}
		}
		for _, r := range all {
			if r.GroupID != groups[primaryIdx].GroupID {
				ordered = append(ordered, r)
			}
		}
		trackEntries[m.track.ID] = TrackSent{
			TrackID:       m.track.ID,
			Delivery:      "separate-stream",
			HLSRenditions: ordered,
		}
	}

	return &separateAudioPlan{
		videoSpec:       videoSpec,
		videoFallback:   videoFallback,
		streams:         streams,
		groups:          groups,
		selectedStream:  selectedStream,
		selectedGroupID: selectedGroupID,
		selectedRendID:  selectedRendID,
		trackEntries:    trackEntries,
		primaryVariant:  groups[primaryIdx].Variant,
	}, ""
}

func setFallback(ps PlanStream, fb spec.Spec, source *media.Picture) PlanStream {
	ps.Fallback = &PlanFallback{Spec: fb, Hash: fb.Hash(), Source: source}
	return ps
}

// syncSeparateSound keeps how.sound and how.why truthful when
// planSeparateAudio encodes audio beside a re-encoded picture unlike the
// combined stream would (either a misaligned/unknown-start track that cannot be
// copied beside a prepared rendition, or a surround codec chosen instead of the
// combined stream's stereo AAC).
func syncSeparateSound(converted *conversion) {
	if converted == nil || !converted.reencoded || converted.separate == nil {
		return
	}
	primary, ok := converted.separate.streams[converted.separate.selectedStream]
	if !ok || primary.Spec.AudioCopy != "" || primary.Spec.AudioEncode == "" {
		return
	}
	converted.sound.Sent = "converted"
	converted.sound.Codec = primary.Spec.AudioEncode
	converted.sound.Channels = primary.Spec.AudioEncodeChannels
	if converted.sound.Channels < converted.sound.FilmChannels {
		if !slices.Contains(converted.why, "fewer-channels") {
			converted.why = append(converted.why, "fewer-channels")
		}
	} else if slices.Contains(converted.why, "fewer-channels") {
		converted.why = slices.DeleteFunc(slices.Clone(converted.why), func(w string) bool {
			return w == "fewer-channels"
		})
	}
}

func chooseAudioGroupCodecs(device Device, members []separateAudioMember, primaryCodec string, maxBitrate int64) []string {
	declared := device.audioOverHLS()
	hasDeclared := func(codec string) bool {
		return slices.ContainsFunc(declared, func(a AudioCapability) bool { return a.Codec == codec })
	}
	if maxBitrate > 0 {
		if hasDeclared("aac") {
			return []string{"aac"}
		}
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(codec string) {
		if codec == "" || seen[codec] || !hasDeclared(codec) {
			return
		}
		switch codec {
		case "aac", "ac3", "eac3":
			seen[codec] = true
			out = append(out, codec)
		}
	}
	add(primaryCodec)
	for _, m := range members {
		if m.nativeCopy {
			add(m.track.Codec)
		}
	}
	// When a surround codec group is offered and the device also declares AAC,
	// include the parallel audio-aac group so clients can fall back cleanly.
	if (seen["eac3"] || seen["ac3"]) && hasDeclared("aac") {
		add("aac")
	}
	if len(out) == 0 && hasDeclared("aac") {
		add("aac")
	}
	slices.SortFunc(out, func(a, b string) int {
		return codecRank(a) - codecRank(b)
	})
	return out
}

func encodeTargetForGroup(device Device, codec string, sourceChannels int) (int, int64) {
	maxCh := 2
	for _, a := range device.audioOverHLS() {
		if a.Codec == codec && a.MaxChannels > maxCh {
			maxCh = a.MaxChannels
		}
	}
	switch codec {
	case "eac3", "ac3":
		if sourceChannels >= 6 && maxCh >= 6 {
			return 6, surroundBitrate
		}
		if sourceChannels <= 2 {
			return 2, convertedAudioBitrate
		}
		return min(sourceChannels, maxCh), surroundBitrate
	default:
		if sourceChannels >= 6 && maxCh >= 6 {
			return 6, aacSurroundBitrate
		}
		return convertedAudioChannels, convertedAudioBitrate
	}
}

func canCopySeparateAudio(device Device, stream spec.Stream, track collection.Track, maxBitrate int64) bool {
	return maxBitrate <= 0 && device.canCopyAudioOverHLS(stream, track)
}

func isSupportedSeparateAudioCodec(codec string) bool {
	switch strings.ToLower(codec) {
	case "aac", "ac3", "eac3":
		return true
	}
	return false
}

func isLosslessOrPassthroughAudio(codec string) bool {
	switch strings.ToLower(codec) {
	case "truehd", "dts", "dca", "dtshd", "alac", "flac", "mlp":
		return true
	}
	return strings.HasPrefix(strings.ToLower(codec), "pcm_")
}

func audioTrackAligned(found collection.Copy, pos int, track collection.Track, videoStartTicks int64) bool {
	if pos >= len(found.Reading.Tracks) {
		return false
	}
	rt := found.Reading.Tracks[pos]
	if rt.StartTicks == nil {
		// Unknown audio packet start (such as readings recorded before first
		// packet PTS probing) cannot be proved aligned for copied delivery.
		return false
	}
	return spec.AudioCopyAligned(float64(*rt.StartTicks)/1e7, float64(videoStartTicks)/1e7, track.Codec, rt.SampleRate)
}

func formatChannelsAttr(track collection.Track, profile string, copied bool, channels int) string {
	if copied && strings.EqualFold(track.Codec, "eac3") && strings.Contains(strings.ToLower(profile), "atmos") {
		return "16/JOC"
	}
	return fmt.Sprintf("%d", channels)
}

func audioDisplayName(track collection.Track, isCommentary, isAD bool) string {
	lang := spec.LanguageDisplayName(track.Language)
	title := sanitizeHLSName(strings.TrimSpace(track.Title))
	if lang == "" {
		if title != "" {
			return title
		}
		lang = "Unknown"
	}
	switch {
	case isAD:
		return lang + " (Audio Description)"
	case isCommentary:
		if title != "" && strings.Contains(strings.ToLower(title), "commentary") {
			return lang + " (" + title + ")"
		}
		return lang + " (Commentary)"
	default:
		if title != "" {
			if !strings.EqualFold(title, lang) {
				return lang + " (" + title + ")"
			}
		}
		return lang
	}
}

// sanitizeHLSName replaces characters forbidden in RFC 8216 section 4.2
// quoted-strings so API names and EXT-X-MEDIA NAME values match before
// uniqueness disambiguation runs.
func sanitizeHLSName(s string) string {
	return strings.NewReplacer(`"`, "'", "\r", " ", "\n", " ").Replace(s)
}

// hlsQuote formats an RFC 8216 section 4.2 quoted-string without Go's
// backslash/unicode escaping: double quotes and line breaks are replaced, and
// UTF-8 characters such as non-breaking spaces are written directly.
func hlsQuote(s string) string {
	return `"` + sanitizeHLSName(s) + `"`
}

// formatSeparateMasterPlaylist renders the RFC 8216bis v7 multivariant
// playlist for a separate video and audio HLS playback.
func formatSeparateMasterPlaylist(plan Plan) string {
	var out strings.Builder
	out.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n")
	video, hasVideo := plan.Streams[videoStream]
	if hasVideo {
		if offset := plan.StartMs - video.StreamStartMs; offset > 0 {
			fmt.Fprintf(&out, "#EXT-X-START:TIME-OFFSET=%.3f,PRECISE=YES\n", float64(offset)/1000)
		}
	}
	for _, group := range plan.AudioGroups {
		for _, member := range group.Members {
			defAttr, autoAttr := "NO", "NO"
			if member.Default {
				defAttr = "YES"
			}
			if member.Autoselect {
				autoAttr = "YES"
			}
			fmt.Fprintf(&out, "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=%s,NAME=%s,LANGUAGE=%s,CHANNELS=%s,DEFAULT=%s,AUTOSELECT=%s",
				hlsQuote(group.GroupID), hlsQuote(member.Name), hlsQuote(member.Language), hlsQuote(member.ChannelsAttr), defAttr, autoAttr)
			if member.Characteristics != "" {
				fmt.Fprintf(&out, ",CHARACTERISTICS=%s", hlsQuote(member.Characteristics))
			}
			fmt.Fprintf(&out, ",STABLE-RENDITION-ID=%s,URI=\"%s/index.m3u8\"\n",
				hlsQuote(member.HLSRenditionID), member.Stream)
		}
	}
	for _, group := range plan.AudioGroups {
		fmt.Fprintf(&out, "#EXT-X-STREAM-INF:%s\n%s/index.m3u8\n", group.Variant, videoStream)
	}
	return out.String()
}
