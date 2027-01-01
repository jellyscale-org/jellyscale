// Package transcode runs ffmpeg for transcode jobs and coordinates them
// through Postgres, so any stream replica can ask for a segment and any worker
// can make it.
package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	playback "jellyscale/internal/spec"
	subs "jellyscale/internal/subtitles"
)

const (
	audioRate = 48000
	// A restarted audio run begins this many encoder frames early, on the same
	// grid as a run from the start, so the encoder is warm at the cut.
	warmupFrames = 4
	// Keeps timestamps away from zero, where the muxer would clamp negatives.
	tsOffset = 100
)

// audioEncode is the codec, channel count and frame size in samples of the
// sound a spec encodes: AAC stereo by default (1024 samples a frame), or the
// spec's declared choice for a copied picture (AC-3 and E-AC-3 are 1536).
func audioEncode(found playback.Spec) (codec string, channels int, frameSamples int64) {
	codec, channels, frameSamples = "aac", 2, 1024
	if found.AudioEncode == "" {
		return codec, channels, frameSamples
	}
	codec = found.AudioEncode
	if found.AudioEncodeChannels > 0 {
		channels = found.AudioEncodeChannels
	}
	if codec == "ac3" || codec == "eac3" {
		frameSamples = 1536
	}
	return codec, channels, frameSamples
}

// audioDelay is an encoder's priming delay in samples, beyond a whole frame
// of it: AC-3 and E-AC-3 packets are timestamped 256 samples before the
// samples they encode, AAC's delay is a whole 1024-sample frame. A restart
// that measured its grid from an encoder run (audioGrid) seeks that much
// later, so its packets fall on the run from the start's grid; one that
// recovered its grid from a stored segment's packets (already muxed) does not.
func audioDelay(found playback.Spec) int64 {
	if found.AudioEncode == "ac3" || found.AudioEncode == "eac3" {
		return 256
	}
	return 0
}

// audioEncodeArgs is audioEncode as ffmpeg arguments, at the spec's bitrate.
func audioEncodeArgs(found playback.Spec) []string {
	codec, channels, _ := audioEncode(found)
	return []string{"-c:a", codec, "-b:a", strconv.FormatInt(found.AudioBitrate, 10), "-ac", strconv.Itoa(channels), "-ar", strconv.Itoa(audioRate)}
}

// Command builds the ffmpeg run that writes segments start, start+1, ... of a
// spec into dir as N.m4s, with init.mp4 beside them. The settings are the
// required ones from spikes/seam/README.md, and every value that comes from a
// client is an integer by now.
//
// A restart has to splice with the segments before it, so its audio is cut on
// the same AAC frame grid as a run from zero; that takes the source's start
// time, frame rate and the first frame at the restart point.
//
// When the spec has a subtitle, ass is that track as an ASS file, with times as
// the track's file has them, counted from the source's start time. It is drawn
// into the picture after the scale, so it is sharp at the output size, and
// from a file in dir, so no client text reaches the filter's arguments.
//
// An image track (PGS, VobSub, DVB) is image, a stream of the same input as the
// video, and ass is empty. It is scaled to the output's size and overlaid after
// the video is, so its bitmaps are as sharp as the picture and need no file. The
// track has few packets, and the overlay waits for the next one, but ffmpeg tells
// it the video's time as the video advances, so a gap between cues doesn't hold
// the video back (unless the input is read with -readrate, which waits for the
// track). A restart at start > 0 opens the film at the keyframe before the cut,
// which is after the packet of a cue that began earlier and is still showing; so
// the run opens early enough to read that packet (cueStart), and drops the
// frames before the cut, and draws the cue as a run from zero does (DOMAINS 51).
func Command(ctx context.Context, input string, spec playback.Spec, start int, dir, ass string, image *playback.Stream, enc encoder, decode gpuDecode) (*exec.Cmd, error) {
	return commandWithSource(ctx, input, spec, start, dir, ass, image, enc, decode, nil, probeKey{}, nil)
}

func commandWithCache(ctx context.Context, input string, spec playback.Spec, start int, dir, ass string, image *playback.Stream, enc encoder, decode gpuDecode, cache *probeCache, pkey probeKey) (*exec.Cmd, error) {
	return commandWithSource(ctx, input, spec, start, dir, ass, image, enc, decode, cache, pkey, nil)
}

