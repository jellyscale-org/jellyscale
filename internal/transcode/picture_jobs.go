package transcode

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/pictures"
	"jellyscale/internal/store"
)

// pictureRetry is how long a picture that could not be read or kept is left
// before it is queued again.
const pictureRetry = 10 * time.Minute

// queuePictures queues a job for every picture a title has that has none, puts
// back those that failed a while ago and are not given up, drops the jobs of
// pictures no title has, and gives a kept picture its place where it still
// waits. A finished job's row is the record that the picture is kept.
func (w *Worker) queuePictures(ctx context.Context) error {
	all, err := w.titlePictures(ctx, nil)
	if err != nil {
		return err
	}
	// Never nil, which would be NULL in the removal below and remove nothing.
	keys, items, locations := []string{}, []string{}, []string{}
	for _, picture := range all {
		keys, items, locations = append(keys, picture.CopyFolder()), append(items, picture.item), append(locations, picture.Location)
	}
	queued, err := w.Pool.Exec(ctx, `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, priority, location)
		SELECT DISTINCT ON (key) key, 'pictures', item, '', 0, $4, location
		FROM unnest($1::text[], $2::text[], $3::text[]) AS wanted (key, item, location)
		ON CONFLICT (key) DO UPDATE SET state = 'queued', worker = NULL, error = NULL, ended_at = NULL, created_at = now(),
			item_id = excluded.item_id
		WHERE subtitle_jobs.state = 'failed' AND NOT subtitle_jobs.permanent
			AND subtitle_jobs.ended_at < now() - make_interval(secs => $5)`,
		keys, items, locations, SubtitlePriorityPictures, pictureRetry.Seconds())
	if err != nil {
		return err
	}
	if _, err := w.Pool.Exec(ctx, `DELETE FROM subtitle_jobs WHERE kind = 'pictures' AND state <> 'running'
		AND NOT key = ANY($1::text[])`, keys); err != nil {
		return err
	}
	if queued.RowsAffected() > 0 {
		Notify(ctx, w.Pool, subtitleHint)
	}
	// A scan can set a picture waiting just after the job that kept it looked.
	for _, picture := range all {
		if !picture.waiting {
			continue
		}
		var kept bool
		if err := w.Pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM subtitle_jobs WHERE key = $1 AND state = 'done')",
			picture.CopyFolder()).Scan(&kept); err != nil {
			return err
		}
		if kept {
			if err := w.takePlace(ctx, picture.PictureFile); err != nil {
				return err
			}
		}
	}
	return nil
}

// forgetLostPictures drops the record of a picture beside the films whose copy
// the made location no longer holds, as after a restore without it, so that it
// is kept again. made is what that location listed since began.
func (w *Worker) forgetLostPictures(ctx context.Context, made []store.Object, began time.Time) error {
	listed := []string{}
	for _, object := range made {
		listed = append(listed, object.Key)
	}
	_, err := w.Pool.Exec(ctx, `DELETE FROM subtitle_jobs WHERE kind = 'pictures' AND state = 'done' AND ended_at < $1
		AND location <> $2 AND NOT key || '/original' = ANY($3::text[])`, began, w.Sources.Made, listed)
	return err
}

// keepPicture puts into the made location what a title's picture is sent from,
// and gives the title a picture that was waiting for that.
func (w *Worker) keepPicture(ctx context.Context, job subtitleJob) error {
	has, err := w.titlePictures(ctx, &job.Item)
	if err != nil {
		return err
	}
	for _, picture := range has {
		if picture.CopyFolder() != job.Key {
			continue
		}
		data, err := w.readPicture(ctx, picture.PictureFile, job.pace)
		if err != nil {
			return err
		}
		made, err := w.leasedAssets(w.Sources.Made, job.Key)
		if err != nil {
			return err
		}
		if err := pictures.Keep(ctx, made, picture.PictureFile, data); err != nil {
			return err
		}
		return w.takePlace(ctx, picture.PictureFile)
	}
	// The title no longer has it. Another may: the next pass queues it for that one.
	_, err = w.Pool.Exec(ctx, "DELETE FROM subtitle_jobs WHERE key = $1 AND worker = $2", job.Key, w.ID)
	return err
}

