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

// A chapter picture is one frame at the chapter's start, kept in the made
// location under chapters/{source}/. One job per source (a subtitle_jobs row
// of kind chapters, claimed by workers on slots of their own) both makes the
// pictures and deletes the ones that are not wanted; reading a collection only
// queues it.

const (
	// chapterWidth is the widest picture kept. jellyfin-web asks for 400 and
	// the stream role does not resize, so a picture is made once at that size.
	chapterWidth = 400
	// chapterAttempts is how many times making may start for one file version.
	// The count is in chapter_images, not on the job row, which the daily sweep
	// of subtitle_jobs deletes.
	chapterAttempts = 3
)

// chapterFrameTimeout bounds the read of one frame, which seeks into the file
// (a few requests to the store when it is on S3). A var for the tests.
var chapterFrameTimeout = 2 * time.Minute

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

// EnqueueChapterImages queues the job of each source that has work. It is run
// after films have been read, pictures wanted or not. A source has work when its
// pictures are wanted and it has no row, a row of another file version, or a row
// that is not done (the job itself gives up once the attempts are used); when
// they are not wanted but it has a row; or when its row has no source any more
// (it was removed). A source whose row is done for its file costs nothing, and
// one that waits to be checked or read keeps what it has while pictures are
// wanted. A job
// that is queued or running is left alone.
func EnqueueChapterImages(ctx context.Context, pool *pgxpool.Pool, wanted bool) error {
	_, err := pool.Exec(ctx, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx)
		SELECT 'chapters/' || id, 'chapters', id, id, 0 FROM (
			SELECT m.id::text AS id
			FROM checked_sources m LEFT JOIN chapter_images c ON c.source_id = m.id
			WHERE (NOT $1 OR `+tracksKnownSQL+`) AND CASE WHEN $1 AND `+picturableSQL+`
				THEN c.source_id IS NULL OR c.etag <> m.object_etag OR c.state <> 'done'
				ELSE c.source_id IS NOT NULL END
			UNION ALL
			SELECT c.source_id::text FROM chapter_images c LEFT JOIN media_sources m ON m.id = c.source_id
			WHERE m.id IS NULL
		) due
		ON CONFLICT (key) DO UPDATE SET state = 'queued', worker = NULL, error = NULL, permanent = false,
			ended_at = NULL, lease_expires_at = NULL, created_at = now(), attempts = 0
		WHERE subtitle_jobs.state IN ('done', 'failed')`, wanted)
	return err
}

// SyncChapterImages is the job of one source, the only thing that makes or
// deletes chapter pictures. wanted says whether sources are to have them. A
// removed source has only its row. It lists chapters/{source}/ once and deletes everything
// outside the directory of the file's current version (everything when the
// pictures are not wanted, and then the row). When they are wanted it makes
// the chapters in order, writing each one's outcome (its key, or "" for a skip)
// to the row as it goes, so a later attempt resumes after them and a skip is
// final, and marks the row done at the end.
//
// The row says 'making' from the first statement and counts the start as an
// attempt. A picture in its keys is served whatever the row says. The
// count is never given back, not for a worker that is stopping nor for a store
// that is down: that is what keeps starts at most 3 for a file version. If a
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
func SyncChapterImages(ctx context.Context, sources *Sources, sourceID string, wanted bool, openStore func(uri string) (store.Store, error), log *slog.Logger) error {
	pool := sources.Pool
	var mediaURI, etag, key, rowEtag string
	var size int64
	var attempts int
	var progress []string // Chapters handled so far for this file version, in order: a key, or "" for a skip.
	var done, waits bool
	var tracksJSON, chaptersJSON []byte
	err := pool.QueryRow(ctx, `SELECT COALESCE(m.location, ''), $2 AND COALESCE(`+picturableSQL+`, false),
			COALESCE(m.object_etag, ''), COALESCE(m.store_key, ''), COALESCE(m.size, 0), COALESCE(m.tracks, '{}'), COALESCE(m.chapters, '[]'),
			COALESCE(c.state = 'done' AND c.etag = m.object_etag, false), COALESCE(c.etag, ''), COALESCE(c.attempts, 0),
			CASE WHEN c.etag = m.object_etag THEN c.keys ELSE '{}' END,
			$2 AND (`+tracksKnownSQL+`) IS NOT TRUE AND EXISTS (SELECT 1 FROM media_sources WHERE id = s.id)
		FROM (SELECT $1::uuid AS id) s
		LEFT JOIN chapter_images c ON c.source_id = s.id
		LEFT JOIN checked_sources m ON m.id = s.id
		WHERE c.source_id IS NOT NULL OR m.id IS NOT NULL`, sourceID, wanted).Scan(
		&mediaURI, &wanted, &etag, &key, &size, &tracksJSON, &chaptersJSON, &done, &rowEtag, &attempts, &progress, &waits)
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
			log.Warn("chapter images given up: making started the most times allowed for this file version, whatever stopped it (a bad file, or a store that was down); to try again turn chapter pictures off and on across two queueings", "source", sourceID, "attempts", attempts)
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
	var reading media.Reading
	if err := json.Unmarshal(tracksJSON, &reading); err != nil {
		return err
	}
	toneMap := playback.Source{Streams: reading.Streams()}.ToneMap()
	media, err := openStore(mediaURI)
	if err != nil {
		return err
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
	for i, chapter := range chapters {
		if i < len(progress) && (progress[i] == "" || made[progress[i]]) {
			keys[i] = progress[i] // Handled by an earlier attempt: a skip stays a skip.
			continue
		}
		frame, err := chapterFrame(ctx, input, chapter.StartMs*10_000, toneMap)
		if ctx.Err() != nil {
			return ctx.Err() // The job was cut off, or its lease lost.
		}
		if storeErr := read.first(); storeErr != nil {
			return &PinnedReadError{Source: sourceID, Version: etag, Err: storeErr}
		}
		var exited *exec.ExitError
		var skip string
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			skip = "its frame took too long"
		case errors.As(err, &exited) && exited.Exited():
			skip = "its frame can't be read: " + err.Error()
		case err != nil:
			return err // ffmpeg did not run, or was killed: not the file's doing.
		}
		// A frame with no error is a picture; neither is a chapter that starts
		// at or past the end of the picture, which gets none.
		if skip == "" && len(frame) > 0 {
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

// chapterFrame reads one JPEG at start ticks of the file's own clock, the one
// chapters are on. -seek_timestamp makes -ss that clock: by default ffmpeg adds
// the file's start time, which a file whose streams start late would put
// seconds too far in. A start at or past the end gives no picture and no error.
func chapterFrame(ctx context.Context, input string, start int64, toneMap string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, chapterFrameTimeout)
	defer cancel()
	// An HDR picture is mapped to SDR as playback maps it, or its code values
	// would be shown as they are.
	filter := fmt.Sprintf("scale='min(%d,iw)':-2", chapterWidth)
	if toneMap != "" {
		filter += "," + playback.ToneMapFilter(toneMap)
	}
	// WaitDelay: Run returns soon after the kill even if something still holds
	// ffmpeg's output open.
	res, err := mediatool.Run(ctx, "ffmpeg", []string{"-nostdin", "-v", "error", "-seek_timestamp", "1",
		"-ss", fmt.Sprintf("%.3f", float64(start)/ticksPerSecond), "-i", input,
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
