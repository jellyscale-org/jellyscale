package playback

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"jellyscale/internal/spec"
)

// Explanation is why a Play chose how a title reaches a device, or why it
// refused, from the facts the decision weighed. It holds fixed codes, codec
// names, numbers and version ids, and no path, link, message, name or anything
// a client typed, so it can be kept and shown to an operator.
type Explanation struct {
	// Delivery is what is sent; nil when nothing was.
	Delivery *Delivery `json:"delivery,omitempty"`
	// Refused is what the Play answered when nothing was sent.
	Refused      Refusal            `json:"refused,omitempty"`
	MaxBitrate   int64              `json:"maxBitrate,omitempty"` // The data cap the Play was held to.
	Versions     []VersionExplained `json:"versions"`
	MoreVersions int                `json:"moreVersions,omitempty"` // Versions left out to bound the record.
}

// Delivery is what is sent, and what was done to it.
type Delivery struct {
	VersionID      string           `json:"versionId"`
	Way            string           `json:"way"`              // file, remux, audio-conversion, live or prepared.
	Ranked         string           `json:"ranked,omitempty"` // Why it stands first of the ways the device permits.
	Why            []string         `json:"why,omitempty"`    // Why the Play converts, as it answers the player.
	Picture        DeliveredPicture `json:"picture"`
	Sound          DeliveredSound   `json:"sound"`
	Subtitle       string           `json:"subtitle,omitempty"`       // webvtt, recognised-webvtt or bitmap-cues, when one is sent beside.
	AudioLayout    string           `json:"audioLayout,omitempty"`    // separate or combined for HLS delivery.
	CombinedReason string           `json:"combinedReason,omitempty"` // Why an HLS delivery stayed combined.
}