// readPicture reads a picture whole, at the version it was chosen at.
func (w *Worker) readPicture(ctx context.Context, file collection.PictureFile, pace *store.Pace) ([]byte, error) {
	files, err := w.Media(file.Location)
	if err != nil {
		return nil, err
	}
	if pace != nil {
		files = store.Paced(files, pace)
	}
	version := file.Version
	if file.Immutable {
		version = "" // Named by its bytes, not by the store's version.
	}
	body, object, err := files.Open(ctx, file.Key, 0, version)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	if object.Size > pictures.MaxInput {
		return nil, pictures.ErrTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(body, pictures.MaxInput+1))
	if err == nil && int64(len(data)) != object.Size {
		err = errors.New("the picture was not read whole")
	}
	return data, err
}

// takePlace gives every title that has the picture waiting the picture: its
// copies are there now.
func (w *Worker) takePlace(ctx context.Context, file collection.PictureFile) error {
	for _, statement := range []string{
		`UPDATE items SET picture_location = $1, picture_key = $2, picture_version = $3,
			next_pictures = NULLIF(next_pictures - 'poster', '{}'::jsonb)
		WHERE next_pictures->'poster' @> jsonb_build_object('location', $1::text, 'key', $2::text, 'version', $3::text)`,
		`UPDATE items SET wide_location = $1, wide_key = $2, wide_version = $3,
			wide_width = (next_pictures#>>'{wide,width}')::int, wide_height = (next_pictures#>>'{wide,height}')::int,
			wide_lettering = (next_pictures#>>'{wide,lettering}')::boolean,
			next_pictures = NULLIF(next_pictures - 'wide', '{}'::jsonb)
		WHERE next_pictures->'wide' @> jsonb_build_object('location', $1::text, 'key', $2::text, 'version', $3::text)`,
	} {
		if _, err := w.Pool.Exec(ctx, statement, file.Location, file.Key, file.Version); err != nil {
			return err
		}
	}
	return nil
}

// finishPictureJob records how a picture job ended. Only a picture that cannot
// be decoded counts against it, and after subtitleAttempts it rests until its
// file changes. A read or a store that failed costs no attempt.
func (w *Worker) finishPictureJob(ctx context.Context, job subtitleJob, ended error, stopped bool, log *slog.Logger) {
	undecodable := errors.Is(ended, pictures.ErrInvalid) || errors.Is(ended, pictures.ErrTooLarge)
	state, reason, result := "done", "", "completed"
	switch {
	case ended == nil:
	case stopped:
		state, result, undecodable = "queued", "yielded", false
	default:
		state, reason, result = "failed", ended.Error(), "failed"
		log.Warn("keeping a picture failed", "item", job.Item, "error", ended)
	}
	tag, err := w.Pool.Exec(ctx, `UPDATE subtitle_jobs SET state = $3, error = NULLIF(left($4, 500), ''),
			permanent = $5 AND attempts >= $6,
			attempts = CASE WHEN $3 = 'done' OR $5 THEN attempts ELSE GREATEST(attempts - 1, 0) END,
			worker = CASE WHEN $3 = 'queued' THEN NULL ELSE worker END,
			ended_at = CASE WHEN $3 = 'queued' THEN NULL ELSE now() END
		WHERE key = $1 AND worker = $2 AND state = 'running'`, job.Key, w.ID, state, reason, undecodable, subtitleAttempts)
	if err != nil {
		log.Error("recording the end of a picture job failed", "error", err)
	} else if tag.RowsAffected() > 0 {
		proactiveSubtitleJobs.WithLabelValues("pictures", result).Inc()
	}
}
