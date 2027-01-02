package library

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"log/slog"
	"os/exec"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/media"
	"jellyscale/internal/mediatool"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/store"
)

// A chapter picture is one frame from early in a chapter, kept in the made
// location under chapters/{source}/. One job per source (a subtitle_jobs row
// of kind chapters, claimed by workers as background work) both makes the
// pictures and deletes the ones that are not wanted; reading a collection only
// queues it.

const (
	// chapterWidth is the widest picture kept. Nothing resizes a picture as it
	// is served, so it is made once, wide enough for a TV's chapter row.
	chapterWidth = 640
	// chapterAttempts is how many times making may start for one file version.
	// The count is in chapter_images, not on the job row, which the daily sweep
	// of subtitle_jobs deletes.
	chapterAttempts = 3
)

// ChapterPriority is a chapter job's place in the background queue: after the
// subtitles of the next episode and of new files, before those of the existing
// library.
const ChapterPriority int16 = 15

// ErrMadeWay is the cause a chapter job's context is cancelled with when it is
// stopped for work that goes first; it is queued again.
var ErrMadeWay = errors.New("stopped to make way")

// ChapterSettings says which films are to have chapter pictures.
type ChapterSettings struct {
	// Locations are the film locations whose films are to have them.
	Locations []string
	// MadeBudget is how many bytes the made store may hold and still take more of them; 0 is no limit.
	MadeBudget int64
	Away       []string // Locations that do not answer now: nothing new is made from them.
}

// chapterFrameTimeout bounds the read of one frame, which seeks into the file
// (a few requests to the store when it is on S3). A var for the tests.
var chapterFrameTimeout = 2 * time.Minute

// chapterFrameBytes is about what a frame of a 4K film reads at the 95th
// percentile, as measured. Reads held to a limit are allowed the time for it on
// top, twice over, or a low limit would write off chapters as too slow.
const chapterFrameBytes = 128 << 20

// readableTimeout bounds the check that the file can still be read, made after
// a frame fails. A var for the tests.
var readableTimeout = 30 * time.Second

// tracksKnownSQL says that the checked source m has a reading that says what the
// file holds. Of any other, nothing made is judged or removed.
const tracksKnownSQL = `m.reading_state IN ('read', 'unsupported')`

// picturableSQL says that the source m has chapters and a video stream to take
// frames from. With pictures wanted, such a source is to have them. Both the
// queueing and the job read it, so they agree.
const picturableSQL = `(jsonb_array_length(m.chapters) > 0 AND jsonb_typeof(m.tracks->'picture') = 'object')`

// madeFullSQL says that the made store holds all it may, given that many bytes
// as the parameter it is formatted with. Pictures the sweep removed for room
// count as held until there is room for them again, or they would be made only
// to be removed.
const madeFullSQL = `($%[1]d::bigint > 0 AND (SELECT COALESCE(sum(store_bytes), 0) FROM sweeps WHERE name IN ('segments', 'removed_pictures')) >= $%[1]d)`

// ChapterDir is where a file version's chapter pictures are in the asset
// store: the ETag is in it, so a changed file gets new pictures and the old
// ones are never served.
func ChapterDir(sourceID, etag string) string {
	sum := md5.Sum([]byte(etag))
	return "chapters/" + sourceID + "/" + hex.EncodeToString(sum[:])
}

// ChapterKey names the picture of chapter n (from 0) in dir. The digest of its
// bytes is in the name, so a changed picture has a changed public address.
func ChapterKey(dir string, n int, picture []byte) string {
	return fmt.Sprintf("%s/%d.%x.jpg", dir, n, sha256.Sum256(picture))
}

// ChapterDigest is the digest in a chapter picture's key, "" for a key without one.
func ChapterDigest(key string) string {
	_, digest, _ := strings.Cut(strings.TrimSuffix(path.Base(key), ".jpg"), ".")
	return digest
}

