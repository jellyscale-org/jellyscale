package library

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	playback "jellyscale/internal/spec"
)

const ticksPerSecond = 10_000_000

// maxDuration is a century in seconds, 3e16 ticks, far below overflow.
const maxDuration = 100 * 365 * 86400

// textSubtitleCodecs are the ffprobe names of the subtitle codecs that hold
// text.
var textSubtitleCodecs = []string{"subrip", "ass", "ssa", "webvtt", "mov_text"}

// imageSubtitleCodecs are the ffprobe names of the image codecs that can be
// drawn into a transcode (PGS, VobSub, DVB), with the names Jellyfin lists them
// under. Any other bitmap codec stays out of the listing: nothing delivers it.
var imageSubtitleCodecs = map[string]string{"hdmv_pgs_subtitle": "PGSSUB", "dvd_subtitle": "DVDSUB", "dvb_subtitle": "DVBSUB"}

// Probe is what a media file says about itself.
type Probe struct {
	Container      string
	RunTimeTicks   int64
	Bitrate        int64
	Width          int
	Height         int
	Picture        media.MediaStream
	PictureNumber  int
	PictureTrackID uint32
	LengthMs       *int64
	StartMs        *int64
	Streams        []media.MediaStream
	// Chapters are never nil once probed: an empty list means the file has none.
	// ProbeInput keeps the carried-over DTO for its callers; ReadFilm replaces it
	// with StartMs and a nullable Name for the reading's stored form.
	Chapters []map[string]any
	// Keyframes are the video's keyframe times, from ReadKeyframes. Nil: not
	// looked for, or it failed and a later scan tries again. Empty: the file
	// has no index to read.
	Keyframes []int64
	// VideoEnd is where the last video frame ends, from ReadVideoEnd, on the
	// same clock as Keyframes. Set with them.
	VideoEnd int64
	// ImageCues are where the packets of the film's image subtitle tracks lie
	// (Matroska only). Nil: not read.
	ImageCues ImageCues
	// An index past our limit is left empty, and says so.
	KeyframesOverLimit, ImageCuesOverLimit bool
	// And which limit it passed: its own on entries, or what a reading may take.
	KeyframesLimit, ImageCuesLimit string
	// Limits are jellyscale's bounds the reading hit while still succeeding,
	// such as a name cut to fit. Each is reported to the operator.
	Limits []string
}

// noteLimit records a bound the reading hit without failing, once each.
func (p *Probe) noteLimit(what string, hit bool) {
	if hit && !slices.Contains(p.Limits, what) {
		p.Limits = append(p.Limits, what)
	}
}

// readingStall ends a reading probe that stops making progress: a tool reading a
// hostile or dead file must not hold its worker for the whole attempt. A
// variable for the tests.
var readingStall = 60 * time.Second

// readingAddressSpace is what a reading probe may map: far above what a 4K
// stream needs, low enough that a hostile file can't take the machine.
const readingAddressSpace = 2 << 30

// readingInput is the loopback input of a film being read. A probe given none
// is a plain probe of a file the engine made.
type readingInput struct {
	served *atomic.Int64 // The bytes of the film the tool has been given.
}

func (reading *readingInput) progress() int64 {
	if reading.served == nil {
		return 0
	}
	return reading.served.Load()
}

// runProbe runs ffprobe. A reading's probe is confined to its input, runs at
// the lowest priority, with one decode thread so that its memory does not grow
// with the machine's cores, under the address-space bound, and is ended when it
// stalls. args end with the input.
func runProbe(ctx context.Context, args []string, reading *readingInput) (mediatool.Result, error) {
	if reading == nil {
		res, err := mediatool.Run(ctx, "ffprobe", args, mediatool.Options{})
		if err != nil {
			return res, fmt.Errorf("ffprobe: %w: %s", err, strings.TrimSpace(string(res.Stderr)))
		}
		return res, nil
	}
	// ffmpeg's own bound on a file's streams is under ours: it is raised to one
	// past ours, so that a file within ours is read and one past it is told apart.
	own := []string{"-threads", "1", "-max_streams", strconv.Itoa(maxTracks + 1)}
	args = slices.Concat(own, mediatool.Confined(args[len(args)-1], mediatool.FilmFormats), args)
	res, err := mediatool.Run(ctx, "ffprobe", args, mediatool.Options{
		Background: true, Stall: readingStall, Progress: reading.progress, AddressSpace: readingAddressSpace,
	})
	return res, readingRun("ffprobe", res, err)
}

