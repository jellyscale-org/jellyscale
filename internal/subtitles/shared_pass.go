package subtitles

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	"jellyscale/internal/store"
)

// PeakTarget configures an optional Matroska exact peak scan that piggybacks
// on the single sequential film read of FillShared.
type PeakTarget struct {
	Run func(ctx context.Context, r io.Reader, perSecond int64, progress func() int64) (media.Peak, error)
}

// SharedOptions configures FillShared. Zero values use production defaults.
type SharedOptions struct {
	WantText   bool
	WantImages bool
	// ImageAssets, when non-nil, is used for writing image subtitle assets
	// instead of the assets argument so each job checks its own lease.
	ImageAssets store.Store
	Timeout     time.Duration
	Stall       time.Duration
	Peak        *PeakTarget
	Log         *slog.Logger
}

// SharedResult holds the independent outcome of each operation that shared the
// single film read. One operation failing never discards another's output.
type SharedResult struct {
	TextErr   error
	ImageLeft []int
	ImageErr  error
	PeakRan   bool
	Peak      media.Peak
	PeakErr   error
}

// FillShared extracts text subtitles, image subtitle .mkv tracks, and/or runs
// an optional Matroska peak scan in a single pass over src's file wherever the
// requested operations are compatible. Memory stays strictly bounded via
// streaming OS pipes and a fixed-size peak queue (never buffering whole media
// files).
//
// Failure isolation:
//   - A corrupt or missing text track drops only that track and leaves other
//     text tracks, image tracks, and any succeeded peak scan intact.
//   - A corrupt or missing image track drops only that track and leaves text
//     tracks, other image tracks, and any succeeded peak scan intact.
//   - An unattributable ErrBadFile in a combined text+images pass isolates both
//     kinds by running FillTextStalling and FillImages independently.
//   - A stalled or failing peak scan is dropped cleanly and never blocks,
//     cancels, or fails subtitle extraction.
//   - A store fault spoils the reads without marking any track unreadable or
//     concluding the peak scan.
func FillShared(ctx context.Context, src media.Source, films, assets store.Store, opts SharedOptions) SharedResult {
	if opts.Timeout == 0 {
		opts.Timeout = DefaultTimeout
	}
	if opts.Stall == 0 {
		opts.Stall = DefaultStall
	}
	imageAssets := opts.ImageAssets
	if imageAssets == nil {
		imageAssets = assets
	}
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	log = log.With("item", src.ID, "source", src.Key)

	var textIndexes, imageIndexes []int
	if opts.WantText {
		textIndexes = TextTracks(src)
	}
	if opts.WantImages {
		imageIndexes = ImageTracks(src)
	}

	usePeak := opts.Peak != nil && opts.Peak.Run != nil && src.Container == "mkv"
	if len(textIndexes) == 0 && len(imageIndexes) == 0 {
		return SharedResult{}
	}
	// By the film's index first. A peak count is then not run here: it reads the
	// film itself, once, and the subtitles don't wait for it.
	if done, err := fillByIndex(ctx, src, films, assets, imageAssets, textIndexes, imageIndexes, opts.Timeout, opts.Stall, log); done {
		var res SharedResult
		if opts.WantText {
			res.TextErr = err
		}
		if opts.WantImages {
			res.ImageErr = err
		}
		return res
	}
	// Single-kind without peak scan delegates straight to the existing paths.
	if !usePeak && (len(textIndexes) == 0 || len(imageIndexes) == 0) {
		var res SharedResult
		if opts.WantText {
			res.TextErr = fillTextWhole(ctx, src, films, assets, opts.Timeout, opts.Stall, log)
		}
		if opts.WantImages {
			res.ImageLeft, res.ImageErr = fillImagesWhole(ctx, src, films, imageAssets, opts.Timeout, log)
		}
		return res
	}

	log.Info("shared extraction pass started", "size", src.Size, "text", textIndexes, "images", imageIndexes, "peak", usePeak)
	began := time.Now()
	dir, err := os.MkdirTemp("", "subtitles-shared-")
	if err != nil {
		return sharedErrorResult(opts.WantText, opts.WantImages, err)
	}
	defer os.RemoveAll(dir)

	var res SharedResult
	var refusedText []int
	var peakTried bool

	runOnce := func(txts, imgs []int, peak *PeakTarget) (runErr error, timedOut bool) {
		if len(txts) == 0 && len(imgs) == 0 {
			return nil, false
		}
		if peak != nil && !peakTried {
			peakTried = true
			var peakRan bool
			var peakVal media.Peak
			var peakErr error
			runErr, timedOut, peakRan, peakVal, peakErr = extractSharedPipe(ctx, films, src, txts, imgs, dir, opts.Timeout, opts.Stall, peak)
			if peakRan {
				res.PeakRan = true
				res.Peak = peakVal
				res.PeakErr = peakErr
			}
			return runErr, timedOut
		}
		return extractSharedLoopback(ctx, films, src, txts, imgs, dir, opts.Timeout, opts.Stall)
	}

	var initialPeak *PeakTarget
	if usePeak {
		initialPeak = opts.Peak
	}
	err, timedOut := runOnce(textIndexes, imageIndexes, initialPeak)
	decoders := false
	unattributed := false
	for errors.Is(err, ErrBadFile) {
		allIndexes := append(slices.Clone(textIndexes), imageIndexes...)
		failed := inPass(streamsIn(err, noStream), allIndexes)
		if len(failed) == 0 && !decoders {
			failed, decoders = inPass(streamsIn(err, failedStream), allIndexes), true
			for _, idx := range failed {
				if slices.Contains(textIndexes, idx) {
					refusedText = append(refusedText, idx)
				}
			}
		}
		if len(failed) == 0 {
			unattributed = true
			break
		}
		for _, idx := range failed {
			if slices.Contains(imageIndexes, idx) {
				res.ImageLeft = append(res.ImageLeft, idx)
			}
		}
		log.Warn("tracks that can't be extracted in shared pass are left out", "tracks", failed, "error", err)
		textIndexes = slices.DeleteFunc(textIndexes, func(i int) bool { return slices.Contains(failed, i) })
		imageIndexes = slices.DeleteFunc(imageIndexes, func(i int) bool { return slices.Contains(failed, i) })
		// Do not re-run the peak tee on retry; if the first pipe pass already
		// produced a valid exact peak, it is preserved in res.
		err, timedOut = runOnce(textIndexes, imageIndexes, nil)
	}
	log.Info("shared extraction pass ended", "duration", time.Since(began), "error", err, "peak_ran", res.PeakRan, "peak_err", res.PeakErr)

	// Image tracks use -c:s copy (no decoder), so muxer/codec-header failures
	// emit no sist#0:N/ line. When a combined pass fails with an unattributable
	// ErrBadFile, isolate text and images independently so neither poisons the
	// other permanently.
	if unattributed && opts.WantText && opts.WantImages && len(textIndexes) > 0 && len(imageIndexes) > 0 {
		log.Warn("unattributable failure in shared pass; isolating text and image extraction", "error", err)
		res.TextErr = fillTextWhole(ctx, src, films, assets, opts.Timeout, opts.Stall, log)
		var left []int
		left, res.ImageErr = fillImagesWhole(ctx, src, films, imageAssets, opts.Timeout, log)
		res.ImageLeft = append(res.ImageLeft, left...)
		return res
	}

	// On a stall/timeout limit, isolate remaining text tracks independently
	// without poisoning image tracks as permanently too slow (unless the whole
	// pass hit the extraction deadline).
	if errors.Is(err, errLimit) {
		if timedOut {
			if opts.WantText {
				res.TextErr = withRefused(err, refusedText)
			}
			if opts.WantImages {
				res.ImageErr = fmt.Errorf("%w (%s): %v", ErrTooSlow, opts.Timeout, err)
			}
			return res
		}
		if opts.WantText && len(textIndexes) > 0 {
			res.TextErr = withRefused(fillEach(ctx, src, films, assets, textIndexes, opts.Timeout, opts.Stall, log), refusedText)
		} else if opts.WantText {
			res.TextErr = withRefused(err, refusedText)
		}
		if opts.WantImages && len(imageIndexes) > 0 {
			res.ImageErr = err
		}
		return res
	}
	if err != nil {
		if opts.WantText {
			res.TextErr = withRefused(err, refusedText)
		}
		if opts.WantImages {
			res.ImageErr = err
		}
		return res
	}

	// Store text and image outputs independently so a write error on one kind
	// never drops or corrupts the other.
	putCtx, cancel := context.WithTimeout(ctx, opts.Timeout)
	defer cancel()
	if opts.WantText {
		res.TextErr = withRefused(storeText(putCtx, assets, src, dir, textIndexes), refusedText)
	}
	if opts.WantImages {
		if putErr := storeImages(putCtx, imageAssets, src, dir, imageIndexes); putErr != nil {
			res.ImageErr = putErr
		}
	}
	return res
}

