package transcode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"jellyscale/internal/mediatool"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// Independent audio-only reads are paced to bound source storage and network
// bandwidth so audio work never starves real-time video playback.
const (
	audioReadRate             = "2.0"
	audioReadRateInitialBurst = "8"
)

// ErrAudioCopyMisaligned reports that a copied audio track starts more than
// one audio frame away from the video start and therefore cannot be produced
// as an independent rendition without re-encoding away fidelity.
var ErrAudioCopyMisaligned = errors.New("copied audio is not aligned with the video start")

// audioStartTime probes the first packet presentation timestamp (in seconds)
// of audio stream index.
func audioStartTime(ctx context.Context, input string, index int, before ...string) (float64, error) {
	out, err := ffprobe(ctx, slices.Concat(before, []string{
		"-select_streams", strconv.Itoa(index),
		"-read_intervals", "%+#1",
		"-show_entries", "packet=pts_time",
		"-of", "json", input,
	})...)
	if err != nil {
		return 0, err
	}
	var parsed struct {
		Packets []struct {
			PTS string `json:"pts_time"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return 0, fmt.Errorf("reading audio start time: %w", err)
	}
	if len(parsed.Packets) == 0 {
		return 0, fmt.Errorf("audio stream %d has no packets", index)
	}
	start, err := strconv.ParseFloat(parsed.Packets[0].PTS, 64)
	if err != nil {
		return 0, fmt.Errorf("parsing audio start time %q: %w", parsed.Packets[0].PTS, err)
	}
	return start, nil
}

// audioRestartPlan computes the seek position, warm-up first_pts anchor, and
// packet-drop threshold (in samples on the output encoder grid) for a
// re-encoded audio-only run starting at segment start.
func audioRestartPlan(base, videoStart float64, frameSamples, seekShift int64, cut float64) (seek float64, warmPts, first int64) {
	originSamples := int64(math.Round(videoStart * audioRate))
	phase := float64(originSamples) - base*audioRate
	cutRel := cut - base
	frame := float64(frameSamples)
	warmFrame := max(int64(math.Floor((cutRel*audioRate-phase)/frame+1e-9))-warmupFrames, int64(math.Ceil(-phase/frame)))
	seek = (float64(warmFrame)*frame + phase + float64(seekShift)) / audioRate
	warmPts = warmFrame*frameSamples + originSamples
	first = int64(math.Ceil((cutRel*audioRate-phase)/frame-1e-6))*frameSamples + originSamples
	return seek, warmPts, first
}

// AudioCommand builds the ffmpeg command that writes a single fragmented MP4
// stream of per-frame audio fragments to stdout (pipe:1) for coalescing onto
// layout boundaries anchored at videoStart (in seconds on the source clock).
func AudioCommand(ctx context.Context, input string, spec playback.Spec, layout playback.Layout, videoStart float64, start int) (*exec.Cmd, error) {
	if !spec.AudioOnly {
		return nil, errors.New("AudioCommand requires an audio-only spec")
	}
	if spec.AudioIndex < 0 {
		return nil, errors.New("audio-only spec has no audio stream index")
	}
	if layout.Count() == 0 {
		return nil, errors.New("audio layout is empty")
	}
	if start < 0 || start >= layout.Count() {
		return nil, fmt.Errorf("audio start segment %d out of range [0, %d)", start, layout.Count())
	}
	confined := mediatool.Confined(input, mediatool.FilmFormats)
	copied := spec.AudioCopy != ""
	var base float64
	if start > 0 {
		var err error
		if base, _, err = sourceTiming(ctx, input, confined...); err != nil {
			return nil, err
		}
	}
	if copied {
		audioStart, err := audioStartTime(ctx, input, spec.AudioIndex, confined...)
		if err != nil {
			return nil, err
		}
		if !playback.AudioCopyAligned(audioStart, videoStart, spec.AudioCopy) {
			return nil, fmt.Errorf("%w: audio starts at %.3fs, video starts at %.3fs (%s)", ErrAudioCopyMisaligned, audioStart, videoStart, spec.AudioCopy)
		}
	}

	args := []string{"-nostdin", "-v", "error", "-y", "-copyts"}
	originSamples := int64(math.Round(videoStart * audioRate))
	totalDur := float64(layout.End) / ticksPerSecond
	var drop, filter string

	if copied {
		if start > 0 {
			cut := videoStart + float64(layout.Starts[start])/ticksPerSecond
			seek := max(cut-max(base, 0)-2, 0)
			args = append(args, "-ss", seconds(seek))
			drop = fmt.Sprintf("noise=drop=lt(pts*tb\\,%s)", seconds(cut-1e-6))
		}
	} else {
		_, _, frameSamples := audioEncode(spec)
		anchor := originSamples
		remainDur := totalDur
		if start > 0 {
			cut := videoStart + float64(layout.Starts[start])/ticksPerSecond
			seek, warmPts, first := audioRestartPlan(base, videoStart, frameSamples, audioDelay(spec), cut)
			args = append(args, "-ss", seconds(seek))
			anchor = warmPts
			remainDur = max(totalDur-float64(warmPts-originSamples)/audioRate, 0)
			drop = fmt.Sprintf("noise=drop=lt(pts\\,%d)", first)
		}
		filter = fmt.Sprintf("aresample=async=1:min_hard_comp=0.001:first_pts=%d,apad=whole_dur=%s", anchor, seconds(remainDur))
	}

	args = append(args, "-readrate", audioReadRate, "-readrate_initial_burst", audioReadRateInitialBurst)
	args = append(args, confined...)
	args = append(args, "-i", input)
	args = append(args, "-map", "0:"+strconv.Itoa(spec.AudioIndex), "-vn", "-sn", "-dn")
	if filter != "" {
		args = append(args, "-af", filter)
	}
	if copied {
		args = append(args, "-c:a", "copy")
	} else {
		args = append(args, audioEncodeArgs(spec)...)
	}
	if drop != "" {
		args = append(args, "-bsf:a", drop)
	}
	args = append(args,
		"-output_ts_offset", strconv.Itoa(tsOffset),
		"-f", "mp4",
		"-use_editlist", "0",
		"-avoid_negative_ts", "disabled",
		"-movflags", "+empty_moov+default_base_moof+frag_discont+frag_every_frame+delay_moov",
		"pipe:1",
	)
	return mediatool.Command(ctx, "ffmpeg", args...), nil
}

// encodeAudio produces an independent audio-only rendition aligned to the
// video's deterministic start and shared Layout boundaries.
func (w *Worker) encodeAudio(ctx context.Context, job claimed, log *slog.Logger) (ended error) {
	source, found, err := w.Sources.Source(ctx, job.Spec.Item, job.Spec.Source)
	if err != nil {
		return fromPool(err)
	}
	if !found || source.ETag != job.Spec.ETag {
		return errors.New("the source file has changed or is gone")
	}
	film := playback.Source{RunTimeTicks: source.RunTimeTicks, Streams: source.Streams}
	if job.Spec.LengthMs > 0 {
		film.RunTimeTicks = job.Spec.LengthMs * (ticksPerSecond / 1000)
	}
	layout := film.Layout(false)
	if layout.Count() == 0 {
		return errors.New("the source has no duration to lay out audio segments")
	}
	if job.Start >= layout.Count() {
		log.Info("audio transcode has nothing left to make", "start", job.Start, "segments", layout.Count())
		return nil
	}
	films, err := w.Media(source.StoreURI)
	if err != nil {
		return fromStore(source.StoreURI, err)
	}
	read := &readWatch{}
	defer func() {
		w.fileChanged(ctx, source.ID, source.ETag, errors.Join(ended, read.failure()))
		ended = filesOwn(ended, read.failure(), w.Scratch)
	}()
	input, closeInput, err := store.InputWatched(ctx, films, source.Key, source.Size, source.ETag, read.fail, read)
	if err != nil {
		return fromStore(source.StoreURI, err)
	}
	defer closeInput()
	confined := mediatool.Confined(input, mediatool.FilmFormats)
	videoStart, _, err := filmStart(ctx, input, confined...)
	if err != nil {
		return err
	}
	scratch, err := w.workFolder()
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(scratch, "audio-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	cmd, err := AudioCommand(ctx, input, job.Spec, layout, videoStart, job.Start)
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr tail
	cmd.Stderr = &stderr
	if err := mediatool.Start(cmd); err != nil {
		return err
	}
	job.progress.setPID(cmd.Process.Pid)

	coalesceDone := make(chan error, 1)
	exited := make(chan error, 1)
	go func() {
		err := coalesceAudioDir(stdout, dir, layout, videoStart, job.Start, func(filmSec float64) {
			job.progress.addFilm(filmSec)
		})
		if err != nil {
			// Drain stdout instead of closing early so a consumer error never
			// sends SIGPIPE/EPIPE to ffmpeg before Wait collects its status.
			_, _ = io.Copy(io.Discard, stdout)
		}
		coalesceDone <- err
		// Wait only after the coalescer finishes reading stdout, since cmd.Wait
		// closes the StdoutPipe read end.
		werr := cmd.Wait()
		job.progress.setPID(0)
		exited <- werr
	}()

	stop := func(reason string, attrs ...any) {
		log.Info("stopping audio ffmpeg", append([]any{"reason", reason}, attrs...)...)
		cmd.Process.Kill() //nolint:errcheck
		<-coalesceDone
		<-exited
	}

	next := job.Start
	limit := limitFor(layout, job.Start, w.lead())
	unbounded := limit >= layout.Count()
	limitAt := time.Now()
	paused := false
	freed := false
	waiting := false
	progressed, progressAt := next, time.Now()
	var ffmpegDone bool
	var ffmpegErr error
	var coalesceDoneFlag bool
	var coalesceErr error

	upload := func(final bool) (caughtUp bool, err error) {
		for {
			job.lease.turn()
			if next >= layout.Count() {
				return false, nil
			}
			if !final && next >= limit {
				return false, nil
			}
			name := filepath.Join(dir, strconv.Itoa(next)+".m4s")
			if _, err := os.Stat(name); err != nil {
				return false, nil
			}
			if err := keptFile(name, "moof", "mdat"); err != nil {
				return false, err
			}
			if err := w.upload(ctx, job, next, name); err != nil {
				return false, err
			}
			w.noteMade(job, next)
			next++
			if w.stored(ctx, job.Hash, job.Generation, next) {
				w.recordStoredRun(ctx, job, log, next, layout.Count())
				return true, nil
			}
		}
	}

	gate := func() bool {
		if unbounded {
			return true
		}
		_, err := os.Stat(filepath.Join(dir, strconv.Itoa(limit-1)+".m4s"))
		wait := limit < layout.Count() && err == nil
		if (wait || paused || freed) && time.Since(limitAt) >= leadCheck {
			limitAt = time.Now()
			at, served, free, err := w.furthest(ctx, job, next)
			switch {
			case err != nil:
				log.Warn("reading the viewers' segments failed", "error", err)
			case free:
				limit, freed = layout.Count(), true
			case paused && !served:
				return false
			default:
				limit, freed = limitFor(layout, at, w.lead()), false
			}
			_, err = os.Stat(filepath.Join(dir, strconv.Itoa(limit-1)+".m4s"))
			wait = limit < layout.Count() && err == nil
		}
		switch {
		case wait && !paused:
			if err := pauseProcess(cmd.Process, true); err != nil {
				log.Warn("audio ffmpeg cannot be paused here, so this job runs without a lead limit", "error", err)
				limit, unbounded = layout.Count(), true
				return true
			}
			paused = true
			job.progress.pause(true)
		case !wait && paused:
			if err := pauseProcess(cmd.Process, false); err != nil {
				log.Error("resuming audio ffmpeg failed", "error", err)
				return true
			}
			paused = false
			job.progress.pause(false)
		}
		return true
	}

	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for {
		job.lease.turn()
		if ffmpegDone && coalesceDoneFlag {
			caughtUp, uploadErr := upload(true)
			for errors.Is(uploadErr, errWaiting) && ctx.Err() == nil {
				job.lease.turn()
				time.Sleep(100 * time.Millisecond)
				caughtUp, uploadErr = upload(true)
			}
			if errors.Is(uploadErr, errWaiting) {
				uploadErr = fmt.Errorf("%w: %v", errInterrupted, uploadErr)
			}
			if ffmpegErr != nil {
				return ffmpegExit{ffmpegErr, stderr.String()}
			}
			if coalesceErr != nil {
				return fmt.Errorf("%w: %s", coalesceErr, stderr.String())
			}
			if uploadErr != nil {
				return fmt.Errorf("%w: %s", uploadErr, stderr.String())
			}
			if next <= job.Start {
				return fmt.Errorf("audio ffmpeg ended without a segment: %s", stderr.String())
			}
			if next < layout.Count() && !caughtUp {
				return fmt.Errorf("%w: audio ffmpeg stopped after segment %d of %d: %s", errEndedEarly, next-1, layout.Count(), stderr.String())
			}
			return nil
		}
		select {
		case err := <-exited:
			ffmpegDone, ffmpegErr = true, err
			if err == nil {
				job.uploads.noteFFmpegDone()
			}
			exited = nil
		case err := <-coalesceDone:
			coalesceDoneFlag, coalesceErr = true, err
			coalesceDone = nil
		case <-poll.C:
			caughtUp, err := upload(false)
			if errors.Is(err, errWaiting) {
				if !waiting {
					log.Warn("a finished audio segment is kept until it can be recorded", "error", err)
				}
				waiting, caughtUp, err = true, false, nil
			} else {
				waiting = false
			}
			if err != nil {
				var refused *uploadError
				if !errors.As(err, &refused) && (ctx.Err() != nil || errors.Is(err, errInterrupted)) {
					stop("upload interrupted", "error", err)
					return err
				}
				stopErr := err
				if refused != nil {
					stopErr = refused.err
				}
				stop("upload failed", "error", stopErr)
				return err
			}
			if caughtUp {
				stop("caught up with stored audio segments")
				return nil
			}
			if !gate() {
				w.cancelUnwanted(ctx, job)
				stop("its viewers have left it behind")
				return nil
			}
		case <-job.lease.Beats:
			if paused {
				progressAt = time.Now()
			}
			if next != progressed {
				progressed, progressAt = next, time.Now()
			} else if since := time.Since(progressAt); since > orDefault(w.Stall, 30*time.Second) {
				stop("audio ffmpeg has stalled")
				return &stallFault{err: fmt.Errorf("audio ffmpeg made no segment in %s: %s", since.Round(time.Second), stderr.String())}
			}
		case <-ctx.Done():
			err := endedBy(ctx)
			stop(err.Error())
			return err
		}
	}
}