func commandWithSource(ctx context.Context, input string, spec playback.Spec, start int, dir, ass string, image *playback.Stream, enc encoder, decode gpuDecode, cache *probeCache, pkey probeKey, src *media.Source) (*exec.Cmd, error) {
	if spec.HDRReencode() {
		if spec.Subtitle != nil {
			return nil, errors.New("burning subtitles into a 10-bit HDR re-encode is not supported")
		}
		if spec.VideoCodec != "hevc" && spec.VideoCodec != "av1" {
			return nil, fmt.Errorf("unsupported HDR video codec %q", spec.VideoCodec)
		}
		if spec.HDR != playback.PQ && spec.HDR != playback.HLG {
			return nil, fmt.Errorf("unsupported HDR transfer %q", spec.HDR)
		}
		if enc.codec != spec.VideoCodec {
			return nil, fmt.Errorf("HDR spec wants %s encoder, got %q", spec.VideoCodec, enc.codec)
		}
		if spec.Prepared && (enc.preparedPreset == "" || enc.preparedCRF == "") {
			return nil, fmt.Errorf("prepared 10-bit HDR re-encode is not configured for %q", enc.codec)
		}
	}
	seek := float64(start * playback.SegmentSeconds)
	hasAudio := spec.AudioIndex >= 0
	copied := spec.AudioCopy != ""
	burn := spec.Subtitle != nil && image == nil
	// A track beside the film is a file of its own, read from its start.
	external := image != nil && image.File != ""
	// A restart draws an image track inside the film from its stored copy, a second input, when the
	// worker has one: the film is then opened at the cut like a film with no subtitle.
	stored := image != nil && image.Stored != nil && start > 0
	// A re-encode made for a device reads only the film it was given, as a
	// reading does; a fallback of a copy keeps its burn of a file beside it.
	var confined []string
	if spec.Level > 0 || spec.HDRReencode() {
		confined = mediatool.Confined(input, mediatool.FilmFormats)
	}
	var base, frameDuration float64
	var pinRate string
	if start > 0 || burn || external {
		var err error
		if start == 0 {
			if pBase, ok := persistedBase(src); ok {
				base = pBase
			} else {
				base, frameDuration, err = cache.timing(pkey, func() (float64, float64, error) {
					return sourceTiming(ctx, input, confined...)
				})
			}
		} else if pBase, pFrame, ok := persistedTiming(src); ok {
			base, frameDuration = pBase, pFrame
		} else {
			base, frameDuration, pinRate, err = cache.timingWithRate(pkey, func() (float64, float64, string, error) {
				return sourceTimingWithRate(ctx, input, confined...)
			})
		}
		if err != nil {
			return nil, err
		}
	}
	// A restart's video has to begin at the frame a run from zero's segment begins
	// at; seamPlan says where to seek for that.
	var keyframe float64
	var framesBefore int64 // The video frames of a run from the film's start before the restart's first one
	var grid int64
	trim := ""
	early := math.Inf(1)      // The start of the earliest cue still showing at the cut, when there is one
	decodeFrom := math.Inf(1) // Where a TS must be opened to decode the restart's first frame
	if start > 0 {
		var first float64
		var anyPacket bool
		var err error
		if pFirst, pAny, ok := persistedStart(src); ok {
			first, anyPacket = pFirst, pAny
		} else if first, anyPacket, err = cache.start(pkey, func() (float64, bool, error) {
			return filmStart(ctx, input, confined...)
		}); err != nil {
			return nil, err
		}
		// The run from the start counts its frames from its first one, and keyframesAt puts its segment's first
		// frame by that count. Search from just before that boundary (2 ms for container rounding such as
		// Matroska's millisecond clock, capped at half a frame) so a higher-rate section of a VFR source
		// (for example 60 fps inside a 15 or 24 fps output) cannot match a frame before the boundary.
		slack := min(frameDuration/2, 0.002)
		at := first + float64(boundaryFrame(seek, frameDuration))*frameDuration - slack
		if anyPacket {
			keyframe, decodeFrom, err = tsFrameAt(ctx, input, at, confined...)
		} else {
			keyframe, err = firstFrameAt(ctx, input, at, confined...)
		}
		if err != nil {
			return nil, err
		}
		// Counted from the frame found, not from the count: a film with frames missing has a gap where the run from
		// the start repeats a frame, and the restart begins at the next frame there is.
		framesBefore = int64(math.Round((keyframe - first) / frameDuration))
		drawn := image != nil && !external && !stored // An image track of the film, read with it
		if drawn || anyPacket {
			// The frames before the cut are decoded and dropped by trim, not -ss,
			// so the first one kept is the same on every ffmpeg.
			trim = fmt.Sprintf("trim=start=%s,", seconds(keyframe-frameDuration/4))
		}
		if drawn {
			if early, err = cueStart(image, keyframe); err != nil {
				return nil, err
			}
		}
		if hasAudio && !copied {
			// A run from the start puts its AAC packets on a grid that begins where the
			// track does, which is not on a multiple of a frame for every file, so the
			// restart is asked for where that grid has a packet and cuts on it.
			codec, channels, _ := audioEncode(spec)
			gkey := audioGridKey{index: spec.AudioIndex, codec: codec, channels: channels, bitrate: spec.AudioBitrate}
			if grid, err = cache.audioGrid(pkey, gkey, func() (int64, error) {
				return audioGrid(ctx, input, spec, confined...)
			}); err != nil {
				return nil, err
			}
		}
	}
	videoSeek, audioSeek, drop := seamPlan(enc, base, frameDuration, keyframe, grid, copied, start)
	if !hasAudio {
		audioSeek, drop = 0, ""
	}
	if early < keyframe {
		// A second before the packet, so that the demuxer's seek lands before it.
		videoSeek = max(min(videoSeek, early-max(base, 0)-1), 0)
	}
	if decodeFrom < keyframe {
		// Before the keyframe's decode time, where the TS demuxer's seek, which lands on any packet, finds it.
		videoSeek = max(min(videoSeek, decodeFrom-max(base, 0)-frameDuration/4), 0)
	}

	args := []string{"-nostdin", "-v", "warning", "-progress", "pipe:1", "-nostats", "-y", "-copyts", "-ss", seconds(videoSeek)}
	canvas := []string{}
	if image != nil && image.Width > 0 && image.Height > 0 {
		// The size the track's bitmaps are placed on, which its stream may not say.
		canvas = []string{"-canvas_size", fmt.Sprintf("%dx%d", image.Width, image.Height)}
	}
	if !external && !stored {
		args = append(args, canvas...)
	}
	args = append(args, confined...)
	// The decode options belong to the film input alone: a second input of the
	// same file is the sound, which is never decoded on the device.
	if enc.codec == playback.EncoderH264VAAPI && enc.device != "" {
		args = append(args, "-init_hw_device", "vaapi=va:"+enc.device, "-filter_hw_device", "va")
	}
	args = append(args, decode.input()...)
	args = append(args, "-i", input)
	inputs := 1
	if hasAudio {
		args = append(args, confined...)
		args = append(args, "-ss", seconds(audioSeek), "-i", input)
		inputs++
	}
	if external {
		// Its times are the cues' own, counted from 0, and the film's clock starts at base.
		args = append(args, canvas...)
		if base != 0 {
			args = append(args, "-itsoffset", seconds(base))
		}
		args = append(args, "-i", image.File)
	}
	var feed io.ReadCloser
	if stored {
		// The track's times are the film's own, which -copyts keeps, so it needs no offset. It is
		// read from standard input, which the worker's store reads feed as ffmpeg takes them.
		var err error
		if feed, err = image.Stored(keyframe); err != nil {
			return nil, err
		}
		args = append(args, canvas...)
		args = append(args, "-i", "pipe:0")
	}
	if image == nil {
		args = append(args, "-map", "0:v:0")
	}
	if hasAudio {
		args = append(args, "-map", "1:"+strconv.Itoa(spec.AudioIndex))
	}
	vb := strconv.FormatInt(spec.VideoBitrate, 10)
	subtitles := ""
	if burn {
		// -copyts keeps the frames' times in the source's own clock, which starts
		// at base, and the track's cues start at 0.
		if err := os.WriteFile(filepath.Join(dir, "subtitles.ass"), []byte(subs.Delay(ass, base)), 0o644); err != nil {
			return nil, err
		}
		// The film's fonts, if the worker put any in fonts, draw the track as they
		// do in the player; libass looks in the system's for the rest.
		if err := os.MkdirAll(filepath.Join(dir, "fonts"), 0o755); err != nil {
			return nil, err
		}
		subtitles = ",subtitles=subtitles.ass:fontsdir=fonts"
	}
	// Frames the decoder marks interlaced are deinterlaced, since the output
	// is progressive; the rest pass through untouched. The captured profile
	// asks for progressive H.264.
	picture := fmt.Sprintf("yadif=mode=send_frame:parity=auto:deint=interlaced,scale=%d:%d:flags=bicubic", spec.Width, spec.Height)
	if spec.Level > 0 || spec.HDRReencode() {
		// A picture fitted for a device has the displayed shape's sides, so its
		// pixels are square; a fallback of a copy keeps the film's own pixels.
		picture += ",setsar=1"
	}
	// An HDR picture is tone mapped at the output's size, which is a fifth of the
	// work of a 4K one, and before the subtitles, which would otherwise be dimmed
	// with it.
	if spec.ToneMap != "" {
		picture += "," + playback.ToneMapFilter(spec.ToneMap)
	}
	pixelFormat := "format=yuv420p"
	if spec.HDRReencode() {
		// Strip dynamic HDR10+ SEI and Dolby Vision RPUs while keeping static
		// HDR10 mastering display and content light level metadata intact.
		picture += ",sidedata=mode=delete:type=DYNAMIC_HDR_PLUS,sidedata=mode=delete:type=DOVI_RPU_BUFFER,sidedata=mode=delete:type=DOVI_METADATA"
		pixelFormat = "format=yuv420p10le"
	}
	// A GPU-decoded frame arrives in device memory: bring it back and put it in
	// the format the unchanged filter chain expects before trim or yadif sees it.
	var videoChain string
	if enc.codec == playback.EncoderH264VAAPI {
		videoChain = vaapiVideoFilter(spec, decode, trim, picture, subtitles, image != nil)
	} else {
		videoPrefix := decode.filters() + trim
		if image == nil {
			videoChain = videoPrefix + picture + subtitles + "," + pixelFormat
		} else {
			videoChain = videoPrefix + picture
		}
	}
	if image == nil {
		args = append(args, "-vf", videoChain)
	} else {
		// eof_action=pass lets the video go on when the track's packets end,
		// as they do before the film does. fast_bilinear avoids libswscale's
		// slow bicubic BGRA->YUVA420P path across sub2video's per-frame
		// heartbeats while keeping bitmap subtitle edges crisp.
		track := fmt.Sprintf("0:%d", *spec.Subtitle)
		if external || stored {
			track = fmt.Sprintf("%d:0", inputs)
		}
		tail := pixelFormat
		if enc.codec == playback.EncoderH264VAAPI {
			tail = "format=nv12,hwupload"
		}
		args = append(args, "-filter_complex", fmt.Sprintf("[0:v:0]%s[v];[%s]scale=%d:%d:flags=fast_bilinear[s];[v][s]overlay=eof_action=pass:repeatlast=0,%s[o]",
			videoChain, track, spec.Width, spec.Height, tail), "-map", "[o]")
	}
	// An output option: it follows the inputs and filters and comes before the
	// codec, so it caps the encoder's threads. In ffmpeg 9.1 a manual -threads
	// also sizes a simple -vf graph's pools (video 2*N, audio N); a
	// -filter_complex graph keeps its own auto-sized threads.
	if enc.threads > 0 {
		args = append(args, "-threads", strconv.Itoa(enc.threads))
	}
	switch enc.codec {
	case "hevc":
		vbKbps := spec.VideoBitrate / 1000
		bufKbps := 2 * vbKbps
		// Clamp vbv-bufsize to the Main-tier level's MaxCPB so the command line
		// matches what x265 actually enforces instead of letting x265 clamp it
		// silently under log-level=error.
		if maxCPB := playback.HEVCMaxCPBKbit(spec.Level); maxCPB > 0 && bufKbps > maxCPB {
			bufKbps = maxCPB
		}
		params := fmt.Sprintf("%s:vbv-maxrate=%d:vbv-bufsize=%d:level-idc=%s:high-tier=0:pools=%d:log-level=error",
			enc.params, vbKbps, bufKbps, playback.HEVCLevelFlag(spec.Level), x265PoolsFor(spec))
		videoArgs := enc.videoArgs
		if spec.Prepared {
			videoArgs = withFlag(withFlag(videoArgs, "-preset", enc.preparedPreset), "-crf", enc.preparedCRF)
		}
		args = append(args, videoArgs...)
		args = append(args,
			"-x265-params", params,
			"-force_key_frames", keyframesAt(start, framesBefore, frameDuration),
		)
	case "av1":
		videoArgs := enc.videoArgs
		if spec.Prepared {
			videoArgs = withFlag(withFlag(videoArgs, "-preset", enc.preparedPreset), "-crf", enc.preparedCRF)
		}
		args = append(args, videoArgs...)
		args = append(args,
			"-maxrate", vb, "-bufsize", strconv.FormatInt(2*spec.VideoBitrate, 10),
			"-svtav1-params", enc.params,
			"-level", playback.AV1LevelFlag(spec.Level),
			"-force_key_frames", keyframesAt(start, framesBefore, frameDuration),
		)
	case playback.EncoderH264VAAPI:
		lowPower := "0"
		if enc.lowPower {
			lowPower = "1"
		}
		args = append(args, "-c:v", playback.EncoderH264VAAPI, "-low_power", lowPower, "-profile:v", "high")
		if spec.Level > 0 {
			args = append(args, "-level", strconv.Itoa(spec.Level))
		}
		args = append(args, "-bf", strconv.Itoa(enc.bframes), "-idr_interval", "0", "-rc_mode", enc.rcMode)
		switch enc.rcMode {
		case "CQP":
			args = append(args, "-qp", "24")
		case "QVBR":
			// A 1-second VBV bucket (bufsize = 1x ceiling) bounds 4 s HLS
			// calm-to-burst segments to (4+1)/4 = 1.25x, matching CapHolds.
			args = append(args, "-global_quality", strconv.Itoa(vaapiQVBRQuality), "-b:v", vb, "-maxrate", vb, "-bufsize", vb)
		default:
			args = append(args, "-b:v", vb, "-maxrate", vb, "-bufsize", strconv.FormatInt(2*spec.VideoBitrate, 10))
		}
		args = append(args, "-force_key_frames", keyframesAt(start, framesBefore, frameDuration))
	default:
		videoArgs, crf := videoArgsAtLevel(enc.videoArgs, spec.Level), "23"
		if spec.Prepared {
			// No viewer waits on a prepared rendition, so it takes the slower preset and lower CRF its picture was measured at.
			videoArgs, crf = withFlag(videoArgs, "-preset", enc.preparedPreset), enc.preparedCRF
		}
		args = append(args, videoArgs...)
		args = append(args,
			"-crf", crf, "-maxrate", vb, "-bufsize", strconv.FormatInt(2*spec.VideoBitrate, 10),
			"-x264-params", enc.params, "-forced-idr", "1",
			"-force_key_frames", keyframesAt(start, framesBefore, frameDuration),
		)
	}
	if start > 0 && pinRate != "" {
		// Variable-frame-rate sources whose r_frame_rate disagrees with
		// avg_frame_rate can switch output frame rate across seek points (for
		// example, in-band SPS changes in MPEG-TS); pin restarts to the rate
		// ffmpeg chose at the start so init.mp4 and frame timing stay aligned.
		args = append(args, "-r", pinRate)
	}
	if spec.ToneMap != "" && !(enc.codec == playback.EncoderH264VAAPI && spec.GPUToneMap && spec.GPUVPPScale) {
		// The stream says what the picture now is; a player would otherwise guess
		// from its size. For zero-copy tonemap_vaapi+scale_vaapi, tonemap_vaapi
		// already tags bt709/tv on the VAAPI surfaces, and FFmpeg 9.1 tries to
		// insert a CPU format converter if output color flags are also passed.
		args = append(args, "-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709", "-color_range", "tv")
	}
	if hasAudio && copied {
		// No -strict -2: FLAC and Opus go into MP4 without it from ffmpeg 6.1
		// on, and on 6.1 it lets the muxer copy a Dolby Vision source's dvcC
		// box into the H.264 stream, which Chrome then won't play.
		args = append(args, "-c:a", "copy")
	} else if hasAudio {
		args = append(args, audioEncodeArgs(spec)...)
	}
	if drop != "" {
		args = append(args, "-bsf:a", drop)
	}
	args = append(args,
		"-output_ts_offset", strconv.Itoa(tsOffset),
		// Every keyframe is a cut, and keyframesAt puts one only at a segment's time. A length of 4 would cut a restart
		// late: the muxer counts it from the run's own first packet, not from the segment's time.
		"-f", "hls", "-hls_time", "0.001", "-hls_playlist_type", "vod", "-hls_list_size", "0",
		"-hls_segment_type", "fmp4", "-hls_flags", "temp_file", "-start_number", strconv.Itoa(start),
		"-hls_fmp4_init_filename", "init.mp4",
		// Without these the muxer rebases to zero behind an edit list, and
		// segments lose their absolute time.
		"-hls_segment_options", "use_editlist=0:avoid_negative_ts=disabled:movflags=+frag_discont",
		"-hls_segment_filename", filepath.Join(dir, "%d.m4s"), filepath.Join(dir, "index.m3u8"),
	)
	cmd := mediatool.Command(ctx, "ffmpeg", args...)
	if feed != nil {
		cmd.Stdin = feed
	}
	if burn {
		cmd.Dir = dir // Where the subtitle filter finds its file; dir is absolute.
	}
	return cmd, nil
}