// wantsKeyframes: only the codecs playback copies need an index, and only
// these containers have one ReadKeyframes reads.
func (p Probe) wantsKeyframes() bool {
	if p.Container != "mkv" && p.Container != "mp4" {
		return false
	}
	return p.Picture.Type == "Video" && playback.CopyCodec(p.Picture.Codec)
}

// sideData is what a stream says in its configuration; a Dolby Vision file's
// is the "DOVI configuration record", whose fields Jellyfin lists on the stream.
type sideData struct {
	Type         string `json:"side_data_type"`
	VersionMajor int    `json:"dv_version_major"`
	VersionMinor int    `json:"dv_version_minor"`
	Profile      int    `json:"dv_profile"`
	Level        int    `json:"dv_level"`
	RPUPresent   int    `json:"rpu_present_flag"`
	ELPresent    int    `json:"el_present_flag"`
	BLPresent    int    `json:"bl_present_flag"`
	// BlCompatibility is the dv_bl_signal_compatibility_id: 0 for a base layer
	// that is no HDR10, HLG or SDR picture (profile 5), 1 HDR10, 2 SDR, 4 HLG.
	BlCompatibility int `json:"dv_bl_signal_compatibility_id"`
}

func (d sideData) isDolbyVision() bool {
	return strings.Contains(d.Type, "DOVI") || strings.Contains(d.Type, "Dolby Vision")
}

type ffprobeOutput struct {
	Format struct {
		FormatName string `json:"format_name"`
		Duration   string `json:"duration"`
		StartTime  string `json:"start_time"`
		BitRate    string `json:"bit_rate"`
	} `json:"format"`
	Streams []struct {
		Index       int               `json:"index"`
		ID          string            `json:"id"`
		CodecType   string            `json:"codec_type"`
		CodecName   string            `json:"codec_name"`
		Profile     string            `json:"profile"`
		Level       int               `json:"level"`
		PixFmt      string            `json:"pix_fmt"`
		FieldOrder  string            `json:"field_order"`
		Transfer    string            `json:"color_transfer"`
		SideData    []sideData        `json:"side_data_list"`
		Width       int               `json:"width"`
		Height      int               `json:"height"`
		Channels    int               `json:"channels"`
		SampleRate  string            `json:"sample_rate"`
		BitRate     string            `json:"bit_rate"`
		Duration    string            `json:"duration"`
		StartTime   string            `json:"start_time"`
		AvgFrame    string            `json:"avg_frame_rate"`
		Tags        map[string]string `json:"tags"`
		Disposition struct {
			Default         int `json:"default"`
			Forced          int `json:"forced"`
			HearingImpaired int `json:"hearing_impaired"`
			VisualImpaired  int `json:"visual_impaired"`
			Comment         int `json:"comment"`
			AttachedPic     int `json:"attached_pic"`
			// ffmpeg marks a video track that thumbnails the chapters.
			TimedThumbnails int `json:"timed_thumbnails"`
		} `json:"disposition"`
	} `json:"streams"`
	Chapters []struct {
		StartTime string            `json:"start_time"`
		Tags      map[string]string `json:"tags"`
	} `json:"chapters"`
}

// ProbeInput runs ffprobe on a path or URL.
func ProbeInput(ctx context.Context, input string) (Probe, error) {
	probe, _, err := probeInput(ctx, input, false, nil, nil)
	return probe, err
}

