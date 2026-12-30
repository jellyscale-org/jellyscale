// Package library reads what a film file holds: its tracks and chapters, the
// keyframes and image subtitle cue points playback needs, the subtitle files
// beside it, and the pictures of its chapters.
package library

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync/atomic"

	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// ReadFilm reads what the engine needs of one film in a store: what the probe
// finds, and, where they apply, the keyframe index a copy is cut on and where
// the packets of its image subtitle tracks lie. It reads all of it or fails: a
// part is stored as absent only when the file has none, and as over our limit
// only when it passes one. A failure of the store is returned as the store's,
// never as the file's.
func ReadFilm(ctx context.Context, films store.Store, object store.Object, log *slog.Logger) (Probe, error) {
	return Open(films, object).Read(ctx, log)
}

// Read is ReadFilm within the attempt, which reads nothing twice that its
// fingerprint read.
func (film *Film) Read(ctx context.Context, log *slog.Logger) (Probe, error) {
	var probe Probe
	err := film.withInput(ctx, func(input string, _ *servedStore, reading *readingInput) (err error) {
		probe, err = film.read(ctx, input, reading, log)
		return err
	})
	if err != nil {
		return Probe{}, err
	}
	return probe, nil
}

// withInput gives use the loopback input of the file, which counts and bounds
// what the tools are given of it, and says how the use of it ended.
func (film *Film) withInput(ctx context.Context, use func(string, *servedStore, *readingInput) error) error {
	return film.withInputUpTo(ctx, maxToolBytes, use)
}

// withInputUpTo is withInput for a use that may be given as many bytes as limit
// of the film, as one that reads all of it is.
func (film *Film) withInputUpTo(ctx context.Context, limit int64, use func(string, *servedStore, *readingInput) error) error {
	served := &servedStore{Store: film.films, limit: limit}
	object := film.object
	failed := func(err error) {
		// Our own bound is no fault of the store's.
		if !errors.Is(err, errToolBytes) {
			film.failure.record(err)
		}
	}
	input, closeInput, err := store.InputAdmitting(ctx, served, object.Key, object.Size, object.ETag, failed, served.admit)
	if err != nil {
		return fmt.Errorf("open input: %w", err)
	}
	defer closeInput()
	err = use(input, served, &readingInput{served: &served.bytes})
	// A read the store gave up on comes before whatever it made fail, and
	// before a tool that succeeded without it.
	if failed := film.failure.first(); failed != nil {
		return fmt.Errorf("the film could not be read from the store: %w", failed)
	}
	if passed := served.passed(); passed != nil {
		return passed
	}
	return err
}

func (film *Film) read(ctx context.Context, input string, reading *readingInput, log *slog.Logger) (Probe, error) {
	description, chapters, err := film.ownMP4(ctx)
	if err != nil {
		return Probe{}, err
	}
	var hidden map[uint32]bool
	if description != nil {
		hidden = description.hidden
	}
	probe, parsed, err := probeInput(ctx, input, description != nil, hidden, reading)
	if err != nil {
		return Probe{}, err
	}
	if len(parsed.Streams) > maxTracks {
		return Probe{}, &Limit{What: "tracks"}
	}
	if err := readChaptersOf(&probe, parsed, chapters); err != nil {
		return Probe{}, err
	}
	if probe.wantsKeyframes() {
		if err := fillIndexWith(ctx, film.indexFile(ctx), input, &probe, log, reading); err != nil {
			return Probe{}, err
		}
	}
	if probe.Container == "mkv" {
		if err := film.matroskaLength(ctx, &probe); err != nil {
			return Probe{}, err
		}
		if err := fillImageCues(ctx, film.indexFile(ctx), &probe, log); err != nil {
			return Probe{}, err
		}
	}
	// Decided last: what is read above is read alike for Matroska and WebM, and
	// for MP4 and QuickTime.
	probe.Container, err = film.container(ctx, probe.Container, parsed)
	if err != nil {
		return Probe{}, err
	}
	// Only now is a WebM film told from the Matroska one that may carry the mark.
	probe.readOriginals(parsed)
	return probe, nil
}

// indexFile reads an index from what the attempt has read, within its bounds.
func (film *Film) indexFile(ctx context.Context) *indexFile {
	return &indexFile{ctx: ctx, store: film.films, key: film.object.Key, size: film.object.Size,
		version: film.object.ETag, bounded: &film.index}
}

