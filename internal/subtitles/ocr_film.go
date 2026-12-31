package subtitles

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"

	"jellyscale/internal/library"
	"jellyscale/internal/mediatool"
	"jellyscale/internal/store"
)

// The ways a derivation reads the film, as its log and its counters name them.
const (
	PathRanged   = "ranged"   // The cue points of the track, which lead to its packets.
	PathFallback = "fallback" // The whole film, once, through ffmpeg.
	PathNone     = "none"     // The run ended before the film was read.
)

// feedSet gives the decoder one display set of the track: when it takes effect
// on the clock the player counts from, in milliseconds, and its segments as a
// Matroska block holds them.
type feedSet func(ptsMs int64, set []byte) error

func (d *derivation) object() store.Object {
	return store.Object{Key: d.src.Key, Size: d.src.Size, ETag: d.src.ETag}
}

// readFilm gives feed every display set of the track, in order, by the path the
// film allows: ranged reads where it has cue points that lead to the track, and
// otherwise one read of the whole film.
func (d *derivation) readFilm(ctx context.Context, feed feedSet) error {
	track, cause, err := d.rangedTrack(ctx)
	if err != nil {
		return err
	}
	if cause != "" {
		d.stats.Path, d.stats.Cause = PathFallback, cause
		return d.fallback(ctx, feed)
	}
	d.stats.Path = PathRanged
	return d.walk(ctx, track, feed)
}

// rangedTrack is the track with the cue points that lead to its packets, or, for
// a film that has none, why not (see library.NoCuePointsCause), which only the
// log needs. Matroska reading that has no cue points for the track, or has not
// kept where in its clusters they lead, is checked against the film's head and
// Cues, which is a short read: a film is not taken to have no cue points on the
// word of an old reading.
func (d *derivation) rangedTrack(ctx context.Context) (track library.ImageTrack, cause string, err error) {
	if d.src.Container != "mkv" {
		return track, "not-matroska", nil
	}
	track, usable, err := library.EnsureImageTrackMetadata(ctx, d.films, d.object(), d.index, d.cues[d.index])
	switch {
	case usable:
		return track, "", nil
	case err != nil && !errors.Is(err, library.ErrNoIndex):
		return track, "", err
	}
	// Cues that can't be read are a cause too (dangling-seekhead), not a failure.
	cause, err = library.NoCuePointsCause(ctx, d.films, d.object(), d.index)
	return library.ImageTrack{}, cmp.Or(cause, "unusable"), err
}

// walk reads the packets of the track by its cue points. A film whose cue points
// do not lead to its packets is damaged: the whole film would not say otherwise.
func (d *derivation) walk(ctx context.Context, track library.ImageTrack, feed feedSet) error {
	walked, err := track.WalkImagePackets(ctx, d.films, d.object(), func(packet library.ImagePacket) error {
		// A film's clock need not start at zero, and a viewer's does.
		return feed(packet.PtsMs-d.src.StartMs, packet.Data)
	})
	d.stats.FilmBytes, d.stats.FilmReads, d.stats.CuePoints = walked.Bytes, walked.Reads, walked.Points
	return damage(err)
}

// damage is a film that does not hold the track its index describes, as a file
// nobody can read it from, which reading it again does not change.
func damage(err error) error {
	if errors.Is(err, library.ErrDamagedTrack) {
		return fmt.Errorf("%w: %w", ErrBadFile, err)
	}
	return err
}

// fallback has ffmpeg copy the track out of the film into a .sup file of the job's
// own, as it does for the tracks a viewer draws itself (FillSup), and reads that:
// ffmpeg writes its times from the start of the film. Nothing is kept of the file
// but the text read from it.
func (d *derivation) fallback(ctx context.Context, feed feedSet) error {
	if d.src.Container == "mkv" {
		// ffmpeg reads a film cut short as far as it goes, and says nothing of the rest.
		if err := library.CheckSegment(ctx, d.films, d.object()); err != nil {
			return damage(err)
		}
	}
	if d.assets != nil {
		used, err := d.tryStoredImage(ctx, feed)
		if err != nil {
			return err
		}
		if used {
			d.stats.StoredImage = true
			return nil
		}
	}
	watched := &watchedStore{Store: d.films}
	input, closeInput, err := watched.input(ctx, d.src)
	if err != nil {
		return err
	}
	defer closeInput()
	dir, err := os.MkdirTemp("", "ocr-sup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "track.sup")
	args := append([]string{"-nostdin", "-v", "error"}, mediatool.Confined(input, mediatool.FilmFormats)...)
	args = append(args, "-i", input, "-map", "0:"+strconv.Itoa(d.index), "-c:s", "copy", "-f", "sup", file)
	err = runFFmpeg(ctx, args)
	d.stats.FilmBytes, d.stats.FilmReads = watched.read.Load(), int(watched.opened.Load())
	if err != nil && watched.failed.Load() {
		// As in extractInside: only a film ffmpeg can't parse is the film's doing.
		return watched.readError(err)
	}
	if err != nil {
		return err
	}
	body, err := os.Open(file)
	if err != nil {
		return err
	}
	defer body.Close()
	return readSup(body, feed)
}

// tryStoredImage feeds display sets from the already-stored single-track
// ImageKey Matroska asset (written by FillImages with -copyts) so OCR fallback
// avoids re-reading the whole film. It streams and validates the bounded
// (<= 64 MiB) single-track asset completely via ReadStoredImagePackets before
// feeding any packet to the strict PGS decoder, and falls back cleanly to
// ffmpeg whenever the asset is absent, oversized, or unreadable.
func (d *derivation) tryStoredImage(ctx context.Context, feed feedSet) (bool, error) {
	storedKey := ImageKey(d.src, d.index)
	storedObj, err := d.assets.Stat(ctx, storedKey)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		return false, nil
	}
	_, packets, err := library.ReadStoredImagePackets(ctx, d.assets, storedKey, storedObj.Size)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return false, err
		}
		return false, nil
	}
	for i := range packets {
		pts := packets[i].PtsMs - d.src.StartMs
		data := packets[i].Data
		packets[i].Data = nil
		if err := feed(pts, data); err != nil {
			return true, err
		}
	}
	return true, nil
}