// keyframesAt is the -force_key_frames of a run that begins at segment start, framesBefore frames after the film's
// first: a keyframe on the first frame at or after each segment's time on the clock of a run from the film's start.
// ffmpeg counts t from the run's own first frame (ref_pts in fftools/ffmpeg_enc.c, 6.1 to 9.1), so a restart that
// compared t alone would cut a later segment one frame late wherever that segment's first frame sits closer to its time
// than the restart's did. The frame count is taken back out of t and the frames before are added, so the time compared
// is the very double a run from the start computes (frames times the encoder's frame duration): that matters where a
// frame lands exactly on a segment's time, as every boundary's does at 25 and 30 fps.
// A restart's first frame is always a keyframe and counts as its segment's, so that a frame found otherwise than the
// count says cannot make a segment of its own: the muxer cuts at every keyframe.
// When r_frame_rate and avg_frame_rate diverge, sourceTimingWithRate resolves ffmpeg's start-of-file output rate and
// restarts pin -r to it so the encoder's time base matches a run from the start.
func keyframesAt(start int, framesBefore int64, frameDuration float64) string {
	if start == 0 {
		return fmt.Sprintf("expr:gte(t,n_forced*%d)", playback.SegmentSeconds)
	}
	frame := strconv.FormatFloat(frameDuration, 'g', -1, 64)
	return fmt.Sprintf("expr:eq(n,0)+gte((round(t/%s)+%d)*%s,(n_forced+%d)*%d)", frame, framesBefore, frame, start, playback.SegmentSeconds)
}

// withFlag returns args with the value following flag replaced.
func withFlag(args []string, flag, value string) []string {
	out := slices.Clone(args)
	if at := slices.Index(out, flag); at >= 0 && at+1 < len(out) {
		out[at+1] = value
	}
	return out
}

// videoArgsAtLevel is an encoder's arguments with the H.264 level the output
// needs, leaving them as they are for a job that names none (a copy or a
// fallback of one, which the level 5.1 suits).
func videoArgsAtLevel(args []string, level int) []string {
	if level <= 0 {
		return args
	}
	at := slices.Index(args, "-level")
	if at < 0 || at+1 >= len(args) {
		return args
	}
	out := slices.Clone(args)
	out[at+1] = strconv.Itoa(level)
	return out
}

// boundaryFrame is the frame, counted from the first, that a run from the film's start makes the first at or after
// seconds: the first whose count times the frame duration, the double ffmpeg compares (keyframesAt), is not below it.
func boundaryFrame(seconds, frameDuration float64) int64 {
	n := int64(math.Ceil(seconds / frameDuration))
	for n > 0 && float64(n-1)*frameDuration >= seconds {
		n--
	}
	for float64(n)*frameDuration < seconds {
		n++
	}
	return n
}

// audioGrid is the time, in samples, of the first encoded packet a run from
// the start of the film makes for the audio track: the packets of every run
// fall at that time plus whole frames of the encoder's frame size. Only a
// prefix of the track is
// encoded: two frames, because a track whose decoder loses its first frames (a
// damaged head, as DTS-HD MA 5.1 can have) makes no packet from one. The first
// packet is the grid's. The prefix is read the way the run from the start opens it:
// a seek to 0 trims what comes before 0, which moves the grid of a track that
// starts a little early.
func audioGrid(ctx context.Context, input string, spec playback.Spec, before ...string) (int64, error) {
	args := slices.Concat([]string{"-nostdin", "-v", "error", "-copyts", "-ss", seconds(0)}, before, []string{"-i", input})
	res, err := mediatool.Run(ctx, "ffmpeg", append(args, slices.Concat([]string{"-map", "0:" + strconv.Itoa(spec.AudioIndex), "-frames:a", "2"}, audioEncodeArgs(spec), []string{"-f", "framecrc", "-"})...), mediatool.Options{OfTranscode: true})
	if err != nil {
		var failed *mediatool.Error
		if errors.As(err, &failed) && failed.Output != "" {
			return 0, fmt.Errorf("finding where the audio's packets fall: %w: %s", err, failed.Output)
		}
		return 0, fmt.Errorf("finding where the audio's packets fall: %w", err)
	}
	for _, line := range strings.Split(string(res.Stdout), "\n") {
		// stream, dts, pts, duration, size, crc
		if fields := strings.Split(line, ","); len(fields) >= 6 && !strings.HasPrefix(line, "#") {
			if pts, err := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64); err == nil {
				return pts, nil
			}
		}
	}
	return 0, errors.New("finding where the audio's packets fall: ffmpeg made no packet")
}