// streamTrackID parses ffprobe's container track ID (e.g. "0x1" in MP4), or 0.
func streamTrackID(raw string) uint32 {
	id, err := strconv.ParseUint(raw, 0, 32)
	if err != nil {
		return 0
	}
	return uint32(id)
}

// probeInput reads a film's own description.
func probeInput(ctx context.Context, input string, ignoreChapters bool, hidden map[uint32]bool, reading *readingInput) (Probe, ffprobeOutput, error) {
	args := []string{"-v", "error"}
	if ignoreChapters {
		args = append(args, "-ignore_chapters", "1")
	}
	args = append(args, "-show_format", "-show_streams", "-show_chapters", "-of", "json", "--", input)
	res, err := runProbe(ctx, args, reading)
	if err != nil {
		return Probe{}, ffprobeOutput{}, err
	}
	var parsed ffprobeOutput
	if err := json.Unmarshal(res.Stdout, &parsed); err != nil {
		return Probe{}, ffprobeOutput{}, fmt.Errorf("parse ffprobe output: %w", err)
	}

	duration, _ := strconv.ParseFloat(parsed.Format.Duration, 64)
	// Garbage or absurd durations (NaN, Inf, 1e300) must not wrap when
	// converted, or later arithmetic on the runtime would overflow.
	if !(duration > 0) {
		duration = 0
	}
	duration = min(duration, maxDuration)
	bitrate, _ := strconv.ParseInt(parsed.Format.BitRate, 10, 64)
	probe := Probe{
		Container:    containerName(parsed.Format.FormatName),
		RunTimeTicks: int64(duration * ticksPerSecond),
		Bitrate:      bitrate,
		Streams:      []media.MediaStream{},
		Chapters:     chaptersOf(parsed),
	}
	if duration > 0 {
		probe.LengthMs = media.Ptr(int64(duration * 1000))
	}
	if start, err := strconv.ParseFloat(parsed.Format.StartTime, 64); err == nil && !math.IsNaN(start) && !math.IsInf(start, 0) {
		start = max(min(start, maxDuration), -maxDuration)
		probe.StartMs = media.Ptr(int64(start * 1000))
	}
	videoNumber := 0
	for _, stream := range parsed.Streams {
		videoOrdinal := videoNumber
		if stream.CodecType == "video" {
			videoNumber++
		}
		trackID := streamTrackID(stream.ID)
		if (trackID != 0 && hidden[trackID]) || stream.Disposition.TimedThumbnails == 1 {
			continue
		}
		title, titleCut := cutName(stream.Tags["title"])
		language, languageCut := cutName(stream.Tags["language"])
		probe.noteLimit("a name", titleCut || languageCut)
		if stream.CodecType == "attachment" || stream.Disposition.AttachedPic == 1 {
			// A cover is an attachment, never the film's picture.
			fileName, fileCut := cutName(stream.Tags["filename"])
			mimeType, mimeCut := cutName(stream.Tags["mimetype"])
			probe.noteLimit("a name", fileCut || mimeCut)
			probe.Streams = append(probe.Streams, media.MediaStream{
				Index: stream.Index, Type: "Attachment", FileName: fileName, MimeType: mimeType,
			})
			continue
		}
		kind, ok := map[string]string{"video": "Video", "audio": "Audio", "subtitle": "Subtitle"}[stream.CodecType]
		if !ok {
			continue
		}
		entry := media.MediaStream{
			Index:              stream.Index,
			Type:               kind,
			Codec:              stream.CodecName,
			IsDefault:          stream.Disposition.Default == 1,
			IsForced:           stream.Disposition.Forced == 1,
			IsHearingImpaired:  stream.Disposition.HearingImpaired == 1,
			IsAudioDescription: stream.Disposition.VisualImpaired == 1,
			IsCommentary:       stream.Disposition.Comment == 1,
			Profile:            stream.Profile,
			Title:              title,
		}
		if language != "" && language != "und" {
			entry.Language = language
		}
		// Matroska has no bit rate field; mkvmerge and MakeMKV write it as a BPS tag
		// ("BPS-eng" when the track has a language), which ffprobe leaves in the
		// tags. A copied audio track is counted against the bitrate cap by it.
		bps := cmp.Or(stream.BitRate, stream.Tags["BPS"], stream.Tags["BPS-"+stream.Tags["language"]])
		if rate, err := strconv.ParseInt(bps, 10, 64); err == nil && rate > 0 {
			entry.BitRate = rate
		}
		switch kind {
		case "Video":
			entry.Width, entry.Height = stream.Width, stream.Height
			// What a client's CodecProfile can rule out. Level is ffprobe's
			// number, 52 for H.264 level 5.2, as profiles write it.
			entry.Level = max(stream.Level, 0)
			entry.IsInterlaced = slices.Contains([]string{"tt", "bb", "tb", "bt"}, stream.FieldOrder)
			// Always set on a video, empty or not.
			entry.ColorTransfer = media.Ptr(stream.Transfer)
			// HDR10+ is in the frames, not the stream, so one is read for the
			// real picture when it can have it.
			side := stream.SideData
			if probe.Picture.Type == "" && (stream.CodecName == "hevc" || stream.CodecName == "av1") && stream.Transfer == playback.PQ {
				plus, err := readHDR10PlusInput(ctx, input, videoOrdinal, true, reading)
				if err != nil {
					return Probe{}, ffprobeOutput{}, err
				}
				if plus {
					side = append(side, sideData{Type: hdr10PlusSideData})
				}
			}
			addRangeLabels(&entry, stream.Transfer, side)
			entry.BitDepth = bitDepth(stream.PixFmt)
			// The video can end before the audio does, and an HLS playlist
			// has to stop where the video does. Matroska keeps the duration
			// in a tag, as the end on the file's clock, so a video that
			// starts late has that much less than the tag says.
			ticks := streamTicks(stream.Duration, stream.Tags["DURATION"])
			if _, err := strconv.ParseFloat(stream.Duration, 64); err != nil && probe.Container == "mkv" {
				start, _ := strconv.ParseFloat(stream.StartTime, 64)
				if ticks == 0 {
					ticks = int64(duration * ticksPerSecond)
				}
				ticks -= int64(max(start, 0) * ticksPerSecond)
			}
			if ticks > 0 {
				entry.DurationTicks = ticks
			}
			entry.DisplayTitle = fmt.Sprintf("%dp %s %s", stream.Height, strings.ToUpper(stream.CodecName), cmp.Or(entry.VideoDoViTitle, entry.VideoRange))
			if fps := frameRate(stream.AvgFrame); fps > 0 {
				entry.AverageFrameRate = fps
				// jellyfin-web divides a transcode's frame rate by this to show its speed.
				entry.ReferenceFrameRate = fps
			}
			if probe.Picture.Type == "" {
				probe.Picture = entry
				probe.PictureNumber = videoOrdinal
				probe.PictureTrackID = trackID
				probe.Width, probe.Height = stream.Width, stream.Height
			}
		case "Audio":
			// Jellyfin gives the audio stream the range keys too.
			entry.VideoRange, entry.VideoRangeType = "Unknown", "Unknown"
			entry.Channels = stream.Channels
			entry.DisplayTitle = displayAudio(language, stream.CodecName, stream.Channels, stream.Disposition.Default == 1)
			if rate, err := strconv.Atoi(stream.SampleRate); err == nil {
				entry.SampleRate = rate
			}
		case "Subtitle":
			text := slices.Contains(textSubtitleCodecs, stream.CodecName)
			name, image := imageSubtitleCodecs[stream.CodecName]
			if image {
				entry.Codec = name
				// The canvas the bitmaps are placed on, which burning needs.
				if stream.Width > 0 && stream.Height > 0 {
					entry.Width, entry.Height = stream.Width, stream.Height
				}
			}
			entry.DisplayTitle = displaySubtitle(language, cmp.Or(name, stream.CodecName), stream.Disposition.Default == 1, stream.Disposition.Forced == 1)
			// Text tracks are extracted and PGS ones copied out for the client;
			// VobSub and DVB are only drawn into a transcode, and every other
			// image codec stays in the reading's track list alone.
			entry.IsTextSubtitleStream, entry.IsImageSubtitleStream = text, media.Ptr(image)
			entry.SupportsExternalStream = text || stream.CodecName == "hdmv_pgs_subtitle"
		}
		probe.Streams = append(probe.Streams, entry)
	}
	return probe, parsed, nil
}

