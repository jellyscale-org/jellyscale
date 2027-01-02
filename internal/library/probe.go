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

// drawableImageSubtitleCodecs are the ffprobe names of the bitmap subtitle
// codecs that can be drawn into a transcode. Any other bitmap codec stays in
// the reading's track list with image=false: nothing delivers it.
var drawableImageSubtitleCodecs = []string{"hdmv_pgs_subtitle", "dvd_subtitle", "dvb_subtitle"}

// Probe is what a media file says about itself.
type Probe struct {
	Container      string
	RunTimeTicks   int64
	Bitrate        int64
	Width          int
	Height         int
	Picture        *media.Picture
	PictureNumber  int
	PictureTrackID uint32
	LengthMs       *int64
	StartMs        *int64
	StartTicks     *int64
	Tracks         []media.Track
	Attachments    []media.Attachment
	// Chapters are never nil once probed: an empty list means the file has none.
	Chapters []media.Chapter
	// Keyframes are the video's keyframe times, from ReadKeyframes. Nil: not
	// looked for, or it failed and a later scan tries again. Empty: the file
	// has no index to read.
	Keyframes []int64
	// VideoEnd is where the last video frame ends, from ReadVideoEnd, on the
	// same clock as Keyframes. Set with them.
	VideoEnd int64
	// Peak is the film's heaviest rolling four seconds, read with the index it
	// has for Keyframes. Zero: not measured, which is no finding that the film
	// is light.
	Peak media.Peak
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
	res, err := mediatool.Run(ctx, "ffprobe", readingArgs(args), readingOptions(reading))
	return res, readingRun("ffprobe", res, err)
}

// readingArgs are the options every probe of a reading runs with, before args,
// which end with the input.
func readingArgs(args []string) []string {
	// ffmpeg's own bound on a file's streams is under ours: it is raised to one
	// past ours, so that a file within ours is read and one past it is told apart.
	own := []string{"-threads", "1", "-max_streams", strconv.Itoa(maxTracks + 1)}
	return slices.Concat(own, mediatool.Confined(args[len(args)-1], mediatool.FilmFormats), args)
}

func readingOptions(reading *readingInput) mediatool.Options {
	return mediatool.Options{
		Background: true, Stall: readingStall, Progress: reading.progress, AddressSpace: readingAddressSpace,
	}
}

// wantsKeyframes: only the codecs playback copies need an index, and only
// these containers have one ReadKeyframes reads.
func (p Probe) wantsKeyframes() bool {
	if p.Container != "mkv" && p.Container != "mp4" {
		return false
	}
	return p.Picture != nil && playback.CopyCodec(p.Picture.Codec)
}

// sideData is what a stream says in its configuration; a Dolby Vision file's
// is the "DOVI configuration record".
type sideData struct {
	Type    string `json:"side_data_type"`
	Profile int    `json:"dv_profile"`
	Level   int    `json:"dv_level"`
	// BlCompatibility is the dv_bl_signal_compatibility_id: 0 for a base layer
	// that is no HDR10, HLG or SDR picture (profile 5), 1 HDR10, 2 SDR, 4 HLG.
	BlCompatibility int `json:"dv_bl_signal_compatibility_id"`
}

func (d sideData) isDolbyVision() bool {
	return strings.Contains(d.Type, "DOVI") || strings.Contains(d.Type, "Dolby Vision")
}