// encoder is what belongs to the video encoder: its ffmpeg arguments, its
// prepared preset and CRF (when configured), and how many frames it holds back
// before a keyframe, which is tied to its B-frames.
type encoder struct {
	codec          string   // "" for x264, "hevc" for x265, "av1" for SVT-AV1, "h264_vaapi" for VAAPI H.264
	videoArgs      []string // From -c:v through the fixed encoder flags
	params         string   // Encoder-specific parameter string (-x264-params, -x265-params base, or -svtav1-params)
	preparedPreset string   // Preset used when spec.Prepared is set
	preparedCRF    string   // CRF used when spec.Prepared is set
	reorderFrames  int
	threads        int    // Encoder frame threads when the worker caps them; 0 leaves ffmpeg's default
	device         string // VAAPI render device for hardware encoders
	rcMode         string // "QVBR", "VBR", "CBR", or "CQP" for h264_vaapi
	lowPower       bool   // true for EncSliceLP
	bframes        int    // B-frame count for h264_vaapi
}

// Bounded encoder parallelism for 10-bit HDR re-encodes, fixed by spec geometry
// alone (never host CPU count) so helper chunks and restart splices match across
// workers while keeping peak RSS inside the priced memory classes.
const (
	x265Pools        = 4
	x265PoolsAboveHD = 8
)

func x265PoolsFor(spec playback.Spec) int {
	if spec.AboveHD() {
		return x265PoolsAboveHD
	}
	return x265Pools
}

// x264's keyint is far off: every keyframe is a cut (Command), so x264 must add none of its own, as it would after 250
// frames in a segment of a film over 62.5 fps.
var x264 = encoder{
	videoArgs:      []string{"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-level", "51"},
	params:         "bframes=2:b-adapt=0:open-gop=0:scenecut=0:keyint=100000",
	preparedPreset: playback.PreparedPreset,
	preparedCRF:    playback.PreparedCRF,
	reorderFrames:  2,
}

// x265 is the 10-bit HEVC live-grid encoder. high-tier=0 and level-idc are
// appended per spec in Command because x265 otherwise defaults to High tier.
var x265 = encoder{
	codec:          "hevc",
	videoArgs:      []string{"-c:v", "libx265", "-preset", "veryfast", "-tag:v", "hvc1", "-crf", "26", "-forced-idr", "1", "-dolbyvision", "0"},
	params:         "bframes=2:b-adapt=0:open-gop=0:scenecut=0:keyint=100000",
	preparedPreset: playback.PreparedHEVCPreset,
	preparedCRF:    playback.PreparedHEVCCRF,
	reorderFrames:  2,
}

// svtAV1 is the 10-bit AV1 live-grid encoder. Preset 9 keeps TPL active so
// capped CRF (-maxrate/-bufsize) takes effect without Non-RTC M10+ artifact
// warnings, and mbr-overshoot-pct=10 bounds calm-then-burst overshoot under
// CapHolds (+25%) while keeping 1080p realistic PSNR/SSIM identical to default.
var svtAV1 = encoder{
	codec:          "av1",
	videoArgs:      []string{"-c:v", "libsvtav1", "-preset", "9", "-crf", "32", "-g", "100000", "-dolbyvision", "0"},
	params:         "scd=0:lp=2:mbr-overshoot-pct=10",
	preparedPreset: playback.PreparedAV1Preset,
	preparedCRF:    playback.PreparedAV1CRF,
	reorderFrames:  0,
}

// encoderFor selects the live-grid encoder matching spec.
func encoderFor(spec playback.Spec) encoder {
	if spec.HDRReencode() {
		switch spec.VideoCodec {
		case "hevc":
			return x265
		case "av1":
			return svtAV1
		}
	}
	return x264
}

// vaapiQVBRQuality sets the quality target (-global_quality) for live h264_vaapi
// QVBR encodes. Measured on Intel iHD 26.3.5 and AMD Mesa 26.3.1, quality 24
// cuts low-complexity 4K HDR10 scenes by ~20x, mixed 4K HDR10 scenes by ~3.4x,
// and 1080p SDR dialogue by ~2.4x while keeping SSIM above live libx264 CRF 23
// and enforcing VBV maxrate/bufsize ceilings in hardware.
const vaapiQVBRQuality = 24

// h264VAAPI builds the VAAPI H.264 live-grid encoder matching spec and the
// worker's verified entrypoint. Intel full EncSlice with -bf 2 outputs
// has_b_frames=1 (reorderFrames=1), keeping exact splice PTS alignment.
func h264VAAPI(spec playback.Spec, device string, lowPower bool) encoder {
	rcMode := "VBR"
	switch spec.EncodeRC {
	case playback.EncodeRCQVBR:
		rcMode = "QVBR"
	case playback.EncodeRCCQP:
		rcMode = "CQP"
	case playback.EncodeRCCBR:
		rcMode = "CBR"
	}
	bframes, reorder := 2, 1
	if lowPower {
		bframes, reorder = 0, 0
	}
	return encoder{
		codec:         playback.EncoderH264VAAPI,
		device:        device,
		rcMode:        rcMode,
		lowPower:      lowPower,
		bframes:       bframes,
		reorderFrames: reorder,
	}
}

// vaapiVideoFilter builds the video filter graph feeding h264_vaapi.
// When GPUVPPScale and/or GPUToneMap are set and frames are already VAAPI
// surfaces from hardware decode, filtering stays GPU-resident with zero
// round-trip downloads. Software filters fall back cleanly to nv12+hwupload.
func vaapiVideoFilter(spec playback.Spec, decode gpuDecode, trim, softwarePicture, subtitles string, hasImage bool) string {
	// Burned text or bitmap subtitles require CPU memory frames.
	needCPU := subtitles != "" || hasImage
	sar := ""
	if spec.Level > 0 {
		sar = ",setsar=1"
	}
	var chain string
	switch {
	case spec.ToneMap != "" && spec.GPUToneMap && spec.GPUVPPScale:
		// Append setsar=1 so anamorphic sources render square pixels; output
		// -colorspace flags remain omitted on this path because tonemap_vaapi
		// already tags bt709/tv on VAAPI surfaces and FFmpeg 9.1 fails
		// negotiation when output color flags are also passed.
		if decode.on() {
			chain = fmt.Sprintf("%stonemap_vaapi=format=nv12:p=bt709:t=bt709:m=bt709,scale_vaapi=w=%d:h=%d:format=nv12%s",
				trim, spec.Width, spec.Height, sar)
		} else {
			chain = fmt.Sprintf("%sformat=p010le,setparams=color_primaries=bt2020:color_trc=%s:colorspace=bt2020nc,hwupload,tonemap_vaapi=format=nv12:p=bt709:t=bt709:m=bt709,scale_vaapi=w=%d:h=%d:format=nv12%s",
				trim, spec.ToneMap, spec.Width, spec.Height, sar)
		}
		if needCPU {
			chain += ",hwdownload,format=nv12,format=yuv420p" + subtitles
			if !hasImage {
				chain += ",format=nv12,hwupload"
			}
		}
		return chain
	case spec.ToneMap != "" && spec.GPUToneMap:
		if decode.on() {
			chain = fmt.Sprintf("%stonemap_vaapi=format=nv12:p=bt709:t=bt709:m=bt709,hwdownload,format=nv12,scale=%d:%d:flags=bicubic%s",
				trim, spec.Width, spec.Height, sar)
		} else {
			chain = fmt.Sprintf("%sformat=p010le,setparams=color_primaries=bt2020:color_trc=%s:colorspace=bt2020nc,hwupload,tonemap_vaapi=format=nv12:p=bt709:t=bt709:m=bt709,hwdownload,format=nv12,scale=%d:%d:flags=bicubic%s",
				trim, spec.ToneMap, spec.Width, spec.Height, sar)
		}
		if needCPU {
			chain += ",format=yuv420p" + subtitles
			if !hasImage {
				chain += ",format=nv12,hwupload"
			}
			return chain
		}
		return chain + ",format=nv12,hwupload"
	case spec.ToneMap == "" && spec.GPUVPPScale:
		if decode.on() {
			chain = fmt.Sprintf("%sscale_vaapi=w=%d:h=%d:format=nv12%s", trim, spec.Width, spec.Height, sar)
		} else {
			chain = fmt.Sprintf("%sformat=nv12,hwupload,scale_vaapi=w=%d:h=%d:format=nv12%s", trim, spec.Width, spec.Height, sar)
		}
		if needCPU {
			chain += ",hwdownload,format=nv12,format=yuv420p" + subtitles
			if !hasImage {
				chain += ",format=nv12,hwupload"
			}
		}
		return chain
	default:
		// Software filter chain (including software tone-map at output resolution)
		// followed by upload to the VAAPI encoder.
		chain = decode.filters() + trim + softwarePicture + subtitles
		if hasImage {
			return chain
		}
		return chain + ",format=nv12,hwupload"
	}
}