// chaptersOf lists the chapters as Jellyfin's item DTO does: start positions in
// ticks on the file's own clock, which is the clock transcodes keep (-copyts),
// and a name, "Chapter 3" for one the file leaves untitled. ImageTag is
// absent, which is how jellyfin-web knows there is no picture to ask for;
// ImageDateModified is Jellyfin's "never" for a chapter with none.
func chaptersOf(parsed ffprobeOutput) []map[string]any {
	chapters := []map[string]any{}
	for i, chapter := range parsed.Chapters {
		start, err := strconv.ParseFloat(chapter.StartTime, 64)
		if err != nil || !(start >= 0) {
			continue
		}
		name := strings.TrimSpace(chapter.Tags["title"])
		if name == "" {
			name = fmt.Sprintf("Chapter %d", i+1)
		}
		chapters = append(chapters, map[string]any{
			"StartPositionTicks": int64(min(start, maxDuration) * ticksPerSecond),
			"Name":               name,
			"ImageDateModified":  "0001-01-01T00:00:00.0000000Z",
		})
	}
	slices.SortStableFunc(chapters, func(a, b map[string]any) int {
		return cmp.Compare(a["StartPositionTicks"].(int64), b["StartPositionTicks"].(int64))
	})
	return chapters
}

// bitDepth reads the depth from ffprobe's pixel format name, "yuv420p10le"
// for 10 bits and "yuv420p" for 8; ffprobe leaves bits_per_raw_sample out of
// most HEVC and AV1 streams.
func bitDepth(pixFmt string) int {
	for _, depth := range []int{16, 14, 12, 10, 9} {
		if strings.Contains(pixFmt, strconv.Itoa(depth)+"le") || strings.Contains(pixFmt, strconv.Itoa(depth)+"be") {
			return depth
		}
	}
	return 8
}