// ownMP4 is jellyscale's own reading of an MP4: its description and chapters.
// Both are nil for any other file, and for an MP4 our parsing can't make out:
// ffprobe alone then says what it holds, its chapters included, or that it
// can't be read. Our parsing never fails a film; only a store's fault or a limit
// of ours ends the reading here.
func (film *Film) ownMP4(ctx context.Context) (*mp4Description, *mp4ChapterData, error) {
	description, _, err := film.mp4Description(ctx)
	var chapters *mp4ChapterData
	if err == nil && description != nil {
		chapters, err = film.mp4Chapters(ctx)
	}
	switch {
	case errors.Is(err, errInvalidMP4):
		return nil, nil, nil
	case err != nil:
		return nil, nil, err
	}
	return description, chapters, nil
}

// readChaptersOf puts the chapters in their stored form: jellyscale's own
// reading of an MP4, where there is one, else the probe's.
func readChaptersOf(probe *Probe, parsed ffprobeOutput, own *mp4ChapterData) error {
	if own == nil {
		chapters, cut, err := storedChaptersOf(parsed)
		probe.Chapters = chapters
		probe.noteLimit("a name", cut)
		return err
	}
	probe.Chapters = own.chapters
	probe.noteLimit("a name", own.nameCut)
	return nil
}

// Reading is the probe in the stored track form: the real picture, its audio
// and subtitle tracks, and attachments apart from them.
func (probe Probe) Reading() media.Reading {
	return media.Reading{
		Picture:     probe.Picture,
		Tracks:      slices.Clone(probe.Tracks),
		Attachments: slices.Clone(probe.Attachments),
		StartTicks:  probe.StartTicks,
	}
}

// fillIndex fills in what a copied stream is cut from. A file with no index,
// or one past our limit, gets an empty one and is re-encoded. Any other failure
// is returned: a part lost to a fault is never stored as absent.
func fillIndex(ctx context.Context, films store.Store, object store.Object, input string, probe *Probe, log *slog.Logger) error {
	file := &indexFile{ctx: ctx, store: films, key: object.Key, size: object.Size, version: object.ETag}
	return fillIndexWith(ctx, file, input, probe, log, &readingInput{})
}

func fillIndexWith(ctx context.Context, file *indexFile, input string, probe *Probe, log *slog.Logger, reading *readingInput) error {
	keyframes, end, err := readCutPoints(ctx, file, input, *probe, reading)
	switch {
	case errors.Is(err, ErrNoIndex):
		probe.Keyframes = []int64{}
		log.Info("the film has no keyframe index to copy from and is re-encoded", "key", file.key, "why", err)
	case pastLimit(err, keyframeLimit), pastDescriptionBounds(err):
		probe.Keyframes, probe.KeyframesOverLimit, probe.KeyframesLimit = []int64{}, true, limitName(err)
		probe.noteLimit(keyframeLimit, true)
	case err != nil:
		return fmt.Errorf("reading the keyframe index: %w", err)
	default:
		probe.Keyframes, probe.VideoEnd = keyframes, end
	}
	// A film that can't be cut still has the peak its index gave, whole.
	if err == nil || errors.Is(err, errLongTail) {
		probe.Peak = file.peak
		if file.noPeak != nil {
			log.Info("the film's peak bitrate is not measured", "key", file.key, "why", file.noPeak)
		}
	}
	return nil
}

// errLongTail is why a film whose keyframes were read is not cut on them: the
// last lies too far from the end.
var errLongTail = noIndex("the last keyframe is more than 12 seconds before the end")

// readCutPoints reads the keyframes a copy is cut on and where the video ends.
func readCutPoints(ctx context.Context, file *indexFile, input string, probe Probe, reading *readingInput) ([]int64, int64, error) {
	keyframes, err := file.keyframes(probe.Container, probe.PictureNumber, probe.PictureTrackID)
	if err != nil {
		return nil, 0, err
	}
	// Reading the video's end costs the film from the last keyframe on, twice.
	// A longer gap can't be cut into segments, so don't pay for it.
	last := keyframes[len(keyframes)-1]
	if probe.RunTimeTicks-last > playback.MaxCopySegment {
		return nil, 0, errLongTail
	}
	var frameRate float64
	if probe.Picture != nil {
		frameRate = probe.Picture.FrameRate
	}
	end, err := readVideoEnd(ctx, input, videoEndRead{lastKeyframe: last, videoNumber: probe.PictureNumber,
		frameRate: frameRate, ignoreChapters: true}, reading)
	if errors.Is(err, errNoLastPackets) {
		// A file copied only in part still lists keyframes it doesn't hold.
		return nil, 0, noIndex("the file holds no picture after the last keyframe its index names")
	}
	return keyframes, end, err
}