// encoderForWorker is encoderFor with the tone-map re-encodes Command builds
// capped to 1.25 times the worker's CPUs. x264's automatic 1.5 times the
// process CPU count oversubscribed quota-bound workers and ran a 4K tone map
// at 0.77–0.82 times real time where this cap ran 0.91–0.96 times.
func encoderForWorker(spec playback.Spec, cpus float64) encoder {
	enc := encoderFor(spec)
	if spec.ToneMap != "" && !spec.GPUToneMap && cpus > 0 {
		enc.threads = int(math.Ceil(cpus * 1.25))
	}
	return enc
}

// seamPlan is where a run for segment N seeks the video and the audio, and
// which audio packets it drops, so that its segments splice with those of a run
// from zero. It does no I/O: base is the source's start time, frameDuration the
// video's, keyframe the first video frame at or after the cut, and grid the
// time in samples of the first AAC packet a run from zero makes (not read for
// copied audio).
func seamPlan(enc encoder, base, frameDuration, keyframe float64, grid int64, copiedAudio bool, segment int) (videoSeek, audioSeek float64, drop string) {
	if segment == 0 {
		return 0, 0, ""
	}
	seek := float64(segment * playback.SegmentSeconds)
	// -ss drops the frames before its time, but ffmpeg 9 keeps a frame from its
	// own time on and ffmpeg 6 from a half frame before it, so a cut that falls
	// inside a frame gives ffmpeg 6 one frame more. A quarter frame before the
	// first frame is read as that frame by both. (A negative start time doesn't
	// move the cut, a positive one does.)
	videoSeek = keyframe - max(base, 0) - frameDuration/4
	if copiedAudio {
		// The packets are the source's own, so no grid or warm-up is needed: the
		// run starts with the packet a run from zero puts first in the segment,
		// the first at or after the video's cut (the keyframe's DTS), and drops
		// what comes before. It reads from two seconds earlier than the segment,
		// more than a packet or the first keyframe's delay, and the drop compares
		// time in seconds so no timebase is needed.
		cut := (math.Round(keyframe/frameDuration) - float64(enc.reorderFrames)) * frameDuration
		// A packet exactly at the cut stays; a microsecond of slack covers the
		// product's rounding.
		return videoSeek, max(seek-2, 0), fmt.Sprintf("noise=drop=lt(pts*tb\\,%s)", seconds(cut-1e-6))
	}
	audioSeek, first := aacCut(enc.reorderFrames, base, frameDuration, keyframe, grid)
	return videoSeek, audioSeek, fmt.Sprintf("noise=drop=lt(pts\\,%d)", first)
}

// aacCut is where an AAC run seeks (relative to the file's start, as -ss counts) and the time in samples of the first
// packet that belongs to the segment whose first frame is keyframe (seconds on the file's clock), on the grid of a run
// from the start. reorder is how many frames the video encoder holds back before a keyframe.
func aacCut(reorder int, base, frameDuration, keyframe float64, grid int64) (seek float64, first int64) {
	// The muxer cuts audio at the keyframe's DTS. The encoder sees frame numbers,
	// so the keyframe's time rounds to a whole frame before the delay is
	// taken off; a source that doesn't start on a frame boundary would
	// otherwise be off by a fraction of a frame, enough to move the cut by
	// an audio packet.
	return aacCutAt((math.Round(keyframe/frameDuration)-float64(reorder))*frameDuration, base, grid, 1024, 0)
}

// aacCutAt is aacCut, for a frame of frameSamples samples and an encoder
// priming delay of seekShift samples past a whole frame, for the time
// (seconds on the source's clock) at which the muxer cuts the audio.
func aacCutAt(cut, base float64, grid, frameSamples, seekShift int64) (seek float64, first int64) {
	// The grid's phase on the file's own clock, which is what -ss counts.
	phase := float64(grid) - base*audioRate
	cut -= base
	frame := float64(frameSamples)
	// The run starts warmupFrames before the cut: the encoder emits nothing
	// for a frame's worth, and the delay is more than a frame of 12.5 fps.
	firstFrame := max(int(math.Floor((cut*audioRate-phase)/frame+1e-9))-warmupFrames, int(math.Ceil(-phase/frame)))
	seek = (float64(firstFrame)*frame + phase + float64(seekShift)) / audioRate
	return seek, int64(math.Ceil((cut*audioRate-phase)/frame-1e-6))*frameSamples + grid
}

// copyReadRate is how many times the film's speed a copy reads its input.
var copyReadRate = "5"

// CopyCommand builds the ffmpeg run for a copied stream: the video is copied
// and the audio is copied (spec.AudioCopy) or re-encoded, and one fragment is written for each keyframe, as
// g0.m4s, g1.m4s ... with init.mp4 beside them. gather joins the fragments
// into the playlist's segments, which ffmpeg can't cut the same way from every
// start: the hls muxer counts its segment lengths from where it began.
//
// The input is read at copyReadRate times the film's speed, which stops a copy
// from reading, writing and uploading the whole film as fast as the disk and
// the store allow. It does not follow the viewer: a copy of both
// streams opens the file once. A video copy with re-encoded audio opens it twice,
// once for the video and once for the audio, so ten times the film's bitrate is
// read while the job runs (twice the film's, per film), until the film ends or
// the job is stopped.
//
// codec is the source's video codec.
//
// video and audio say where in the source's clock (seconds) to begin, or are
// negative to begin at the start of the file. A run for segment N begins at
// the keyframe before it and its audio two seconds early, on the same
// encoder frame grid as a run from the start. A copied audio is the source's own packets
// and needs no grid or warm-up: it comes from the video's input and so begins at the video's cut. The video then reaches segment N's
// keyframe as it would in a run from the start, with the same decode time,
// and the audio is warm and whole by then, with no need to know which packet
// the muxer will cut at. What comes before segment N is dropped.
func CopyCommand(ctx context.Context, input string, spec playback.Spec, codec string, video, audio float64, dir string) (*exec.Cmd, error) {
	return fragmentCommand(ctx, input, spec, codec, video, audio, dir, nil, -1, nil, nil, probeKey{})
}

// RecodeCommand is CopyCommand for the video of a copy whose index was found wrong (spec.Recode): the
// picture is encoded, with a keyframe at each of cuts (the times, in the source's clock in seconds, at which
// the copy's playlist starts a segment), and the run begins at video, the start of the segment it makes
// first. Every keyframe is a cut as in a copy, so the fragments are the playlist's segments and gather joins
// them as it does for a copy. A run that begins mid-film starts its sound where the segment before it ended
// its own, so a player is sent no sound twice and none is missing: sent is that end, on the source's clock in
// seconds, and -1 when no segment before is stored (fallbackSoundCut).
func RecodeCommand(ctx context.Context, input string, spec playback.Spec, codec string, video, audio float64, cuts []float64, sent float64, dir string) (*exec.Cmd, error) {
	if _, err := recodeArgs(codec, spec); err != nil {
		return nil, err
	}
	return fragmentCommand(ctx, input, spec, codec, video, audio, dir, cuts, sent, nil, nil, probeKey{})
}