// storeText puts the text tracks a run wrote in dir in the asset store.
func storeText(ctx context.Context, assets store.Store, src media.Source, dir string, indexes []int) error {
	for _, index := range indexes {
		track, err := readExtractedTrack(dir, index)
		if err != nil {
			return err
		}
		if err := putText(ctx, assets, src, index, track); err != nil {
			return err
		}
	}
	return nil
}

// storeImages puts the image tracks a run wrote in dir in the asset store.
func storeImages(ctx context.Context, assets store.Store, src media.Source, dir string, indexes []int) error {
	for _, index := range indexes {
		if err := putFile(ctx, assets, ImageKey(src, index), filepath.Join(dir, strconv.Itoa(index)+".mkv")); err != nil {
			return err
		}
	}
	return nil
}

func sharedErrorResult(wantText, wantImages bool, err error) SharedResult {
	var res SharedResult
	if wantText {
		res.TextErr = err
	}
	if wantImages {
		res.ImageErr = err
	}
	return res
}

// subtitleStartOffset returns the per-output -output_ts_offset argument that
// cancels global -copyts for text subtitle outputs so extracted VTT/SRT/ASS cues
// match non-copyts extraction byte for byte.
func subtitleStartOffset(src media.Source) string {
	if src.StartTicks != nil && *src.StartTicks != 0 {
		return strconv.FormatFloat(float64(-*src.StartTicks)/ticksPerSecond, 'f', -1, 64)
	}
	if src.StartMs != 0 {
		return strconv.FormatFloat(float64(-src.StartMs)/1000, 'f', -1, 64)
	}
	return ""
}