// fillImageCues reads where the packets of the image tracks of a Matroska film
// lie, for those of the tracks that are image tracks inside the film.
func fillImageCues(ctx context.Context, file *indexFile, probe *Probe, log *slog.Logger) error {
	probe.ImageCues = ImageCues{}
	if !slices.ContainsFunc(probe.Tracks, isFilmImageTrack) {
		return nil
	}
	found, err := readImageCues(file)
	switch {
	case errors.Is(err, ErrNoIndex):
		log.Info("the film's image tracks have no cue points that can be read", "key", file.key, "why", err)
	case pastLimit(err, imageCueLimit), pastDescriptionBounds(err):
		probe.ImageCuesOverLimit, probe.ImageCuesLimit = true, limitName(err)
		probe.noteLimit(imageCueLimit, true)
	case err != nil:
		return fmt.Errorf("reading the image tracks' cue points: %w", err)
	}
	for _, track := range probe.Tracks {
		if cue, ok := found[track.Index]; ok && isFilmImageTrack(track) {
			probe.ImageCues[track.Index] = cue
		}
	}
	return nil
}

// isFilmImageTrack says whether a track is a bitmap subtitle track inside the
// film, not a file beside it.
func isFilmImageTrack(track media.Track) bool {
	return track.Kind == "subtitle" && track.Image && track.Fingerprint == ""
}

// readFailure is the first read of a film that was given up on while a media
// tool ran: it, and not the file, is why the tool then failed.
type readFailure struct{ failed atomic.Pointer[error] }

func (failure *readFailure) record(err error) { failure.failed.CompareAndSwap(nil, &err) }

func (failure *readFailure) first() error {
	if failed := failure.failed.Load(); failed != nil {
		return *failed
	}
	return nil
}

// storeFault says whether an error is a store's fault, and not the file's.
func storeFault(err error) bool {
	return errors.Is(err, store.ErrRefused) || errors.Is(err, store.ErrTimeout) ||
		errors.Is(err, store.ErrInterrupted) || errors.Is(err, store.ErrChanged) ||
		errors.Is(err, store.ErrFailed) || errors.Is(err, store.ErrUnreachable)
}

// The most the tools of one attempt may ask of a film, and be given.
const (
	maxToolRequests = 64
	maxToolBytes    = 2 << 30
)

var errToolBytes = errors.New("the tools were given all of the film an attempt allows")

// servedStore counts what a media tool is given of a film, and bounds it. A
// tool reads through a socket, which the kernel doesn't count as its reading,
// so without this a slow store would look like a tool that stopped.
type servedStore struct {
	store.Store
	bytes, requests atomic.Int64
	limit           int64 // The most bytes the tools may be given.
}

func (served *servedStore) admit() bool { return served.requests.Add(1) <= maxToolRequests }

// passed is the bound of ours the tools ran into, if any. It decides how the
// reading ends, however a tool took it.
func (served *servedStore) passed() error {
	switch {
	case served.requests.Load() > maxToolRequests:
		return &Limit{What: "requests"}
	case served.bytes.Load() > served.limit:
		return &Limit{What: "bytes"}
	}
	return nil
}

func (served *servedStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	body, object, err := served.Store.Open(ctx, key, from, version)
	if err != nil {
		return nil, object, err
	}
	return servedBody{body, &served.bytes, served.limit}, object, nil
}

type servedBody struct {
	io.ReadCloser
	count *atomic.Int64
	limit int64
}

func (body servedBody) Read(into []byte) (int, error) {
	if body.count.Load() > body.limit {
		return 0, errToolBytes
	}
	read, err := body.ReadCloser.Read(into)
	body.count.Add(int64(read))
	return read, err
}