// fragmentCommand is the run that writes a copy's fragments, with the video as it is (cuts nil) or encoded.
func fragmentCommand(ctx context.Context, input string, spec playback.Spec, codec string, video, audio float64, dir string, cuts []float64, sent float64, src *media.Source, cache *probeCache, pkey probeKey) (*exec.Cmd, error) {
	hasAudio := spec.AudioIndex >= 0
	recode := spec.Recode != ""
	// Every tool of the run reads only the film it was given, as a reading does.
	confined := mediatool.Confined(input, mediatool.FilmFormats)
	var base, frame float64
	var pinRate string
	if video >= 0 {
		var err error
		if !recode {
			if pBase, ok := persistedBase(src); ok {
				base = pBase
			} else {
				base, frame, err = cache.timing(pkey, func() (float64, float64, error) {
					return sourceTiming(ctx, input, confined...)
				})
			}
		} else if pBase, pFrame, ok := persistedTiming(src); ok {
			base, frame = pBase, pFrame
		} else {
			base, frame, pinRate, err = cache.timingWithRate(pkey, func() (float64, float64, string, error) {
				return sourceTimingWithRate(ctx, input, confined...)
			})
		}
		if err != nil {
			return nil, err
		}
	}
	// Errors only: -readrate logs a warning each time it lets ffmpeg read again.
	args := []string{"-nostdin", "-v", "error", "-progress", "pipe:1", "-nostats", "-y", "-copyts"}
	if video >= 0 {
		if recode {
			// The first frame at or after the segment's start, as Command cuts a restart.
			args = append(args, "-ss", seconds(max(video-base-frame/4, 0)))
		} else {
			// A little past the keyframe: the seek goes to the last one at or before
			// the time, and the file's own times are exact to a millisecond.
			args = append(args, "-ss", seconds(max(video-base, 0)+0.005))
		}
	}
	rate := []string{"-readrate", copyReadRate}
	if recode {
		rate = nil // The encoder holds the run back.
	}
	args = append(args, rate...)
	args = append(args, confined...)
	args = append(args, "-i", input)
	both := spec.AudioCopy != ""
	// A copied audio is the source's own packets and needs no grid of its own, so
	// it comes from the one input; only a re-encoded track opens the file again,
	// to start its AAC frames on their own grid.
	// A fallback's restart begins its audio before the segment, and drops what the segment before it holds (as a
	// restart of a re-encode does, seamPlan): its first segment has the sound that follows on, none sent before.
	hdr := recode && spec.HDR != ""
	restart := recode && video >= 0 && hasAudio
	var soundCut float64
	if restart {
		soundCut = fallbackSoundCut(codec, video, frame, sent)
	}
	drop := ""
	if restart && both {
		drop = fmt.Sprintf("noise=drop=lt(pts*tb\\,%s)", seconds(soundCut-1e-6))
	}
	if hasAudio && !both {
		switch {
		case restart:
			var grid int64
			if sent >= 0 {
				// sent is the previous stored segment's last packet plus 1 ms
				// (soundEndOf); recover that packet's exact sample grid so the
				// fallback follows on from it.
				grid = int64(math.Round((sent - 0.001) * audioRate))
			} else {
				var err error
				grid, err = audioGrid(ctx, input, spec, confined...)
				if err != nil {
					return nil, err
				}
			}
			_, _, frameSamples := audioEncode(spec)
			seek, first := aacCutAt(soundCut, base, grid, frameSamples, audioDelay(spec))
			args = append(args, "-ss", seconds(seek))
			drop = fmt.Sprintf("noise=drop=lt(pts\\,%d)", first)
		case hdr || (recode && codec == "av1"):
			// The run from the start opens the track as audioGrid does, so that its packets are on the grid a restart cuts on.
			args = append(args, "-ss", seconds(0))
		case audio >= 0:
			// A copy's restart seeks floored to a frame from the file's start.
			// Seeking on the measured encoder grid instead (as a fallback's
			// restart does, where packets are dropped at a cut) aligns the
			// content partition but leaves the muxed packet times 240 samples
			// (5 ms) from a run from the start's, the muxer's priming residue
			// on E-AC-3; the floor's own error is the source clock's rounding,
			// about a millisecond on Matroska.
			_, _, frameSamples := audioEncode(spec)
			frameDuration := float64(frameSamples) / audioRate
			args = append(args, "-ss", seconds(math.Floor(max(audio-base, 0)/frameDuration)*frameDuration))
		}
		args = append(args, rate...)
		args = append(args, confined...)
		args = append(args, "-i", input)
	}
	args = append(args, "-map", "0:v:0")
	if recode {
		picture := fmt.Sprintf("yadif=mode=send_frame:parity=auto:deint=interlaced,scale=%d:%d:flags=bicubic", spec.Width, spec.Height)
		if spec.ToneMap != "" {
			// RecodeCommand's tone-map fallback is left uncapped on purpose: the
			// cap targets Command's live and prepared tone-map re-encodes.
			picture += "," + playback.ToneMapFilter(spec.ToneMap)
		}
		encode, _ := recodeArgs(codec, spec)
		args = append(args, "-vf", picture+","+recodeFormat(spec))
		args = append(args, encode...)
		times := make([]string, len(cuts))
		for i, cut := range cuts {
			times[i] = seconds(cut)
		}
		args = append(args, "-force_key_frames", strings.Join(times, ","))
		if pinRate != "" {
			args = append(args, "-r", pinRate)
		}
	} else {
		args = append(args, "-c:v", "copy")
		if codec == "hevc" {
			// The muxer writes hvc1 or hev1 by the ffmpeg version and the input's
			// container, which would give workers different init segments. hvc1 is
			// what the master playlist's CODECS says and what Chrome and Safari take.
			args = append(args, "-tag:v", "hvc1")
			if spec.StripDolbyVision {
				// Keep only the HDR10 base layer: a client without the file's
				// Dolby Vision profile would otherwise pick a Dolby Vision decoder
				// from the markers and show wrong colours.
				args = append(args, "-bsf:v", "dovi_split=mode=bl")
			}
		}
	}
	if hasAudio && both {
		args = append(args, "-map", "0:"+strconv.Itoa(spec.AudioIndex), "-c:a", "copy")
	} else if hasAudio {
		args = append(args, "-map", "1:"+strconv.Itoa(spec.AudioIndex))
		args = append(args, audioEncodeArgs(spec)...)
	}
	if drop != "" {
		args = append(args, "-bsf:a", drop)
	}
	// Whatever Dolby Vision the file's picture has stays in a copy unless it is stripped; a re-encode has none.
	keepsDolbyVision := !recode && !spec.StripDolbyVision && (codec == "hevc" || codec == "av1")
	return mediatool.Command(ctx, "ffmpeg", append(args, fragmentOutput(dir, keepsDolbyVision)...)...), nil
}

// recodeReorder is how many frames recodeArgs' encoders hold back before a keyframe:
// 2 for x264 and x265 (bframes=2), 0 for SVT-AV1 (packets carry pts == dts).
func recodeReorder(codec string) float64 {
	if codec == "av1" {
		return 0
	}
	return 2
}

// fallbackSoundCut is where, on the source's clock in seconds, a fallback's restart at video starts its sound: where
// the segment a player is sent before it ended its own (sent, read from that segment), or, with none stored, where
// the fallback's own will end it when it makes it: the muxer cuts the sound at the keyframe's decode time, and the
// encoder holds recodeReorder frames back.
func fallbackSoundCut(codec string, video, frame, sent float64) float64 {
	if sent >= 0 {
		return sent
	}
	// The encoder sees frame numbers, as aacCut says.
	return (math.Round(video/frame) - recodeReorder(codec)) * frame
}

// fragmentOutput is the muxer's end of the command that writes fragments, g0.m4s, g1.m4s ... with init.mp4.
// keepsDolbyVision says the stream is a copy that still has the file's Dolby Vision layers, if the file has any.
func fragmentOutput(dir string, keepsDolbyVision bool) []string {
	options := "use_editlist=0:avoid_negative_ts=disabled:movflags=+frag_discont+skip_sidx"
	if keepsDolbyVision {
		// The MP4 muxer writes the dvcC or dvvC box of a Dolby Vision picture (and hvcE, of a profile 7 one) only
		// under strict=unofficial, and without a word at -v error. Only the muxer is given it: -strict on the
		// output reaches the encoders as well, and a re-encode must never carry the box (Command says why).
		options += ":strict=unofficial"
	}
	return []string{
		"-output_ts_offset", strconv.Itoa(tsOffset),
		// Every keyframe is a cut: the segment length is so short that the muxer
		// is always past it.
		"-f", "hls", "-hls_time", "0.001", "-hls_list_size", "0",
		"-hls_segment_type", "fmp4", "-hls_flags", "temp_file", "-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_options", options,
		"-hls_segment_filename", filepath.Join(dir, "g%d.m4s"), filepath.Join(dir, "index.m3u8"),
	}
}

// recodeFormat is the pixel format of a fallback's picture: 8 bits, except for an HDR copy's (spec.HDR), which keeps
// its 10 bits. No tags are named: the decoded frames carry the copy's own and the encoders write them (compat/captures/hdr-fallback-12.4.md).
func recodeFormat(spec playback.Spec) string {
	if spec.HDR != "" {
		return "format=yuv420p10le"
	}
	return "format=yuv420p"
}