type ffprobeOutput struct {
	Format struct {
		FormatName string            `json:"format_name"`
		Duration   string            `json:"duration"`
		StartTime  string            `json:"start_time"`
		BitRate    string            `json:"bit_rate"`
		Tags       map[string]string `json:"tags"`
	} `json:"format"`
	Streams []struct {
		Index        int               `json:"index"`
		ID           string            `json:"id"`
		CodecType    string            `json:"codec_type"`
		CodecName    string            `json:"codec_name"`
		Profile      string            `json:"profile"`
		Level        int               `json:"level"`
		PixFmt       string            `json:"pix_fmt"`
		FieldOrder   string            `json:"field_order"`
		Transfer     string            `json:"color_transfer"`
		SideData     []sideData        `json:"side_data_list"`
		Width        int               `json:"width"`
		Height       int               `json:"height"`
		Channels     int               `json:"channels"`
		SampleRate   string            `json:"sample_rate"`
		BitRate      string            `json:"bit_rate"`
		Duration     string            `json:"duration"`
		StartTime    string            `json:"start_time"`
		AvgFrame     string            `json:"avg_frame_rate"`
		RFrameRate   string            `json:"r_frame_rate"`
		SampleAspect string            `json:"sample_aspect_ratio"`
		Tags         map[string]string `json:"tags"`
		Disposition  struct {
			Default         int `json:"default"`
			Forced          int `json:"forced"`
			HearingImpaired int `json:"hearing_impaired"`
			VisualImpaired  int `json:"visual_impaired"`
			Comment         int `json:"comment"`
			AttachedPic     int `json:"attached_pic"`
			// ffmpeg marks a video track that thumbnails the chapters.
			TimedThumbnails int `json:"timed_thumbnails"`
			// A Matroska track's FlagOriginal: original when it is 1, dub when it is 0.
			Original int `json:"original"`
			Dub      int `json:"dub"`
		} `json:"disposition"`
	} `json:"streams"`
	Chapters []struct {
		StartTime string            `json:"start_time"`
		Tags      map[string]string `json:"tags"`
	} `json:"chapters"`
}