// hdr10PlusSideData stands in the stream's side data for the HDR10+ metadata
// that hasHDR10Plus found in its frames.
const hdr10PlusSideData = "HDR10+"

// addRangeLabels sets the keys Jellyfin 12.4 puts on a video stream to say what
// kind of HDR it is: VideoRange and VideoRangeType, the Dolby Vision fields of a
// file that has them, and the HDR10+ flag.
func addRangeLabels(entry *media.MediaStream, transfer string, side []sideData) {
	for _, d := range side {
		switch {
		case d.isDolbyVision():
			entry.DvVersionMajor, entry.DvVersionMinor = media.Ptr(d.VersionMajor), media.Ptr(d.VersionMinor)
			entry.DvProfile, entry.DvLevel = media.Ptr(d.Profile), media.Ptr(d.Level)
			entry.RpuPresentFlag, entry.ElPresentFlag, entry.BlPresentFlag = media.Ptr(d.RPUPresent), media.Ptr(d.ELPresent), media.Ptr(d.BLPresent)
			compatibility, _ := dolbyVisionBlCompatibility(side)
			entry.DvBlSignalCompatibilityID = media.Ptr(compatibility)
			entry.VideoDoViTitle = dolbyVisionTitle(d)
		case d.Type == hdr10PlusSideData:
			entry.Hdr10PlusPresentFlag = media.Ptr(true)
		}
	}
	kind := rangeType(transfer, side)
	entry.VideoRangeType = kind
	entry.VideoRange = "HDR"
	if kind == "SDR" || kind == "DOVIWithSDR" {
		entry.VideoRange = "SDR"
	}
}