// recodeArgs is the encoder of a copy's video that is made again: the codec the copy had, since the
// player's buffer is typed by the master playlist's, with fixed B-frames and closed GOPs where the
// encoder reorders frames, and a keyframe only where the playlist cuts (scene-cut detection off,
// keyframe interval far off).
func recodeArgs(codec string, spec playback.Spec) ([]string, error) {
	vb := spec.VideoBitrate
	switch codec {
	case "h264":
		return []string{"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-level", "51",
			"-crf", "23", "-maxrate", strconv.FormatInt(vb, 10), "-bufsize", strconv.FormatInt(2*vb, 10),
			"-x264-params", "bframes=2:b-adapt=0:open-gop=0:scenecut=0:keyint=100000", "-forced-idr", "1"}, nil
	case "hevc":
		return []string{"-c:v", "libx265", "-preset", "veryfast", "-tag:v", "hvc1", "-crf", "26",
			"-x265-params", fmt.Sprintf("bframes=2:b-adapt=0:open-gop=0:scenecut=0:keyint=100000:vbv-maxrate=%d:vbv-bufsize=%d:log-level=error", vb/1000, 2*vb/1000),
			"-forced-idr", "1"}, nil
	case "av1":
		return []string{"-c:v", "libsvtav1", "-preset", "10", "-crf", "32", "-g", "100000", "-svtav1-params", "scd=0"}, nil
	}
	return nil, fmt.Errorf("a %s copy whose keyframe index was found wrong cannot go on: its re-encode fallback is not built", codec)
}

func seconds(v float64) string { return strconv.FormatFloat(v, 'f', 6, 64) }

func parseFrameDuration(raw string) (float64, bool) {
	numerator, denominator, found := strings.Cut(raw, "/")
	if !found {
		return 0, false
	}
	n, err1 := strconv.ParseFloat(numerator, 64)
	d, err2 := strconv.ParseFloat(denominator, 64)
	if err1 != nil || err2 != nil || math.IsNaN(n) || math.IsInf(n, 0) || math.IsNaN(d) || math.IsInf(d, 0) || n <= 0 || d <= 0 {
		return 0, false
	}
	dur := d / n
	if math.IsNaN(dur) || math.IsInf(dur, 0) || dur <= 0 {
		return 0, false
	}
	return dur, true
}

func firstVideoStream(src *media.Source) (media.MediaStream, bool) {
	if src == nil {
		return media.MediaStream{}, false
	}
	for _, st := range src.Streams {
		if st.Type == "Video" {
			return st, true
		}
	}
	return media.MediaStream{}, false
}

func persistedBase(src *media.Source) (base float64, ok bool) {
	if src == nil || src.StartTicks == nil {
		return 0, false
	}
	return float64(*src.StartTicks) / ticksPerSecond, true
}

func persistedTiming(src *media.Source) (base, frameDuration float64, ok bool) {
	base, ok = persistedBase(src)
	if !ok {
		return 0, 0, false
	}
	vs, found := firstVideoStream(src)
	if !found {
		return 0, 0, false
	}
	if frameRateMismatchFloat(vs.RFrameRate, vs.AverageFrameRate) {
		return 0, 0, false
	}
	frameDuration, ok = parseFrameDuration(vs.RFrameRate)
	if !ok {
		return 0, 0, false
	}
	return base, frameDuration, true
}

func persistedStart(src *media.Source) (first float64, anyPacket, ok bool) {
	if src == nil || src.Container == "" {
		return 0, false, false
	}
	vs, found := firstVideoStream(src)
	if !found || vs.StartTicks == nil {
		return 0, false, false
	}
	return float64(*vs.StartTicks) / ticksPerSecond, isMPEGTSFormat(src.Container), true
}

// frameRateMismatchRatio flags sources whose container r_frame_rate diverges
// from avg_frame_rate enough that ffmpeg may encode at a different constant
// rate than r_frame_rate (including VFR MP4s such as 15->60 fps and TS clips
// whose SPS rate varies by seek point).
const frameRateMismatchRatio = 1.01

func frameRateMismatch(rFrameRate, avgFrameRate string) bool {
	rDur, ok := parseFrameDuration(rFrameRate)
	if !ok {
		return false
	}
	aDur, ok := parseFrameDuration(avgFrameRate)
	if !ok {
		return false
	}
	return rDur >= aDur*frameRateMismatchRatio || aDur >= rDur*frameRateMismatchRatio
}

func frameRateMismatchFloat(rFrameRate string, avgFPS float64) bool {
	if math.IsNaN(avgFPS) || math.IsInf(avgFPS, 0) || avgFPS <= 0 {
		return false
	}
	rDur, ok := parseFrameDuration(rFrameRate)
	if !ok {
		return false
	}
	aDur := 1 / avgFPS
	return rDur >= aDur*frameRateMismatchRatio || aDur >= rDur*frameRateMismatchRatio
}

// parseTimebase parses framecrc's "#tb 0: <num>/<den>" timebase into the
// corresponding frame duration and inverted "-r" rate string. Values outside
// [1, 240] fps are rejected so a demuxer clock is never mistaken for a frame
// rate.
func parseTimebase(raw string) (frameDuration float64, rate string, ok bool) {
	numStr, denStr, found := strings.Cut(strings.TrimSpace(raw), "/")
	if !found {
		return 0, "", false
	}
	num, err1 := strconv.ParseInt(strings.TrimSpace(numStr), 10, 64)
	den, err2 := strconv.ParseInt(strings.TrimSpace(denStr), 10, 64)
	if err1 != nil || err2 != nil || num <= 0 || den <= 0 {
		return 0, "", false
	}
	fps := float64(den) / float64(num)
	if fps < 1 || fps > 240 {
		return 0, "", false
	}
	dur := float64(num) / float64(den)
	if math.IsNaN(dur) || math.IsInf(dur, 0) || dur <= 0 {
		return 0, "", false
	}
	return dur, fmt.Sprintf("%d/%d", den, num), true
}

// probeOutputFrameRate asks ffmpeg for the exact rational video timebase it
// selects when encoding the first frame from the start of the file.
func probeOutputFrameRate(ctx context.Context, input string, before ...string) (rate string, frameDuration float64, ok bool, err error) {
	args := slices.Concat([]string{"-nostdin", "-v", "error", "-copyts", "-ss", seconds(0)}, before,
		[]string{"-i", input, "-map", "0:v:0", "-frames:v", "1", "-c:v", "rawvideo", "-f", "framecrc", "-"})
	res, err := mediatool.Run(ctx, "ffmpeg", args, mediatool.Options{OfTranscode: true})
	if err != nil {
		var failed *mediatool.Error
		if errors.As(err, &failed) && failed.Output != "" {
			return "", 0, false, fmt.Errorf("probing output frame rate: %w: %s", err, failed.Output)
		}
		return "", 0, false, fmt.Errorf("probing output frame rate: %w", err)
	}
	for _, line := range strings.Split(string(res.Stdout), "\n") {
		if tb, found := strings.CutPrefix(strings.TrimSpace(line), "#tb 0:"); found {
			dur, r, valid := parseTimebase(tb)
			return r, dur, valid, nil
		}
	}
	return "", 0, false, errors.New("probing output frame rate: ffmpeg reported no video timebase")
}