// filmTimes keeps the input's own times and takes the film's start off the text
// outputs, which a run with image tracks does, and one over a copy of a film.
func sharedFFmpegArgs(input string, textIndexes, imageIndexes []int, src media.Source, dir string, isPipe, filmTimes bool) []string {
	args := []string{"-nostdin", "-v", "error", "-y"}
	filmTimes = filmTimes || len(imageIndexes) > 0
	if filmTimes {
		args = append(args, "-copyts")
	}
	if isPipe {
		args = append(args, "-protocol_whitelist", "pipe", "-format_whitelist", "matroska", "-f", "matroska", "-i", "pipe:0")
	} else {
		args = append(args, mediatool.Confined(input, mediatool.FilmFormats)...)
		args = append(args, "-i", input)
	}
	offset := ""
	if filmTimes {
		offset = subtitleStartOffset(src)
	}
	for _, index := range textIndexes {
		for _, ext := range []string{"vtt", "srt", "ass"} {
			args = append(args, "-map", "0:"+strconv.Itoa(index))
			if offset != "" {
				args = append(args, "-output_ts_offset", offset)
			}
			args = append(args, filepath.Join(dir, fmt.Sprintf("%d-track.%s", index, ext)))
		}
	}
	for _, index := range imageIndexes {
		args = append(args, "-map", "0:"+strconv.Itoa(index), "-c:s", "copy", "-f", "matroska", filepath.Join(dir, strconv.Itoa(index)+".mkv"))
	}
	return args
}

func readExtractedTrack(dir string, index int) (Track, error) {
	var track Track
	for ext, text := range map[string]*string{"vtt": &track.VTT, "srt": &track.SRT, "ass": &track.ASS} {
		data, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%d-track.%s", index, ext)))
		if err != nil {
			return Track{}, err
		}
		*text = string(data)
	}
	return track, nil
}

func extractSharedLoopback(ctx context.Context, films store.Store, src media.Source, textIndexes, imageIndexes []int, dir string, timeout, stall time.Duration) (err error, timedOut bool) {
	runCtx, cancel := mediatool.WithTimeout(ctx, timeout)
	defer cancel()
	watched := &watchedStore{Store: films}
	input, closeInput, err := watched.input(runCtx, src)
	if err != nil {
		return err, false
	}
	defer closeInput()
	args := sharedFFmpegArgs(input, textIndexes, imageIndexes, src, dir, false, false)
	err = runFFmpegStalling(runCtx, args, stall, watched.progress)
	return classifySharedErr(runCtx, err, watched, timeout, stall)
}