// rangeType is Jellyfin's VideoRangeType.
func rangeType(transfer string, side []sideData) string {
	hdr10Plus := slices.ContainsFunc(side, func(d sideData) bool { return d.Type == hdr10PlusSideData })
	fallback := transferRangeType(transfer, hdr10Plus)
	for _, d := range side {
		if d.isDolbyVision() {
			return dolbyVisionRangeType(d, fallback, hdr10Plus)
		}
	}
	return fallback
}

// transferRangeType is the label of a file with no Dolby Vision, and of one
// whose Dolby Vision says nothing about its base layer (compatibility id 3).
func transferRangeType(transfer string, hdr10Plus bool) string {
	switch transfer {
	case playback.PQ:
		if hdr10Plus {
			return "HDR10Plus"
		}
		return "HDR10"
	case playback.HLG:
		return "HLG"
	}
	return "SDR"
}

// dolbyVisionRangeType is Jellyfin's label for a Dolby Vision file: profile 5
// is DOVI, profile 7 has an enhancement layer, and profiles 8 and 10 are named
// by the picture their base layer shows (the compatibility id). fallback is
// the label the transfer function gives.
func dolbyVisionRangeType(dv sideData, fallback string, hdr10Plus bool) string {
	withEL, withHDR10 := "DOVIWithEL", "DOVIWithHDR10"
	if hdr10Plus {
		withEL, withHDR10 = "DOVIWithELHDR10Plus", "DOVIWithHDR10Plus"
	}
	switch dv.Profile {
	case 5:
		return "DOVI"
	case 7:
		return withEL
	case 8, 10:
		switch dv.BlCompatibility {
		case 1:
			return withHDR10
		case 2:
			return "DOVIWithSDR"
		case 3:
			return fallback
		case 4:
			return "DOVIWithHLG"
		}
	}
	return "DOVIInvalid"
}

// dolbyVisionTitle is "Dolby Vision Profile 8.1 (HDR10)": the profile, the
// base layer's compatibility id when there is one, and the picture it shows.
func dolbyVisionTitle(dv sideData) string {
	title := fmt.Sprintf("Dolby Vision Profile %d", dv.Profile)
	if dv.BlCompatibility > 0 {
		title += fmt.Sprintf(".%d", dv.BlCompatibility)
	}
	switch dv.BlCompatibility {
	case 1, 6:
		title += " (HDR10)"
	case 2:
		title += " (SDR)"
	case 4:
		title += " (HLG)"
	}
	return title
}

// hasHDR10Plus keeps the carried-over helper's shape for its tool checks: one
// look, at the first packet.
func hasHDR10Plus(ctx context.Context, input string) bool {
	frame, err := firstFrame(ctx, input, frameLook{packets: 1}, nil)
	return err == nil && showsHDR10Plus(frame)
}

// frameLooks are how many packets are read for the picture's first frame. A
// stream cut between two keyframes decodes none until the next one, so a look
// that brings no frame is repeated over 300 packets: more than lie between two
// keyframes of ordinary films.
var frameLooks = []int{1, 300}

// readHDR10PlusInput names the real picture's video stream, not a cover that may
// be the first video stream in the container. A frame read that brought no frame
// never says the film has no HDR10+. A film whose first frame lies beyond the
// longest look is stopped at that limit of ours, not called a failure to retry.
func readHDR10PlusInput(ctx context.Context, input string, videoNumber int, ignoreChapters bool, reading *readingInput) (bool, error) {
	for _, packets := range frameLooks {
		look := frameLook{videoNumber: videoNumber, packets: packets, ignoreChapters: ignoreChapters}
		frame, err := firstFrame(ctx, input, look, reading)
		if err != nil || frame != nil {
			return showsHDR10Plus(frame), err
		}
	}
	return false, &Limit{What: firstFrameLimit}
}