// EnqueueChapterImages queues the job of each source that has work. A source has
// work when its pictures are wanted and it has no row, a row of another file
// version, or a row that is not done (the job itself gives up once the attempts
// are used); when they are not wanted but it has a row; or when its row has no
// source any more (it was removed). A source whose row is done for its file
// costs nothing, and one that waits to be checked or read keeps what it has
// while pictures are wanted. Nothing is made from a location that is away, or
// from a copy that is left alone because its store did not give it; what there
// is stays. While the made store is full, a source is queued only to remove
// what it has of another file version. A job that is queued or running is left
// alone, and one that failed waits an hour: what failed it, such as ffmpeg being
// killed, would otherwise use up the file's attempts at once.
func EnqueueChapterImages(ctx context.Context, pool *pgxpool.Pool, settings ChapterSettings) error {
	const wanted = `COALESCE(m.location = ANY($1::text[]), false)`
	// Not a part of wanted: pictures that are not wanted are removed.
	const readable = `(m.retry_at IS NULL OR m.retry_at <= clock_timestamp()) AND NOT COALESCE(m.location = ANY($4::text[]), false)`
	_, err := pool.Exec(ctx, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location)
		SELECT 'chapters/' || id, 'chapters', id, id, 0, $2, location FROM (
			SELECT m.id::text AS id, COALESCE(m.location, '') AS location
			FROM checked_sources m LEFT JOIN chapter_images c ON c.source_id = m.id
			WHERE (NOT `+wanted+` OR `+tracksKnownSQL+`) AND CASE WHEN `+wanted+` AND `+picturableSQL+`
				THEN CASE WHEN `+fmt.Sprintf(madeFullSQL, 3)+` THEN c.etag <> m.object_etag
					ELSE `+readable+` AND (c.source_id IS NULL OR c.etag <> m.object_etag OR c.state <> 'done') END
				ELSE c.source_id IS NOT NULL END
			UNION ALL
			SELECT c.source_id::text, '' FROM chapter_images c LEFT JOIN media_sources m ON m.id = c.source_id
			WHERE m.id IS NULL
		) due
		ON CONFLICT (key) DO UPDATE SET state = 'queued', worker = NULL, error = NULL, permanent = false,
			ended_at = NULL, lease_expires_at = NULL, created_at = now(), attempts = 0,
			priority = excluded.priority, location = excluded.location
		WHERE subtitle_jobs.state = 'done'
			OR (subtitle_jobs.state = 'failed' AND subtitle_jobs.ended_at < now() - interval '1 hour')`,
		settings.Locations, ChapterPriority, settings.MadeBudget, settings.Away)
	return err
}

// CountedStart is how a chapter job fails after it counted a start against its
// file version. A caller that finds the failure says nothing about the file,
// such as a store out of reach, gives the start back.
type CountedStart struct {
	Source, Version string
	Err             error
}

func (s *CountedStart) Error() string { return s.Err.Error() }
func (s *CountedStart) Unwrap() error { return s.Err }

// GiveBack takes the start off the file version's count.
func (s *CountedStart) GiveBack(ctx context.Context, pool *pgxpool.Pool) error {
	_, err := pool.Exec(ctx, `UPDATE chapter_images SET attempts = attempts - 1
		WHERE source_id = $1 AND etag = $2 AND state = 'making' AND attempts > 0`, s.Source, s.Version)
	return err
}

// SyncChapterImages is the job of one source, the only thing that makes or
// deletes chapter pictures. A removed source has only its row. It lists
// chapters/{source}/ once and deletes everything outside the directory of the
// file's current version (everything when the pictures are not wanted, and then
// the row). A Dolby Vision picture with no standard base picture is done with no
// pictures and no attempt. While the made store is full nothing is made: what
// there is of this file version stays, and the rest waits for room. Otherwise it
// makes the chapters one at a time, writing each one's outcome (its key, or "" for a skip)
// to the row as it goes, so a later attempt resumes after them and a skip is
// final, and marks the row done at the end.
//
// The row says 'making' from the first statement and counts the start as an
// attempt. A picture in its keys is served whatever the row says. The count is
// given back when the job is cancelled with ErrMadeWay, which says nothing about
// the file. Any other failure after the count is a *CountedStart, for the caller
// to give back if the film or a store was out of reach. The rest count, a worker
// that is stopping among them: that is what keeps starts at most 3 for a file
// version that can be read. If a
// replacement file moved the row on meanwhile, the final statement writes
// nothing, and the next job's sweep deletes these pictures, as it does any the
// row does not name.
//
// A frame that can't be read for the file's doing is skipped for good, which
// is a "" key. A failure of a store, a lost lease or a killed ffmpeg fails the
// job, and the next scan queues it again. A job that finds the file version's
// attempts used up gives up instead: it deletes the pictures made so far and
// records the version as done with none, so nothing is left behind and nothing
// more is read until the file changes. The cap is checked here, not in the
// queue, so a job a worker takes over after a lapsed lease is held to it too.
func SyncChapterImages(ctx context.Context, sources *Sources, sourceID string, settings ChapterSettings, openStore func(uri string) (store.Store, error), log *slog.Logger) (ended error) {
	pool := sources.Pool
	var mediaURI, etag, key, rowEtag string
	var size int64
	var attempts int
	var progress []string // Chapters handled so far for this file version, in order: a key, or "" for a skip.
	var wanted, done, waits, full bool
	var tracksJSON, chaptersJSON []byte
	// From media_sources: a copy waiting to be checked is not in checked_sources, and still has its location.
	const listed = `COALESCE((SELECT location FROM media_sources WHERE id = s.id) = ANY($2::text[]), false)`
	err := pool.QueryRow(ctx, `SELECT COALESCE(m.location, ''), `+listed+` AND COALESCE(`+picturableSQL+`, false),
			COALESCE(m.object_etag, ''), COALESCE(m.store_key, ''), COALESCE(m.size, 0), COALESCE(m.tracks, '{}'), COALESCE(m.chapters, '[]'),
			COALESCE(c.state = 'done' AND c.etag = m.object_etag, false), COALESCE(c.etag, ''), COALESCE(c.attempts, 0),
			CASE WHEN c.etag = m.object_etag THEN c.keys ELSE '{}' END,
			`+listed+` AND (`+tracksKnownSQL+`) IS NOT TRUE AND EXISTS (SELECT 1 FROM media_sources WHERE id = s.id),
			`+fmt.Sprintf(madeFullSQL, 3)+`
		FROM (SELECT $1::uuid AS id) s
		LEFT JOIN chapter_images c ON c.source_id = s.id
		LEFT JOIN checked_sources m ON m.id = s.id
		WHERE c.source_id IS NOT NULL OR m.id IS NOT NULL`, sourceID, settings.Locations, settings.MadeBudget).Scan(
		&mediaURI, &wanted, &etag, &key, &size, &tracksJSON, &chaptersJSON, &done, &rowEtag, &attempts, &progress, &waits, &full)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // No row and no source: nothing was made and nothing is wanted.
	}
	if err != nil {
		return err
	}
	if waits {
		// Nothing says yet what the file holds, so its pictures are neither
		// made nor removed. The job is queued again once it is read.
		return nil
	}
	var reading media.Reading
	if err := json.Unmarshal(tracksJSON, &reading); err != nil {
		return err
	}
	if wanted && !done && reading.Picture != nil && reading.Picture.HasNoBaseLayerDolbyVision() {
		// Its frames have no true colours to take.
		if _, err := pool.Exec(ctx, `INSERT INTO chapter_images (source_id, etag, state, attempts) VALUES ($1, $2, 'done', 0)
			ON CONFLICT (source_id) DO UPDATE SET etag = excluded.etag, state = 'done', keys = '{}', attempts = 0`, sourceID, etag); err != nil {
			return err
		}
		done, progress = true, nil
	}
	if wanted && !done && full {
		if rowEtag == etag {
			return nil
		}
		wanted = false // A replaced file's old pictures go all the same.
	}
	gaveUp := wanted && !done && rowEtag == etag && attempts >= chapterAttempts
	if !wanted || gaveUp {
		// The row stops naming the pictures before they go, so none is offered
		// that is gone.
		if _, err := pool.Exec(ctx, "UPDATE chapter_images SET keys = '{}' WHERE source_id = $1", sourceID); err != nil {
			return err
		}
	}
	if wanted && !done && !gaveUp {
		// Counted at the start, so a job that is killed or hangs is counted too.
		if _, err := pool.Exec(ctx, `INSERT INTO chapter_images (source_id, etag, state, attempts)
			VALUES ($1, $2, 'making', 1)
			ON CONFLICT (source_id) DO UPDATE SET etag = excluded.etag, state = 'making',
				keys = CASE WHEN chapter_images.etag = excluded.etag THEN chapter_images.keys ELSE '{}' END,
				attempts = CASE WHEN chapter_images.etag = excluded.etag THEN chapter_images.attempts + 1 ELSE 1 END`,
			sourceID, etag); err != nil {
			return err
		}
		defer func() {
			start := &CountedStart{Source: sourceID, Version: etag, Err: ended}
			if !errors.Is(context.Cause(ctx), ErrMadeWay) {
				if ended != nil {
					ended = start
				}
				return
			}
			back, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := start.GiveBack(back, pool); err != nil {
				log.Warn("chapter images: giving back the attempt of a job that made way failed", "source", sourceID, "error", err)
			}
		}()
	}
	assets, err := openStore(sources.Made)
	if err != nil {
		return err
	}
	prefix := "chapters/" + sourceID + "/"
	found, _, err := assets.List(ctx, prefix) // Only what it lists is removed.
	if err != nil {
		return err
	}
	dir := ChapterDir(sourceID, etag)
	made := map[string]bool{}
	for _, object := range found {
		// One an attempt stored and never recorded goes too: its name is not
		// known before its frame is read again.
		if wanted && !gaveUp && strings.HasPrefix(object.Key, dir+"/") && slices.Contains(progress, object.Key) {
			made[object.Key] = true
		} else if err := assets.Delete(ctx, object.Key); err != nil {
			return err
		}
	}
	if !wanted {
		_, err := pool.Exec(ctx, "DELETE FROM chapter_images WHERE source_id = $1", sourceID)
		return err
	}
	if gaveUp {
		_, err := pool.Exec(ctx, "UPDATE chapter_images SET state = 'done', keys = '{}' WHERE source_id = $1 AND etag = $2", sourceID, etag)
		if err == nil {
			log.Warn("chapter images given up: making started the most times allowed for this file version without finishing (a bad file, or a job that was killed or hung); to try again turn chapter pictures off and on across two queueings", "source", sourceID, "attempts", attempts)
		}
		return err
	}
	if done {
		return nil
	}

	var chapters []media.Chapter
	if err := json.Unmarshal(chaptersJSON, &chapters); err != nil {
		return err
	}
	toneMap := playback.Source{Streams: reading.Streams()}.ToneMap()
	starts := make([]time.Duration, len(chapters))
	for i, chapter := range chapters {
		starts[i] = time.Duration(chapter.StartMs) * time.Millisecond
	}
	// Where the film ends on its own clock, 0 when the reading doesn't say.
	var length time.Duration
	if reading.Picture != nil && reading.Picture.LengthMs > 0 {
		length = time.Duration(reading.Picture.LengthMs) * time.Millisecond
		if reading.StartTicks != nil {
			length += time.Duration(*reading.StartTicks) * 100
		}
	}
	ends := chapterEnds(starts, length)
	media, err := openStore(mediaURI)
	if err != nil {
		return err
	}

	frameTime := chapterFrameTimeout
	if limited, ok := media.(interface{ SlowReadAllowance(int64) time.Duration }); ok {
		frameTime += limited.SlowReadAllowance(chapterFrameBytes)
	}

	log = log.With("source", sourceID, "chapters", len(chapters))
	log.Info("chapter images started")
	began := time.Now()
	// ffmpeg reads the media through a local server, so a failure of the media
	// store reaches it only as a short or failed read: watch for it here.
	var read readFailure
	input, closeInput, err := store.InputWithFailure(ctx, media, key, size, etag, read.record)
	if err != nil {
		return err
	}
	defer closeInput()
	keys := make([]string, len(chapters))
	var created int
	for i := range chapters {
		if i < len(progress) && (progress[i] == "" || made[progress[i]]) {
			keys[i] = progress[i] // Handled by an earlier attempt: a skip stays a skip.
			continue
		}
		frame, skip, err := chapterPicture(ctx, input, chapterSpots(starts[i], ends[i]), toneMap, frameTime)
		if ctx.Err() != nil {
			return ctx.Err() // The job was cut off, or its lease lost.
		}
		if storeErr := read.first(); storeErr != nil {
			return &PinnedReadError{Source: sourceID, Version: etag, Err: storeErr}
		}
		if err != nil {
			return err
		}
		// Neither a picture nor a reason: the chapter starts at or past the end
		// of the picture, and gets none.
		if len(frame) > 0 {
			keys[i] = ChapterKey(dir, i, frame)
			if err := assets.Put(ctx, keys[i], bytes.NewReader(frame)); err != nil {
				return err
			}
			created++
		} else if skip != "" {
			// A store that stopped answering has given up on no read yet, so
			// it looks like a bad frame: a read of its own tells them apart.
			if err := readable(ctx, media, key); err != nil {
				return fmt.Errorf("media store: %w", err)
			}
			log.Warn("chapter has no picture: "+skip, "chapter", i)
		}
		// Kept as it goes, so an attempt that fails later doesn't read again
		// what this one handled.
		if _, err := pool.Exec(ctx, "UPDATE chapter_images SET keys = $3 WHERE source_id = $1 AND etag = $2 AND state = 'making'", sourceID, etag, keys[:i+1]); err != nil {
			return err
		}
	}

	if _, err := pool.Exec(ctx, "UPDATE chapter_images SET keys = $3, state = 'done' WHERE source_id = $1 AND etag = $2 AND state = 'making'", sourceID, etag, keys); err != nil {
		return err
	}
	log.Info("chapter images ended", "made", created, "duration", time.Since(began))
	return nil
}

// readable says whether the store can still give the file's first byte. It has
// a deadline of its own, as the store may be what stalled the frame, and keeps
// it even on a POSIX mount whose read ignores its context: the read is left
// behind in its goroutine and the job goes on to fail.
func readable(ctx context.Context, media store.Store, key string) error {
	ctx, cancel := context.WithTimeout(ctx, readableTimeout)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		body, _, err := media.Open(ctx, key, 0, "")
		if err != nil {
			result <- err
			return
		}
		defer body.Close()
		if _, err = body.Read(make([]byte, 1)); err == io.EOF {
			err = nil
		}
		result <- err
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// chapterPicture reads the frame at each spot until one shows something, and
// keeps the one that varies most of those that don't. With no picture it gives
// the reason when the file is at fault; an error is anything else.
func chapterPicture(ctx context.Context, input string, spots []time.Duration, toneMap string, within time.Duration) (best []byte, skip string, err error) {
	var most float64
	for _, at := range spots {
		frame, err := chapterFrame(ctx, input, at, toneMap, within)
		var spread float64
		var poor bool
		if err == nil && len(frame) > 0 {
			spread, poor, err = judgeFrame(frame)
			var broken jpeg.FormatError
			if errors.As(err, &broken) {
				skip = "its frame can't be read: " + err.Error()
				continue
			}
		}
		var exited *exec.ExitError
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			// What was slow here would be slow at the next spot too.
			return best, "its frame took too long", nil
		case errors.As(err, &exited) && exited.Exited():
			skip = "its frame can't be read: " + err.Error()
		case err != nil:
			return nil, "", err // ffmpeg did not run, or was killed: not the file's doing.
		case len(frame) == 0:
		case !poor:
			return frame, "", nil
		case best == nil || spread > most:
			best, most = frame, spread
		}
	}
	return best, skip, nil
}

// chapterFrame reads one JPEG at that time of the file's own clock, the one
// chapters are on. -seek_timestamp makes -ss that clock: by default ffmpeg adds
// the file's start time, which a file whose streams start late would put
// seconds too far in. A time at or past the end gives no picture and no error.
func chapterFrame(ctx context.Context, input string, at time.Duration, toneMap string, within time.Duration) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	// No film is enlarged, and the picture has square pixels: wide ones make it
	// less tall, narrow ones less wide.
	filter := fmt.Sprintf("scale=w='trunc(min(%d,iw*min(1,sar))/2+0.001)*2':h='round(ow/dar/2)*2',setsar=1", chapterWidth)
	// An HDR picture is mapped to SDR as playback maps it, or its code values
	// would be shown as they are.
	if toneMap != "" {
		filter += "," + playback.ToneMapFilter(toneMap)
	}
	// Threads are capped: on a 4K film each holds frames of its own, and with one
	// for every CPU a picture takes several times the memory.
	// WaitDelay: Run returns soon after the kill even if something still holds
	// ffmpeg's output open.
	res, err := mediatool.Run(ctx, "ffmpeg", []string{"-nostdin", "-v", "error", "-threads", "2", "-filter_threads", "1",
		"-seek_timestamp", "1", "-ss", fmt.Sprintf("%.3f", at.Seconds()), "-i", input,
		"-frames:v", "1", "-an", "-sn", "-vf", filter,
		"-q:v", "3", "-f", "image2pipe", "-c:v", "mjpeg", "-"}, mediatool.Options{WaitDelay: 5 * time.Second})
	out, stderr := res.Stdout, string(res.Stderr)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("ffmpeg: %w", ctx.Err())
	}
	// ffmpeg says so, and exits with an error or without by version, when the
	// file had no frame there: not a failure.
	if len(out) == 0 && (strings.Contains(stderr, "Nothing was written into output file") || strings.Contains(stderr, "Output file is empty")) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(stderr))
	}
	return out, nil
}