// DeliveredPicture is the picture as sent. From is the film's own, when re-encoded.
type DeliveredPicture struct {
	Sent   string `json:"sent"` // as-it-is, dolby-vision-removed or re-encoded.
	Codec  string `json:"codec"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	Shown  string `json:"shown"`
	From   string `json:"from,omitempty"`
}

// DeliveredSound is the sound as sent. From is the film's own, when converted.
type DeliveredSound struct {
	Sent     string `json:"sent"` // as-it-is or converted.
	Codec    string `json:"codec,omitempty"`
	Channels int    `json:"channels,omitempty"`
	From     string `json:"from,omitempty"`
}

// VersionExplained is what the decision found of one version.
type VersionExplained struct {
	VersionID string  `json:"versionId"`
	Way       string  `json:"way,omitempty"` // What it sends, or would; "" for none.
	Refused   Refusal `json:"refused,omitempty"`
	Cause     string  `json:"cause,omitempty"` // The worker state or resource that refused it.
	// Rejected are the ways ranked above the one it sends, and why each wasn't;
	// every way when it sends none.
	Rejected []PassedOver `json:"rejected,omitempty"`
	Below    string       `json:"below,omitempty"` // Why it ranks below the version sent.
	// Evidence is nil for a version no copy of was read.
	Evidence *Evidence `json:"evidence,omitempty"`
}

// PassedOver is a way a version was not sent, and why.
type PassedOver struct {
	Way string `json:"way"`
	Why string `json:"why"`
}

// Evidence says how much the decision knew of the film.
type Evidence struct {
	Peak      string `json:"peak"`                // exact, bound or unmeasured.
	Index     string `json:"index"`               // usable, withdrawn or none.
	Estimated bool   `json:"estimated,omitempty"` // The re-encode's length is estimated.
}

// explainedVersions bounds a record: a title with more says how many it left out.
const explainedVersions = 8

// explanationOf lays out a decision from the candidates it weighed: sent is the
// one committed and started its answer, else sent is nil and refused is what the
// Play answered. It decides nothing.
func explanationOf(ctx context.Context, request Request, all []candidate, sent *candidate, started Started, refused Refusal) Explanation {
	seen := notesOn(ctx)
	explanation := Explanation{Refused: refused, MaxBitrate: request.MaxBitrate, Versions: []VersionExplained{}}
	if sent != nil {
		explanation.Delivery = seen.delivery(request, *sent, all, started)
		// The version sent comes first, so a long list never leaves it out.
		rest := slices.DeleteFunc(slices.Clone(all), func(each candidate) bool { return each.version.ID == sent.version.ID })
		all = append([]candidate{*sent}, rest...)
	}
	for i, each := range all {
		if i == explainedVersions {
			explanation.MoreVersions = len(all) - i
			break
		}
		explained := VersionExplained{VersionID: each.version.ID, Refused: each.refusal, Cause: each.cause.code}
		if each.conversion != nil || each.refusal == "" {
			explained.Way = wayName(each.conversion)
		}
		if each.copy.ID != "" {
			explained.Evidence = evidenceOf(each)
			explained.Rejected = seen.rejected(request, each)
		}
		if sent != nil && i > 0 {
			explained.Below = seen.below(request, *sent, each)
		}
		explanation.Versions = append(explanation.Versions, explained)
	}
	return explanation
}

// below is why a version that can play (or stepped down past a capacity-refused
// re-encode that would have beaten the sent untouched copy) ranks under the one
// sent.
func (seen *notes) below(request Request, sent, other candidate) string {
	if other.refusal != "" {
		return ""
	}
	if strings.EqualFold(sent.version.ID, request.VersionID) {
		return "another-version-asked"
	}
	sentDelivered := deliveredBy(request.Device, sent)
	if sentDelivered.kept && seen.refusedBeating(other.version.ID, sentDelivered) {
		return "unsustainable-reencode"
	}
	otherDelivered := deliveredBy(request.Device, other)
	// A kept picture no better than one without the language went first for it.
	if sentDelivered.kept && sentDelivered.audioHintMet && otherDelivered.kept && !otherDelivered.audioHintMet &&
		sentDelivered.compare(otherDelivered) >= 0 {
		return "preferred-language"
	}
	return cmp.Or(sentDelivered.decidedBy(otherDelivered), "listed-later")
}

// wayName is the way a version is sent: as the file, or by the conversion.
func wayName(converted *conversion) string {
	switch {
	case converted == nil:
		return "file"
	case converted.made.Prepared || converted.preparedVideo || (converted.separate != nil && converted.separate.videoSpec.Prepared):
		return "prepared"
	case converted.reencoded:
		return "live"
	case converted.sound.Sent == "converted":
		return "audio-conversion"
	}
	return "remux"
}

// liveWay names one re-encode of the picture, as ways passed over are listed.
func liveWay(codec, shown string, width, height int) string {
	return fmt.Sprintf("live %s %s %dx%d", codec, shown, width, height)
}

// passedName is how a way of the plan is listed: a copy is one way, whatever it
// does with the sound.
func passedName(option deliveryOption) string {
	switch option.kind {
	case deliverFile:
		return "file"
	case deliverLive:
		return liveWay(option.reencode.target.codec, option.shown, option.width, option.height)
	}
	return "copy"
}

// wayRank orders the ways as Play takes them: the file as it is, the picture
// copied, then the re-encodes, HDR before SDR, the larger first, in the engine's
// order of codecs.
type wayRank struct{ step, sdr, area, codec int }

func (at wayRank) compare(other wayRank) int {
	return cmp.Or(cmp.Compare(at.step, other.step), cmp.Compare(at.sdr, other.sdr),
		cmp.Compare(other.area, at.area), cmp.Compare(at.codec, other.codec))
}

// noRank is after every way: what a version that sends nothing ranks below.
var noRank = wayRank{step: math.MaxInt}

func liveRank(codec, shown string, area int) wayRank {
	at := wayRank{step: 2, area: area, codec: slices.Index(spec.HDRCodecs(), codec)}
	if shown == "sdr" {
		at.sdr = 1
	}
	return at
}

func rankOfOption(option deliveryOption) wayRank {
	switch option.kind {
	case deliverFile:
		return wayRank{}
	case deliverLive:
		return liveRank(option.reencode.target.codec, option.shown, option.width*option.height)
	}
	return wayRank{step: 1}
}

// rankOfRejected is where a way the device or the film rules out would rank: a
// picture kind with no size ranks as if its largest.
func rankOfRejected(rejected deliveryRejection) wayRank {
	switch {
	case rejected.kind == deliverFile:
		return wayRank{}
	case rejected.kind != deliverLive:
		return wayRank{step: 1}
	case rejected.target.codec == "":
		return wayRank{step: 2, area: math.MaxInt}
	}
	return liveRank(rejected.target.codec, rejected.target.shown, math.MaxInt)
}

// rankOf is the rank of the way the candidate sends, or would.
func rankOf(each candidate) wayRank {
	switch converted := each.conversion; {
	case converted == nil && each.refusal != "":
		return noRank
	case converted == nil:
		return wayRank{}
	case converted.reencoded:
		return liveRank(converted.picture.Codec, converted.picture.Shown, converted.picture.Width*converted.picture.Height)
	}
	return wayRank{step: 1}
}

// rejected lists the ways that rank above the one the version sends, or would,
// and why each was passed over; every way when it sends none.
func (seen *notes) rejected(request Request, each candidate) []PassedOver {
	failures := seen.failures[each.version.ID]
	plan := planFor(request.Device, each.version, each.copy, each.picks, failures)
	sends := rankOf(each)
	type ranked struct {
		at wayRank
		PassedOver
	}
	var list []ranked
	for _, out := range plan.rejected {
		at := rankOfRejected(out)
		if at.compare(sends) >= 0 {
			continue
		}
		way := "file"
		switch {
		case out.kind == deliverRemux:
			way = "copy"
		case out.kind == deliverLive:
			way = strings.TrimSpace(strings.Join([]string{"live", out.target.codec, out.target.shown}, " "))
		}
		why := out.why
		if why == "no-keyframe-index" && each.copy.IndexWithdrawn {
			why = "keyframe-index-withdrawn"
		}
		list = append(list, ranked{at, PassedOver{way, why}})
	}
	for _, option := range plan.options {
		if at := rankOfOption(option); at.compare(sends) < 0 {
			list = append(list, ranked{at, PassedOver{passedName(option), seen.why(request, each, option, failures)}})
		}
	}
	slices.SortStableFunc(list, func(a, b ranked) int { return a.at.compare(b.at) })
	var passed []PassedOver
	for _, entry := range list {
		passed = append(passed, entry.PassedOver)
	}
	if why := seen.noted(each.version.ID, "prepared"); why != "" && sends.step == 2 {
		passed = append(passed, PassedOver{"prepared", why})
	}
	return passed
}

// why is why a way the device permits, ranked above the one sent, was not sent:
// what the decision noted of it, else what the request or the cap rules out. A
// way with no reason here is a gap in the record, and says so.
func (seen *notes) why(request Request, each candidate, option deliveryOption, failures reencodeFailures) string {
	if why := seen.noted(each.version.ID, passedName(option)); why != "" {
		return why
	}
	capped := request.MaxBitrate > 0
	switch {
	case request.RenditionID != nil:
		return "rendition-asked"
	case capped && option.kind == deliverLive && !slices.ContainsFunc(
		automaticReencodeOptions(request.Device, *each.copy.Reading.Picture, request.MaxBitrate, failures),
		func(within reencodeOption) bool {
			return rankOfOption(option) == liveRank(within.target.codec, within.target.shown, within.width*within.height)
		}):
		return "data-cap"
	case capped && option.kind != deliverLive && each.capReason != "":
		return "data-cap-" + dashed(each.capReason)
	case each.conversion == nil && each.refusal != "":
		return dashed(cmp.Or(each.cause.code, string(each.refusal)))
	}
	return "unexplained"
}

// delivery is what is sent of the committed candidate, and what was done to it.
func (seen *notes) delivery(request Request, sent candidate, all []candidate, started Started) *Delivery {
	sends := rankOf(sent)
	plan := planFor(request.Device, sent.version, sent.copy, sent.picks, seen.failures[sent.version.ID])
	left := slices.DeleteFunc(plan.options, func(option deliveryOption) bool { return rankOfOption(option).compare(sends) < 0 })
	ranked := rankedBecause(left)
	if request.RenditionID == nil && !strings.EqualFold(sent.version.ID, request.VersionID) {
		if across := seen.versionRanked(request, sent, all); across != "" {
			ranked = across
		}
	}
	film := sent.copy.Reading.Picture
	delivery := &Delivery{VersionID: started.VersionID, Way: wayName(sent.conversion), Ranked: ranked,
		Why: append([]string(nil), started.Why...),
		Picture: DeliveredPicture{Sent: "as-it-is", Codec: started.Picture.Codec, Width: started.Picture.Width,
			Height: started.Picture.Height, Shown: started.Picture.Shown},
		Sound: DeliveredSound{Sent: started.Sound.Sent, Codec: started.Sound.Codec, Channels: started.Sound.Channels}}
	switch converted := sent.conversion; {
	case converted == nil:
		// A file sends every track as it is: the one heard is the pick, else the default.
		heard := sent.picks.audio
		if heard.ID == "" {
			heard, _ = defaultAudio(sent.version)
		}
		delivery.Sound.Codec, delivery.Sound.Channels = heard.Codec, heard.Channels
	case converted.reencoded:
		delivery.Picture.Sent = "re-encoded"
		delivery.Picture.From = fmt.Sprintf("%s %dx%d %s", film.Codec, film.Width, film.Height, film.HDR())
	case converted.made.StripDolbyVision:
		delivery.Picture.Sent = "dolby-vision-removed"
	}
	if converted := sent.conversion; converted != nil {
		if converted.separate != nil {
			delivery.AudioLayout = "separate"
		} else {
			delivery.AudioLayout = "combined"
			delivery.CombinedReason = converted.combinedReason
		}
	}
	if started.Sound.Sent == "converted" {
		delivery.Sound.From = fmt.Sprintf("%s %dch", started.Sound.FilmCodec, started.Sound.FilmChannels)
	}
	switch {
	case started.SelectedSubtitleTrackID != "" && slices.ContainsFunc(started.Subtitles, func(track TrackSent) bool {
		return track.TrackID == started.SelectedSubtitleTrackID && track.Delivery == "bitmap-cues"
	}):
		delivery.Subtitle = "bitmap-cues"
	case sent.webVTT != nil && sent.picks.subtitle.Derived:
		delivery.Subtitle = "recognised-webvtt"
	case sent.webVTT != nil:
		delivery.Subtitle = "webvtt"
	}
	return delivery
}

// versionRanked names the fidelity, audio-preservation, or sustainability
// reason when automatic selection weighed an untouched picture against a
// re-encode of another version, or "" to keep the winning version's own option
// ranking.
func (seen *notes) versionRanked(request Request, sent candidate, all []candidate) string {
	sentDelivered := deliveredBy(request.Device, sent)
	if sentDelivered.kept {
		for _, other := range all {
			if other.version.ID == sent.version.ID || other.copy.ID == "" {
				continue
			}
			if seen.refusedBeating(other.version.ID, sentDelivered) {
				return "unsustainable-reencode"
			}
			if !isCapacityRefusal(other.refusal) || other.conversion == nil || !other.conversion.reencoded {
				continue
			}
			if beats, _ := reencodeBeatsKept(deliveredBy(request.Device, other), sentDelivered); beats {
				return "unsustainable-reencode"
			}
		}
	}
	for _, other := range all {
		if other.version.ID == sent.version.ID || other.refusal != "" || other.copy.ID == "" {
			continue
		}
		otherDelivered := deliveredBy(request.Device, other)
		if otherDelivered.kept == sentDelivered.kept {
			continue
		}
		switch reason := sentDelivered.decidedBy(otherDelivered); reason {
		case "higher-fidelity-reencode", "marginal-fidelity", "uncertain-fidelity", "preserves-audio", "preserves-language":
			return reason
		}
	}
	return ""
}

func evidenceOf(each candidate) *Evidence {
	evidence := &Evidence{Peak: "unmeasured", Index: "none", Estimated: each.conversion != nil && each.conversion.estimated}
	switch peak := each.copy.Peak; {
	case peak.Measured() && peak.Exact:
		evidence.Peak = "exact"
	case peak.Measured():
		evidence.Peak = "bound"
	}
	switch {
	case len(each.copy.Keyframes) > 0:
		evidence.Index = "usable"
	case each.copy.IndexWithdrawn:
		evidence.Index = "withdrawn"
	}
	return evidence
}