// ProbeInput runs ffprobe on a path or URL.
func ProbeInput(ctx context.Context, input string) (Probe, error) {
	probe, parsed, err := probeInput(ctx, input, false, nil, nil)
	if err != nil {
		return Probe{}, err
	}
	chapters, cut, err := storedChaptersOf(parsed)
	if err != nil {
		return Probe{}, err
	}
	probe.Chapters = chapters
	probe.noteLimit("a name", cut)
	return probe, nil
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
		Tracks:       []media.Track{},
		Attachments:  []media.Attachment{},
		Chapters:     []media.Chapter{},
	}
	if duration > 0 {
		probe.LengthMs = media.Ptr(int64(duration * 1000))
	}
	if start, err := strconv.ParseFloat(parsed.Format.StartTime, 64); err == nil && !math.IsNaN(start) && !math.IsInf(start, 0) {
		start = max(min(start, maxDuration), -maxDuration)
		probe.StartMs = media.Ptr(int64(start * 1000))
		probe.StartTicks = media.Ptr(int64(math.Round(start * ticksPerSecond)))
	}
	videoNumber := 0
	videoStreamIndex := -1
	type audioTarget struct {
		trackPos    int
		streamIndex int
	}
	var audioTargets []audioTarget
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
			probe.Attachments = append(probe.Attachments, media.Attachment{
				Index: stream.Index, FileName: fileName, MimeType: mimeType,
			})
			continue
		}
		// Matroska has no bit rate field; mkvmerge and MakeMKV write it as a BPS tag
		// ("BPS-eng" when the track has a language), which ffprobe leaves in the
		// tags. A copied audio track is counted against the bitrate cap by it.
		var streamBitRate int64
		bps := cmp.Or(stream.BitRate, stream.Tags["BPS"], stream.Tags["BPS-"+stream.Tags["language"]])
		if rate, err := strconv.ParseInt(bps, 10, 64); err == nil && rate > 0 {
			streamBitRate = rate
		}
		switch stream.CodecType {
		case "video":
			if probe.Picture != nil {
				continue
			}
			picture := media.Picture{
				Index:      stream.Index,
				Codec:      stream.CodecName,
				Profile:    stream.Profile,
				Level:      max(stream.Level, 0),
				Width:      stream.Width,
				Height:     stream.Height,
				BitDepth:   bitDepth(stream.PixFmt),
				Interlaced: slices.Contains([]string{"tt", "bb", "tb", "bt"}, stream.FieldOrder),
				BitRate:    streamBitRate,
				Transfer:   stream.Transfer,
			}
			if start, err := strconv.ParseFloat(stream.StartTime, 64); err == nil && !math.IsNaN(start) && !math.IsInf(start, 0) {
				picture.StartMs = media.Ptr(int64(math.Round(start * 1000)))
			}
			// HDR10+ and Dolby Vision Profile 7 RPU metadata are in the frames,
			// not the stream, so one frame is read once for both when the
			// picture can carry them.
			side := stream.SideData
			var frame json.RawMessage
			if (stream.CodecName == "hevc" || stream.CodecName == "av1") && stream.Transfer == playback.PQ {
				var err error
				frame, err = readFirstFrameInput(ctx, input, videoOrdinal, true, reading)
				if err != nil {
					return Probe{}, ffprobeOutput{}, err
				}
				if showsHDR10Plus(frame) {
					side = append(side, sideData{Type: hdr10PlusSideData})
				}
			}
			picture.DolbyVision, picture.HDR10Plus = rangeFacts(side)
			if picture.DolbyVision != nil && picture.DolbyVision.Profile == 7 {
				picture.DolbyVision.EnhancementLayer = classifyDolbyVisionP7Layer(frame)
			}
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
				picture.LengthMs = ticks / 10_000
			}
			if fps := frameRate(stream.AvgFrame); fps > 0 {
				picture.FrameRate = fps
			}
			if frameRate(stream.RFrameRate) > 0 {
				picture.RFrameRate = stream.RFrameRate
			}
			// Square is what a reading without a ratio means, so only a picture
			// whose pixels are not square says so.
			if ratio := aspectRatio(stream.SampleAspect); ratio > 0 && ratio != 1 {
				picture.SampleAspectRatio = ratio
			}
			probe.Picture = &picture
			probe.PictureNumber = videoOrdinal
			probe.PictureTrackID = trackID
			videoStreamIndex = stream.Index
			probe.Width, probe.Height = stream.Width, stream.Height

		case "audio", "subtitle":
			// A title naming commentary or audio description counts where the
			// file gave no disposition flag for it. MP4 and QuickTime call a
			// track's title its name, which ffprobe reports under that tag.
			// SDH inferred from the title or name tag is recorded separately so
			// HearingImpaired stays strictly the container disposition flag.
			trackTitle := cmp.Or(title, stream.Tags["name"])
			commentary, audioDescription := media.TitleFlags(trackTitle)
			track := media.Track{
				Index:                    stream.Index,
				Kind:                     stream.CodecType,
				Codec:                    stream.CodecName,
				Profile:                  stream.Profile,
				Title:                    title,
				BitRate:                  streamBitRate,
				Default:                  stream.Disposition.Default == 1,
				Forced:                   stream.Disposition.Forced == 1,
				HearingImpaired:          stream.Disposition.HearingImpaired == 1,
				HearingImpairedFromTitle: stream.CodecType == "subtitle" && media.IsSDHTitle(trackTitle),
				AudioDescription:         stream.Disposition.VisualImpaired == 1 || audioDescription,
				Commentary:               stream.Disposition.Comment == 1 || commentary,
			}
			track.Language = NormalizeLanguage(language)
			switch stream.CodecType {
			case "audio":
				track.Channels = stream.Channels
				if rate, err := strconv.Atoi(stream.SampleRate); err == nil {
					track.SampleRate = rate
				}
				audioTargets = append(audioTargets, audioTarget{trackPos: len(probe.Tracks), streamIndex: stream.Index})
			case "subtitle":
				track.Text = slices.Contains(textSubtitleCodecs, stream.CodecName)
				track.Image = slices.Contains(drawableImageSubtitleCodecs, stream.CodecName)
				if track.Image && stream.Width > 0 && stream.Height > 0 {
					// The canvas the bitmaps are placed on, which burning needs.
					track.Width, track.Height = stream.Width, stream.Height
				}
			}
			probe.Tracks = append(probe.Tracks, track)
		}
	}
	if len(audioTargets) == 0 {
		if probe.Picture != nil {
			ticks, err := firstVideoStartTicks(ctx, input, probe.PictureNumber, reading)
			if isFatalTimingErr(err) {
				return Probe{}, ffprobeOutput{}, err
			}
			if err == nil {
				probe.Picture.StartTicks = ticks
			}
		}
	} else {
		audioIndexes := make([]int, len(audioTargets))
		for i, target := range audioTargets {
			audioIndexes[i] = target.streamIndex
		}
		videoTicks, audioTicks, err := firstStreamStartTicks(ctx, input, videoStreamIndex, probe.PictureNumber, audioIndexes, reading)
		if err != nil {
			return Probe{}, ffprobeOutput{}, err
		}
		if probe.Picture != nil {
			probe.Picture.StartTicks = videoTicks
		}
		for _, target := range audioTargets {
			probe.Tracks[target.trackPos].StartTicks = audioTicks[target.streamIndex]
		}
	}
	return probe, parsed, nil
}