func classifySharedErr(runCtx context.Context, err error, watched *watchedStore, timeout, stall time.Duration) (outErr error, timedOut bool) {
	switch {
	case watched.spoiled(runCtx):
		return watched.readError(err), false
	case err == nil:
		return nil, false
	case errors.Is(err, mediatool.ErrStalled) && watched.stalledReading.Load() > 0:
		return fmt.Errorf("the film could not be read from the store, which stopped answering: %v", err), false
	case errors.Is(err, mediatool.ErrStalled):
		return fmt.Errorf("ffmpeg made no progress for %s: %w", stall, errLimit), false
	case errors.Is(context.Cause(runCtx), context.DeadlineExceeded):
		return fmt.Errorf("reading the file took longer than %s: %w", timeout, errLimit), true
	default:
		return err, false
	}
}

const (
	pipeChunkSize   = 64 << 10
	peakQueueChunks = 16 // 1 MiB bounded async buffer isolating ffmpeg from peak lag.
	peakDropWait    = 250 * time.Millisecond
)

// extractSharedPipe performs a single sequential store.Open of a Matroska film
// and fans bytes out to ffmpeg (over a real OS pipe so cmd.Wait never blocks on
// an io.Copy goroutine) and to the peak scan consumer (over a bounded 1 MiB
// async queue so a stalled peak consumer is dropped cleanly without stalling or
// failing subtitle extraction).
func extractSharedPipe(ctx context.Context, films store.Store, src media.Source, textIndexes, imageIndexes []int, dir string, timeout, stall time.Duration, peak *PeakTarget) (ffErr error, timedOut, peakRan bool, peakVal media.Peak, peakErr error) {
	runCtx, cancel := mediatool.WithTimeout(ctx, timeout)
	defer cancel()
	watched := &watchedStore{Store: films}
	body, _, err := watched.Open(runCtx, src.Key, 0, src.ETag)
	if err != nil {
		return err, false, false, media.Peak{}, nil
	}
	defer body.Close()

	// Read up to 64 KiB upfront to discover Matroska TimestampScale from the
	// stream itself without issuing a second store read.
	first := make([]byte, pipeChunkSize)
	firstN, firstErr := readChunk(body, first)
	if firstN == 0 && firstErr != nil && !errors.Is(firstErr, io.EOF) {
		watched.cause.CompareAndSwap(nil, &firstErr)
		watched.failed.Store(true)
		err, timedOut := classifySharedErr(runCtx, firstErr, watched, timeout, stall)
		return err, timedOut, false, media.Peak{}, nil
	}
	perSecond, infoFound := library.MatroskaPerSecondFromHeader(first[:firstN])

	ffR, ffW, err := os.Pipe()
	if err != nil {
		return err, false, false, media.Peak{}, nil
	}
	pkR, pkW := io.Pipe()

	peakCtx, cancelPeak := context.WithCancel(runCtx)
	defer cancelPeak()

	peakCh := make(chan []byte, peakQueueChunks)
	peakStop := make(chan struct{})
	var peakDropped atomic.Bool
	var peakWriterWG sync.WaitGroup
	peakWriterWG.Go(func() {
		defer close(peakStop)
		defer pkW.Close()
		for {
			select {
			case <-peakCtx.Done():
				return
			case data, ok := <-peakCh:
				if !ok {
					return
				}
				if _, wErr := pkW.Write(data); wErr != nil {
					return
				}
			}
		}
	})

	var peakWG sync.WaitGroup
	peakWG.Go(func() {
		defer pkR.Close()
		peakVal, peakErr = peak.Run(peakCtx, pkR, perSecond, watched.progress)
	})

	var ffWG sync.WaitGroup
	var ffRunErr error
	var totalRead atomic.Int64
	args := sharedFFmpegArgs("pipe:0", textIndexes, imageIndexes, src, dir, true, false)
	ffWG.Go(func() {
		defer ffR.Close()
		res, runErr := mediatool.Run(runCtx, "ffmpeg", args, mediatool.Options{
			Stdin:      ffR,
			WaitDelay:  time.Second,
			Output:     mediatool.AnyOutputIsFailure,
			Stall:      stall,
			Progress:   watched.progress,
			Background: true,
		})
		if runErr == nil {
			return
		}
		if totalRead.Load() < src.Size {
			cancelPeak()
		}
		if errors.Is(runErr, mediatool.ErrStalled) {
			ffRunErr = fmt.Errorf("ffmpeg: %w", runErr)
			return
		}
		cause, text := errors.Unwrap(runErr), strings.TrimSpace(string(res.Combined))
		if !mediatool.FileFailure(runErr) {
			ffRunErr = fmt.Errorf("ffmpeg: %v: %s", cause, text)
			return
		}
		ffRunErr = fmt.Errorf("%w: ffmpeg: %v: %s", ErrBadFile, cause, text)
	})

	// Single sequential pump from store to ffmpeg's OS pipe and the peak
	// consumer's bounded queue. A stalled or closed peak consumer is dropped
	// cleanly without blocking or failing ffmpeg.
	ffActive := true
	pkActive := true
	peakClosed := false
	dropTimer := time.NewTimer(peakDropWait)
	dropTimer.Stop()
	defer dropTimer.Stop()

	writeChunk := func(chunk []byte) {
		if len(chunk) == 0 {
			return
		}
		if ffActive {
			if _, wErr := ffW.Write(chunk); wErr != nil {
				ffActive = false
				_ = ffW.Close()
			}
		}
		if pkActive {
			cp := make([]byte, len(chunk))
			copy(cp, chunk)
			select {
			case peakCh <- cp:
			default:
				if !dropTimer.Stop() {
					select {
					case <-dropTimer.C:
					default:
					}
				}
				dropTimer.Reset(peakDropWait)
				select {
				case peakCh <- cp:
				case <-peakStop:
					pkActive = false
				case <-dropTimer.C:
					peakDropped.Store(true)
					pkActive = false
					cancelPeak()
				}
			}
		}
		// If ffmpeg stopped early before EOF (for example, rejecting a bad
		// track), stop streaming to avoid wasting a full-file read on a retry.
		if !ffActive && totalRead.Load() < src.Size {
			cancelPeak()
		}
	}

	totalRead.Add(int64(firstN))
	writeChunk(first[:firstN])
	if !errors.Is(firstErr, io.EOF) {
		if firstErr != nil {
			watched.cause.CompareAndSwap(nil, &firstErr)
			watched.failed.Store(true)
			_ = ffW.Close()
			ffActive = false
			pkActive = false
			cancelPeak()
		} else {
			buf := make([]byte, pipeChunkSize)
			for ffActive || pkActive {
				if !ffActive && totalRead.Load() < src.Size {
					break
				}
				n, rErr := body.Read(buf)
				if n > 0 {
					totalRead.Add(int64(n))
					writeChunk(buf[:n])
				}
				if errors.Is(rErr, io.EOF) {
					break
				}
				if rErr != nil {
					watched.cause.CompareAndSwap(nil, &rErr)
					watched.failed.Store(true)
					_ = ffW.Close()
					ffActive = false
					pkActive = false
					cancelPeak()
					break
				}
			}
		}
	}
	if ffActive {
		_ = ffW.Close()
	}
	if pkActive && !peakClosed {
		close(peakCh)
		peakClosed = true
	}

	ffWG.Wait()
	if ffRunErr != nil && totalRead.Load() < src.Size {
		cancelPeak()
	}
	peakWG.Wait()
	peakWriterWG.Wait()

	ffErr, timedOut = classifySharedErr(runCtx, ffRunErr, watched, timeout, stall)
	if watched.failed.Load() && peakErr != nil {
		if firstCause := watched.cause.Load(); firstCause != nil {
			peakErr = *firstCause
		}
	}
	// Never burn a peak-scan attempt on cancellation, stall drop, or missing
	// Info header clock mismatch: return peakRan=false so the lease is given
	// back for standalone ScanPeak.
	switch {
	case peakDropped.Load():
		peakRan = false
	case peakErr != nil && runCtx.Err() != nil:
		peakRan = false
	case !infoFound && errors.Is(peakErr, library.ErrNoPeak):
		peakRan = false
	case watched.failed.Load():
		peakRan = true
	case peakErr == nil && peakVal.Measured():
		peakRan = true
	case errors.Is(peakErr, library.ErrNoPeak):
		peakRan = true
	case totalRead.Load() >= src.Size && !errors.Is(peakErr, context.Canceled):
		peakRan = true
	default:
		peakRan = false
	}
	return ffErr, timedOut, peakRan, peakVal, peakErr
}

func readChunk(r io.Reader, buf []byte) (int, error) {
	total := 0
	for total < len(buf) {
		n, err := r.Read(buf[total:])
		total += n
		if err != nil {
			return total, err
		}
	}
	return total, nil
}