// sourceTimingRaw probes the source's start_time, r_frame_rate, and avg_frame_rate.
func sourceTimingRaw(ctx context.Context, input string, before ...string) (base, frameDuration float64, rRate, avgRate string, err error) {
	out, err := ffprobe(ctx, append(before, "-select_streams", "v:0", "-show_entries", "format=start_time:stream=r_frame_rate,avg_frame_rate", "-of", "json", input)...)
	if err != nil {
		return 0, 0, "", "", err
	}
	var parsed struct {
		Format struct {
			StartTime string `json:"start_time"`
		} `json:"format"`
		Streams []struct {
			RFrameRate   string `json:"r_frame_rate"`
			AvgFrameRate string `json:"avg_frame_rate"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil || len(parsed.Streams) == 0 {
		return 0, 0, "", "", errors.New("ffprobe found no video stream")
	}
	base, _ = strconv.ParseFloat(parsed.Format.StartTime, 64)
	rRate = parsed.Streams[0].RFrameRate
	avgRate = parsed.Streams[0].AvgFrameRate
	frameDuration, ok := parseFrameDuration(rRate)
	if !ok {
		return 0, 0, "", "", fmt.Errorf("source frame rate %q", rRate)
	}
	return base, frameDuration, rRate, avgRate, nil
}

// sourceTiming returns the source's start time and the duration of one video
// frame.
func sourceTiming(ctx context.Context, input string, before ...string) (base, frameDuration float64, err error) {
	base, frameDuration, _, _, err = sourceTimingRaw(ctx, input, before...)
	return base, frameDuration, err
}

// sourceTimingWithRate returns sourceTiming's start time and frame duration,
// resolving ffmpeg's actual start-of-file output rate (and returning pinRate
// when it differs from r_frame_rate) for sources whose r_frame_rate and
// avg_frame_rate disagree.
func sourceTimingWithRate(ctx context.Context, input string, before ...string) (base, frameDuration float64, pinRate string, err error) {
	base, rDur, rRate, avgRate, err := sourceTimingRaw(ctx, input, before...)
	if err != nil {
		return 0, 0, "", err
	}
	if !frameRateMismatch(rRate, avgRate) {
		return base, rDur, "", nil
	}
	rate, outDur, ok, err := probeOutputFrameRate(ctx, input, before...)
	if err != nil {
		return 0, 0, "", err
	}
	if !ok {
		return base, rDur, "", nil
	}
	// Always pin restarts to the resolved start-of-file rate even when it
	// matches r_frame_rate, so seeking into a lower-rate section (for example,
	// 30->15 or 60->30 MPEG-TS) cannot switch output rate or init.mp4 timescale.
	return base, outDur, rate, nil
}

// filmStart is the time of the first frame a run from the film's start encodes, however long after the file's start
// its picture begins: the video's first keyframe, since a TS recording can begin partway through a group of pictures,
// whose frames before its first keyframe can't be decoded; or the first frame at or after 0 when that keyframe is before
// it. anyPacket says whether the container's seek lands on any packet rather than a keyframe, as MPEG-TS's does.
func filmStart(ctx context.Context, input string, before ...string) (first float64, anyPacket bool, err error) {
	// Most films begin on a keyframe, so one packet is read first, and a group of pictures only when it is not one.
	for _, packets := range []int{1, 1024} {
		out, err := ffprobe(ctx, slices.Concat(before, []string{"-select_streams", "v:0", "-read_intervals", fmt.Sprintf("%%+#%d", packets),
			"-show_entries", "format=format_name:packet=pts_time,flags", "-of", "json", input})...)
		if err != nil {
			return 0, false, err
		}
		var parsed struct {
			Format struct {
				FormatName string `json:"format_name"`
			} `json:"format"`
			Packets []struct {
				PTS   string `json:"pts_time"`
				Flags string `json:"flags"`
			} `json:"packets"`
		}
		if err := json.Unmarshal(out, &parsed); err != nil {
			return 0, false, fmt.Errorf("reading where the film's picture starts: %w", err)
		}
		anyPacket = parsed.Format.FormatName == "mpegts"
		for _, packet := range parsed.Packets {
			pts, err := strconv.ParseFloat(packet.PTS, 64)
			if err != nil || !strings.HasPrefix(packet.Flags, "K") {
				continue
			}
			if pts < 0 {
				// Frames before 0 (an MP4's edit list) are dropped, and a run from the start begins at the first after.
				first, err = firstFrameAt(ctx, input, 0, before...)
				return first, anyPacket, err
			}
			return pts, anyPacket, nil
		}
	}
	return 0, false, errors.New("no keyframe in the first 1024 frames of the film's picture")
}

// firstFrameAt returns the time of the first source video frame at or after t. A short read with little stream
// analysis finds it in nearly every film. Its answer is taken only when the frame is close to t: the read stops at
// the first packet at or past t+1, and an earlier frame can be decoded after that one, by as much as the codec
// reorders (16 frames, under 0.75 s from 23 fps up). With so little analysis it may also leave out a packet's
// time that a longer read works out, so its answer needs a time on every packet. Anything else is read again.
func firstFrameAt(ctx context.Context, input string, t float64, before ...string) (float64, error) {
	frame, timed, err := frameRead(ctx, input, t, 1, slices.Concat(before, []string{"-probesize", "32768", "-analyzeduration", "0"})...)
	if err == nil && timed && frame <= t+0.25 {
		return frame, nil
	}
	frame, _, err = frameRead(ctx, input, t, 2, before...)
	return frame, err
}

// frameRead looks for that frame in the window seconds from t. ffprobe starts reading at the keyframe before t,
// and counts the interval's end as an absolute time. timed reports that every packet read has a time.
func frameRead(ctx context.Context, input string, t, window float64, before ...string) (frame float64, timed bool, err error) {
	out, err := ffprobe(ctx, slices.Concat(before, []string{"-select_streams", "v:0", "-read_intervals", seconds(t) + "%" + seconds(t+window),
		"-show_entries", "packet=pts_time", "-of", "csv=p=0", input})...)
	if err != nil {
		return 0, false, err
	}
	timed = true
	first := math.Inf(1)
	for _, line := range strings.Fields(string(out)) {
		pts, err := strconv.ParseFloat(strings.TrimRight(line, ","), 64)
		if err != nil {
			timed = false
		} else if pts >= t-1e-6 {
			first = min(first, pts)
		}
	}
	if math.IsInf(first, 1) {
		return 0, timed, fmt.Errorf("no video frame at %.3fs", t)
	}
	return first, timed, nil
}

// tsFrameAt is firstFrameAt for MPEG-TS, whose seek lands on the last packet decoded at or before its time, keyframe
// or not: from t, ffprobe would miss a frame shown after t but decoded before it, and ffmpeg could not decode the frame
// at all. So it reads from earlier, and also returns decodeFrom, the decode time of the keyframe the frame is decoded
// from, where a run must open the film. It looks further back until it finds that keyframe.
func tsFrameAt(ctx context.Context, input string, t float64, before ...string) (frame, decodeFrom float64, err error) {
	for lookback := 2.0; lookback <= 64; lookback *= 2 {
		out, err := ffprobe(ctx, slices.Concat(before, []string{"-select_streams", "v:0", "-read_intervals", seconds(t-lookback) + "%" + seconds(t+2),
			"-show_entries", "packet=pts_time,dts_time,flags", "-of", "csv=p=0", input})...)
		if err != nil {
			return 0, 0, err
		}
		type packet struct {
			pts, dts float64
			key      bool
		}
		var packets []packet // In the order they are decoded
		frame = math.Inf(1)
		for _, line := range strings.Fields(string(out)) {
			fields := strings.Split(line, ",")
			if len(fields) < 3 {
				continue
			}
			pts, ptsErr := strconv.ParseFloat(fields[0], 64)
			dts, dtsErr := strconv.ParseFloat(fields[1], 64)
			if ptsErr != nil || dtsErr != nil {
				continue
			}
			packets = append(packets, packet{pts, dts, strings.HasPrefix(fields[2], "K")})
			if pts >= t-1e-6 {
				frame = min(frame, pts)
			}
		}
		if math.IsInf(frame, 1) {
			return 0, 0, fmt.Errorf("no video frame at %.3fs", t)
		}
		decodeFrom = math.NaN()
		for _, candidate := range packets {
			if candidate.key && candidate.pts <= frame {
				decodeFrom = candidate.dts
			}
		}
		if !math.IsNaN(decodeFrom) {
			return frame, decodeFrom, nil
		}
	}
	return 0, 0, fmt.Errorf("no keyframe within 64 s before the video frame at %.3fs", t)
}

// cueLookback is how far before its cut a run begins that draws an image track
// whose cue times are not known: MPEG-TS, a Matroska file without cue points for
// the track. A cue that began earlier is missed until the next one.
const cueLookback = 10.0

// cueStart is the time a run with its first frame at t must open the film at to
// read the picture of the image track showing there: with the track's cue points
// known it is the start of that picture (t if none is showing); without them,
// cueLookback before t.
func cueStart(image *playback.Stream, t float64) (float64, error) {
	if image.OpenAt == nil {
		return t - cueLookback, nil
	}
	open, err := image.OpenAt(t)
	if errors.Is(err, library.ErrUnknownPicture) {
		return t - cueLookback, nil
	}
	return open, err
}

func ffprobe(ctx context.Context, args ...string) ([]byte, error) {
	return ffprobeFrom(ctx, nil, args...)
}

// ffprobeFrom runs ffprobe with stdin as its input, if there is one.
func ffprobeFrom(ctx context.Context, stdin io.Reader, args ...string) ([]byte, error) {
	res, err := mediatool.Run(ctx, "ffprobe", append([]string{"-v", "error"}, args...), mediatool.Options{Stdin: stdin, OfTranscode: true})
	if err != nil {
		return nil, fmt.Errorf("ffprobe: %w: %s", err, strings.TrimSpace(string(res.Stderr)))
	}
	return res.Stdout, nil
}