// batchTimingPackets bounds the single ffprobe read used to capture the first
// video keyframe and first audio packet timestamps together.
const batchTimingPackets = 128

// missedAudioInterval is the seconds read once, from the first sound packet, for
// the sound tracks the batch did not reach: many tracks fill it, and a dub may
// start later than the others. Only a track still missing gets a probe of its own.
// shortcut: each of those costs requests, so some sixty tracks starting this much
// after the first sound still pass the limit; widen it if a real file does.
const missedAudioInterval = "%+5"

func isFatalTimingErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var limit *Limit
	return errors.As(err, &limit)
}

// firstStreamStartTicks probes the first video keyframe and first packet PTS
// of every listed audio stream in a single ffprobe invocation, then reading
// together the audio streams it did not reach, and probing on its own only what
// is still not settled (or a first video keyframe that has a negative PTS).
func firstStreamStartTicks(ctx context.Context, input string, videoStreamIndex, videoNumber int, audioIndexes []int, reading *readingInput) (*int64, map[int]*int64, error) {
	audioTicks := make(map[int]*int64, len(audioIndexes))
	wantAudio := make(map[int]bool, len(audioIndexes))
	for _, idx := range audioIndexes {
		wantAudio[idx] = true
	}
	args := []string{"-v", "error", "-ignore_chapters", "1",
		"-read_intervals", fmt.Sprintf("%%+#%d", batchTimingPackets),
		"-show_entries", "packet=stream_index,pts_time,flags",
		"-of", "json", "--", input}
	res, err := runProbe(ctx, args, reading)
	if isFatalTimingErr(err) {
		return nil, nil, err
	}
	var videoTicks *int64
	videoSettled := videoStreamIndex < 0
	videoNeedsZero := false
	seenAudio := make(map[int]bool, len(audioIndexes))
	// heard records a sound stream's first packet.
	heard := func(idx int, ptsTime string) {
		if !wantAudio[idx] || seenAudio[idx] {
			return
		}
		seenAudio[idx] = true
		pts, err := strconv.ParseFloat(ptsTime, 64)
		if err == nil && !math.IsNaN(pts) && !math.IsInf(pts, 0) {
			pts = max(min(pts, maxDuration), -maxDuration)
			audioTicks[idx] = media.Ptr(int64(math.Round(pts * ticksPerSecond)))
		}
	}
	if err == nil {
		var parsed struct {
			Packets []struct {
				StreamIndex *int   `json:"stream_index"`
				PTS         string `json:"pts_time"`
				Flags       string `json:"flags"`
			} `json:"packets"`
		}
		if json.Unmarshal(res.Stdout, &parsed) == nil {
			for _, packet := range parsed.Packets {
				if packet.StreamIndex == nil {
					continue
				}
				idx := *packet.StreamIndex
				if idx == videoStreamIndex && !videoSettled && !videoNeedsZero && strings.HasPrefix(packet.Flags, "K") {
					pts, parseErr := strconv.ParseFloat(packet.PTS, 64)
					if parseErr == nil && !math.IsNaN(pts) && !math.IsInf(pts, 0) {
						if pts < 0 {
							videoNeedsZero = true
						} else {
							pts = min(pts, maxDuration)
							videoTicks = media.Ptr(int64(math.Round(pts * ticksPerSecond)))
							videoSettled = true
						}
					}
				}
				heard(idx, packet.PTS)
			}
		}
	} else {
		// Batch probe failed non-fatally: leave video and audio timing unset,
		// matching how individual probe failures are handled.
		return nil, audioTicks, nil
	}
	if videoNeedsZero {
		ticks, err := firstVideoFrameAtZero(ctx, input, videoNumber, reading)
		if isFatalTimingErr(err) {
			return nil, nil, err
		}
		if err == nil {
			videoTicks = ticks
		}
	} else if !videoSettled {
		ticks, err := firstVideoStartTicks(ctx, input, videoNumber, reading)
		if isFatalTimingErr(err) {
			return nil, nil, err
		}
		if err == nil {
			videoTicks = ticks
		}
	}
	// One stream left costs one run either way.
	if len(audioIndexes)-len(seenAudio) > 1 {
		res, err := runProbe(ctx, []string{"-v", "error", "-ignore_chapters", "1",
			"-select_streams", "a", "-read_intervals", missedAudioInterval,
			"-show_entries", "packet=stream_index,pts_time",
			"-of", "csv=p=0", "--", input}, reading)
		if isFatalTimingErr(err) {
			return nil, nil, err
		}
		if err == nil {
			// CSV, for thousands of packets to stay within the tool's output bound.
			for _, line := range strings.Fields(string(res.Stdout)) {
				fields := strings.Split(line, ",")
				if idx, err := strconv.Atoi(fields[0]); err == nil && len(fields) > 1 {
					heard(idx, fields[1])
				}
			}
		}
	}
	for _, idx := range audioIndexes {
		if seenAudio[idx] {
			continue
		}
		ticks, err := firstAudioPacketStartTicks(ctx, input, idx, reading)
		if isFatalTimingErr(err) {
			return nil, nil, err
		}
		if err == nil {
			audioTicks[idx] = ticks
		}
	}
	return videoTicks, audioTicks, nil
}