// frameLook says which picture's first frame to read, from how many packets.
type frameLook struct {
	videoNumber, packets int
	ignoreChapters       bool
}

// firstFrame is the side data of the first frame those packets decode, or nil
// where they decode none.
func firstFrame(ctx context.Context, input string, look frameLook, reading *readingInput) (json.RawMessage, error) {
	args := []string{"-v", "error"}
	if look.ignoreChapters {
		args = append(args, "-ignore_chapters", "1")
	}
	args = append(args, "-select_streams", "v:"+strconv.Itoa(look.videoNumber), "-read_intervals", "%+#"+strconv.Itoa(look.packets),
		"-show_frames", "-show_entries", "frame=side_data_list", "-of", "json", "--", input)
	res, err := runProbe(ctx, args, reading)
	if err != nil {
		return nil, err
	}
	var read struct {
		Frames []json.RawMessage `json:"frames"`
	}
	if err := json.Unmarshal(res.Stdout, &read); err != nil {
		return nil, fmt.Errorf("parse ffprobe frames: %w", err)
	}
	if len(read.Frames) == 0 {
		return nil, nil
	}
	return read.Frames[0], nil
}

func showsHDR10Plus(frame json.RawMessage) bool { return strings.Contains(string(frame), "HDR10+") }

// streamTicks reads a stream's duration from ffprobe's "12.5" or a Matroska
// tag's "00:00:12.500000000", or returns 0 if it has none.
func streamTicks(seconds, tag string) int64 {
	value, err := strconv.ParseFloat(seconds, 64)
	if err != nil {
		var h, m int
		var s float64
		if _, err := fmt.Sscanf(tag, "%d:%d:%f", &h, &m, &s); err != nil {
			return 0
		}
		value = float64(h*3600+m*60) + s
	}
	if !(value > 0) {
		return 0
	}
	return int64(min(value, maxDuration) * ticksPerSecond)
}

// containerName picks the conventional name from ffprobe's comma-separated
// demuxer list, such as "matroska,webm" or "mov,mp4,m4a,3gp,3g2,mj2".
func containerName(format string) string {
	switch first, _, _ := strings.Cut(format, ","); first {
	case "matroska":
		return "mkv"
	case "mov":
		return "mp4"
	case "mpegts":
		return "ts"
	default:
		return first
	}
}

func frameRate(value string) float64 {
	numerator, denominator, found := strings.Cut(value, "/")
	if !found {
		return 0
	}
	n, err1 := strconv.ParseFloat(numerator, 64)
	d, err2 := strconv.ParseFloat(denominator, 64)
	if err1 != nil || err2 != nil || d == 0 {
		return 0
	}
	return n / d
}

// displayAudio is the label of an audio track as Jellyfin writes it:
// "English - AAC - 5.1 - Default".
func displayAudio(language, codec string, channels int, isDefault bool) string {
	layout := fmt.Sprintf("%d ch", channels)
	switch channels {
	case 1:
		layout = "Mono"
	case 2:
		layout = "Stereo"
	case 6:
		layout = "5.1"
	case 8:
		layout = "7.1"
	}
	var parts []string
	if language != "" && language != "und" {
		name := language
		if _, label, ok := parseLanguage(language); ok {
			name = label
		}
		parts = append(parts, name)
	}
	parts = append(parts, strings.ToUpper(codec), layout)
	if isDefault {
		parts = append(parts, "Default")
	}
	return strings.Join(parts, " - ")
}