// firstAudioPacketStartTicks probes the first packet PTS (in 100 ns ticks) of
// audio stream index, matching the timestamp checked before copying an
// independent audio rendition.
func firstAudioPacketStartTicks(ctx context.Context, input string, streamIndex int, reading *readingInput) (*int64, error) {
	args := []string{"-v", "error", "-ignore_chapters", "1",
		"-select_streams", strconv.Itoa(streamIndex),
		"-read_intervals", "%+#1",
		"-show_entries", "packet=pts_time",
		"-of", "json", "--", input}
	res, err := runProbe(ctx, args, reading)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Packets []struct {
			PTS string `json:"pts_time"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(res.Stdout, &parsed); err != nil || len(parsed.Packets) == 0 {
		return nil, nil
	}
	pts, err := strconv.ParseFloat(parsed.Packets[0].PTS, 64)
	if err != nil || math.IsNaN(pts) || math.IsInf(pts, 0) {
		return nil, nil
	}
	pts = max(min(pts, maxDuration), -maxDuration)
	return media.Ptr(int64(math.Round(pts * 1e7))), nil
}

// firstVideoStartTicks probes the presentation timestamp (in 100 ns ticks) of
// the first video frame a transcode from the start encodes: the first
// keyframe, or the first frame at or after 0 when that keyframe is negative.
func firstVideoStartTicks(ctx context.Context, input string, videoNumber int, reading *readingInput) (*int64, error) {
	for _, packets := range []int{1, 1024} {
		args := []string{"-v", "error", "-ignore_chapters", "1",
			"-select_streams", "v:" + strconv.Itoa(videoNumber),
			"-read_intervals", fmt.Sprintf("%%+#%d", packets),
			"-show_entries", "packet=pts_time,flags",
			"-of", "json", "--", input}
		res, err := runProbe(ctx, args, reading)
		if err != nil {
			return nil, err
		}
		var parsed struct {
			Packets []struct {
				PTS   string `json:"pts_time"`
				Flags string `json:"flags"`
			} `json:"packets"`
		}
		if err := json.Unmarshal(res.Stdout, &parsed); err != nil {
			return nil, nil
		}
		for _, packet := range parsed.Packets {
			pts, err := strconv.ParseFloat(packet.PTS, 64)
			if err != nil || math.IsNaN(pts) || math.IsInf(pts, 0) || !strings.HasPrefix(packet.Flags, "K") {
				continue
			}
			if pts < 0 {
				return firstVideoFrameAtZero(ctx, input, videoNumber, reading)
			}
			pts = min(pts, maxDuration)
			return media.Ptr(int64(math.Round(pts * ticksPerSecond))), nil
		}
	}
	return nil, nil
}

func firstVideoFrameAtZero(ctx context.Context, input string, videoNumber int, reading *readingInput) (*int64, error) {
	args := []string{"-v", "error", "-ignore_chapters", "1",
		"-select_streams", "v:" + strconv.Itoa(videoNumber),
		"-read_intervals", "0.000000%2.000000",
		"-show_entries", "packet=pts_time",
		"-of", "csv=p=0", "--", input}
	res, err := runProbe(ctx, args, reading)
	if err != nil {
		return nil, err
	}
	first := math.Inf(1)
	for _, line := range strings.Fields(string(res.Stdout)) {
		pts, err := strconv.ParseFloat(strings.TrimRight(line, ","), 64)
		if err == nil && !math.IsNaN(pts) && !math.IsInf(pts, 0) && pts >= -1e-6 {
			first = min(first, pts)
		}
	}
	if math.IsInf(first, 1) {
		return nil, nil
	}
	first = min(first, maxDuration)
	return media.Ptr(int64(math.Round(first * ticksPerSecond))), nil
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

// rangeFacts extracts the Dolby Vision configuration record and HDR10+ flag
// from a video stream's side data.
func rangeFacts(side []sideData) (dv *media.DolbyVision, hdr10Plus bool) {
	for _, d := range side {
		switch {
		case d.isDolbyVision() && dv == nil:
			dv = &media.DolbyVision{
				Profile:       d.Profile,
				Level:         d.Level,
				Compatibility: d.BlCompatibility,
			}
		case d.Type == hdr10PlusSideData:
			hdr10Plus = true
		}
	}
	return dv, hdr10Plus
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

// readFirstFrameInput reads the first decoded frame's side data for the real
// picture's video stream, not a cover that may be the first video stream in
// the container. A film whose first frame lies beyond the longest look is
// stopped at that limit of ours, not called a failure to retry.
func readFirstFrameInput(ctx context.Context, input string, videoNumber int, ignoreChapters bool, reading *readingInput) (json.RawMessage, error) {
	return readFirstFrameLook(ctx, input, frameLook{videoNumber: videoNumber, ignoreChapters: ignoreChapters}, reading)
}

func readFirstFrameLook(ctx context.Context, input string, look frameLook, reading *readingInput) (json.RawMessage, error) {
	for _, packets := range frameLooks {
		look.packets = packets
		frame, err := firstFrame(ctx, input, look, reading)
		if err != nil || frame != nil {
			return frame, err
		}
	}
	return nil, &Limit{What: firstFrameLimit}
}

// frameLook says which picture's first frame to read, from how many packets.
// When streamIndex is non-nil it selects by container stream index instead of
// the 0-based video ordinal.
type frameLook struct {
	videoNumber, packets int
	streamIndex          *int
	ignoreChapters       bool
}

// firstFrame is the side data of the first frame those packets decode, or nil
// where they decode none.
func firstFrame(ctx context.Context, input string, look frameLook, reading *readingInput) (json.RawMessage, error) {
	selector := "v:" + strconv.Itoa(look.videoNumber)
	if look.streamIndex != nil {
		selector = strconv.Itoa(*look.streamIndex)
	}
	args := []string{"-v", "error"}
	if look.ignoreChapters {
		args = append(args, "-ignore_chapters", "1")
	}
	args = append(args, "-select_streams", selector, "-read_intervals", "%+#"+strconv.Itoa(look.packets),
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

const (
	dolbyVisionMetadataSideData = "Dolby Vision Metadata"
	dolbyVisionRPUProfile78     = 1
	dolbyVisionNLQLinearDZ      = 0
	minDVCoefLog2Denom          = 13
	maxDVCoefLog2Denom          = 32
)

type dvRPUSideData struct {
	Type                string           `json:"side_data_type"`
	VDRRPUProfile       *int             `json:"vdr_rpu_profile"`
	CoefDataType        *int             `json:"coef_data_type"`
	CoefLog2Denom       *int             `json:"coef_log2_denom"`
	DisableResidualFlag *int             `json:"disable_residual_flag"`
	NLQMethodIDC        *int             `json:"nlq_method_idc"`
	NLQMethodIDCName    *string          `json:"nlq_method_idc_name"`
	Components          []dvRPUComponent `json:"components"`
}

type dvRPUComponent struct {
	NLQOffset               *int64 `json:"nlq_offset"`
	VDRInMax                *int64 `json:"vdr_in_max"`
	LinearDeadzoneSlope     *int64 `json:"linear_deadzone_slope"`
	LinearDeadzoneThreshold *int64 `json:"linear_deadzone_threshold"`
}

// classifyDolbyVisionP7Layer classifies a Dolby Vision Profile 7 source frame
// as "mel", "fel", or "unknown" from ffprobe's parsed "Dolby Vision Metadata"
// side data using Dolby Annex II NLQ criteria across all three components.
// Missing, malformed, or inconclusive metadata always returns "unknown".
func classifyDolbyVisionP7Layer(frame json.RawMessage) string {
	if len(frame) == 0 {
		return media.DolbyVisionUnknown
	}
	var parsed struct {
		SideData []json.RawMessage `json:"side_data_list"`
	}
	if err := json.Unmarshal(frame, &parsed); err != nil {
		return media.DolbyVisionUnknown
	}
	classification := ""
	for _, raw := range parsed.SideData {
		var head struct {
			Type string `json:"side_data_type"`
		}
		if err := json.Unmarshal(raw, &head); err != nil {
			continue
		}
		if head.Type != dolbyVisionMetadataSideData {
			continue
		}
		var meta dvRPUSideData
		if err := json.Unmarshal(raw, &meta); err != nil {
			return media.DolbyVisionUnknown
		}
		current := classifyDolbyVisionP7NLQ(meta)
		if current == media.DolbyVisionUnknown {
			return media.DolbyVisionUnknown
		}
		if classification != "" && classification != current {
			return media.DolbyVisionUnknown
		}
		classification = current
	}
	if classification == "" {
		return media.DolbyVisionUnknown
	}
	return classification
}

func classifyDolbyVisionP7NLQ(meta dvRPUSideData) string {
	if meta.VDRRPUProfile == nil || *meta.VDRRPUProfile != dolbyVisionRPUProfile78 {
		return media.DolbyVisionUnknown
	}
	if meta.DisableResidualFlag == nil || *meta.DisableResidualFlag != 0 {
		return media.DolbyVisionUnknown
	}
	if meta.NLQMethodIDC == nil || *meta.NLQMethodIDC != dolbyVisionNLQLinearDZ {
		return media.DolbyVisionUnknown
	}
	if meta.NLQMethodIDCName != nil && *meta.NLQMethodIDCName != "" && *meta.NLQMethodIDCName != "linear_dz" {
		return media.DolbyVisionUnknown
	}
	if meta.CoefDataType != nil && *meta.CoefDataType != 0 && *meta.CoefDataType != 1 {
		return media.DolbyVisionUnknown
	}
	if meta.CoefLog2Denom == nil || *meta.CoefLog2Denom < minDVCoefLog2Denom || *meta.CoefLog2Denom > maxDVCoefLog2Denom {
		return media.DolbyVisionUnknown
	}
	if len(meta.Components) != 3 {
		return media.DolbyVisionUnknown
	}
	// Fixed-point 1.0 in FFmpeg's normalized RPU representation.
	one := int64(1) << uint(*meta.CoefLog2Denom)
	mel := true
	for _, c := range meta.Components {
		if c.NLQOffset == nil || c.VDRInMax == nil || c.LinearDeadzoneSlope == nil || c.LinearDeadzoneThreshold == nil {
			return media.DolbyVisionUnknown
		}
		if *c.NLQOffset < 0 || *c.VDRInMax < 0 || *c.LinearDeadzoneSlope < 0 || *c.LinearDeadzoneThreshold < 0 {
			return media.DolbyVisionUnknown
		}
		if *c.NLQOffset != 0 || *c.VDRInMax != one || *c.LinearDeadzoneSlope != 0 || *c.LinearDeadzoneThreshold != 0 {
			mel = false
		}
	}
	if mel {
		return media.DolbyVisionMEL
	}
	return media.DolbyVisionFEL
}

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
	if err1 != nil || err2 != nil || math.IsNaN(n) || math.IsInf(n, 0) || math.IsNaN(d) || math.IsInf(d, 0) || n <= 0 || d <= 0 {
		return 0
	}
	fps := n / d
	if math.IsNaN(fps) || math.IsInf(fps, 0) || fps <= 0 {
		return 0
	}
	return fps
}

// aspectRatio reads a sample aspect ratio ffprobe writes as "n:d", or 0 when it
// doesn't give one that means anything (anamorphic ratios are positive).
func aspectRatio(value string) float64 {
	numerator, denominator, found := strings.Cut(value, ":")
	if !found {
		return 0
	}
	n, err1 := strconv.ParseFloat(numerator, 64)
	d, err2 := strconv.ParseFloat(denominator, 64)
	if err1 != nil || err2 != nil || n <= 0 || d <= 0 {
		return 0
	}
	return n / d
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