// displaySubtitle is the menu label, which clients show as it is. Like
// Jellyfin's ("English - Default - SUBRIP") it says whether the track is the
// default or forced, so two tracks in one language can be told apart.
func displaySubtitle(language, codec string, isDefault, isForced bool) string {
	var parts []string
	if language != "" {
		parts = append(parts, language)
	}
	if isDefault {
		parts = append(parts, "Default")
	}
	if isForced {
		parts = append(parts, "Forced")
	}
	return strings.Join(append(parts, strings.ToUpper(codec)), " - ")
}

// ReadVideoEnd returns where the last video frame ends on the file's clock, in
// ticks. Neither a container's duration nor its tags say: they count from the
// file's first stream, not from where the video begins, and can be the audio's
// instead. So it reads the packets of the last group of pictures, from the last
// keyframe to the end of the file. ffprobe opens the start of the file (a few
// MB, more with some versions) and asks for that stretch twice, so it reads up to twice the last
// keyframe's distance to the end (at most MaxCopySegment of film; 120 MB at
// 40 Mbps), whatever the length of the film. Matroska and MP4 alike.
func ReadVideoEnd(ctx context.Context, input string, lastKeyframe int64) (int64, error) {
	return readVideoEnd(ctx, input, videoEndRead{lastKeyframe: lastKeyframe}, nil)
}

var errNoLastPackets = errors.New("ffprobe found no video packets after the last keyframe")

// videoEndRead says which picture's end to read, and from where.
type videoEndRead struct {
	lastKeyframe   int64
	videoNumber    int
	frameRate      float64 // Zero when the file states none.
	ignoreChapters bool
}

func readVideoEnd(ctx context.Context, input string, wanted videoEndRead, reading *readingInput) (int64, error) {
	// A little past the keyframe: the seek goes to the last one at or before it.
	from := strconv.FormatFloat(float64(wanted.lastKeyframe)/ticksPerSecond+0.005, 'f', 3, 64)
	args := []string{"-v", "error"}
	if wanted.ignoreChapters {
		args = append(args, "-ignore_chapters", "1")
	}
	args = append(args, "-select_streams", "v:"+strconv.Itoa(wanted.videoNumber), "-read_intervals", from+"%",
		"-show_entries", "packet=pts_time,duration_time", "-of", "csv=p=0", "--", input)
	res, err := runProbe(ctx, args, reading)
	if err != nil {
		return 0, err
	}
	end, found := videoEndOf(string(res.Stdout), wanted.frameRate)
	if !found {
		return 0, errNoLastPackets
	}
	return int64(end * ticksPerSecond), nil
}

// videoEndOf is where the latest frame shown stops, in seconds, from ffprobe's
// "pts,duration" lines, which come in decode order. A frame with no length of
// its own lasts as long as the gap to the one shown before it, or, when it is
// the only one, one frame at the video's rate.
func videoEndOf(packets string, frameRate float64) (float64, bool) {
	last, previous := math.Inf(-1), math.Inf(-1)
	var duration float64
	for _, line := range strings.Fields(packets) {
		pts, length, _ := strings.Cut(line, ",")
		shown, err := strconv.ParseFloat(pts, 64)
		switch {
		case err != nil:
		case shown > last:
			previous, last = last, shown
			duration, _ = strconv.ParseFloat(length, 64)
		case shown > previous && shown < last:
			previous = shown
		}
	}
	switch {
	case math.IsInf(last, -1):
		return 0, false
	case duration > 0:
	case !math.IsInf(previous, -1):
		duration = last - previous
	case frameRate > 0:
		duration = 1 / frameRate
	}
	return last + duration, true
}

// dolbyVisionBlCompatibility is the base layer's signal compatibility of a
// Dolby Vision stream, and false for any other.
func dolbyVisionBlCompatibility(side []sideData) (int, bool) {
	for _, d := range side {
		if d.isDolbyVision() {
			return d.BlCompatibility, true
		}
	}
	return 0, false
}
