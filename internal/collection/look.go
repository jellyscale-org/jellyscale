package collection

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/store"
)

// A look is how Play learns that a copy's file is gone before any scan or check
// does. The api role has no films, so it asks one stream replica, which looks
// and records; the record is the answer.

const lookedPayload = "looked:"

// looksPerLocation bounds the looks in flight on one location, so that slow
// storage strands a few of them and no more.
const looksPerLocation = 4

func lookChannel(replica string) string { return "jellyscale_look:" + replica }

// AskLook asks the stream replica to look at the copy's file, and says whether
// the file is recorded as gone. No answer before ctx ends is no.
func AskLook(ctx context.Context, pool *pgxpool.Pool, hub *Hub, replica, copyID string) bool {
	id := uuid.NewString()
	answered, stop := hub.Subscribe(lookedPayload + id)
	defer stop()
	err := notify(ctx, pool, lookChannel(replica), id+" "+copyID)
	if err == nil {
		select {
		case <-answered:
			var lost bool
			if lost, err = fileLost(ctx, pool, copyID); err == nil {
				return lost
			}
		case <-ctx.Done():
			err = ctx.Err()
		}
	}
	slog.Warn("a film's file could not be looked at before playing", "copy", copyID, "error", err)
	return false
}

// fileLost says whether the copy is recorded as having no file.
func fileLost(ctx context.Context, pool *pgxpool.Pool, copyID string) (lost bool, err error) {
	err = pool.QueryRow(ctx, "SELECT missing AND checked_token IS NULL FROM media_sources WHERE id = $1::uuid", copyID).Scan(&lost)
	return lost, err
}

// Looker is a stream replica's looks at copies' files.
type Looker struct {
	Pool  *pgxpool.Pool
	Files map[string]store.Store

	mu       sync.Mutex
	inFlight map[string]int
}

// Answer looks for the replica until ctx ends.
func (looker *Looker) Answer(ctx context.Context, replica string, log *slog.Logger) {
	var answering sync.WaitGroup
	defer answering.Wait()
	hub := &Hub{Pool: looker.Pool, Log: log, Channel: lookChannel(replica), Heard: func(payload string) {
		id, copyID, _ := strings.Cut(payload, " ")
		answering.Go(func() {
			looker.Look(ctx, copyID)
			Notify(ctx, looker.Pool, lookedPayload+id)
		})
	}}
	hub.Run(ctx)
}

// Look looks at the copy's file here and now, and says whether it is recorded
// as gone.
func (looker *Looker) Look(ctx context.Context, copyID string) bool {
	var location, key string
	var token *string
	err := looker.Pool.QueryRow(ctx, "SELECT location, store_key, checked_token FROM media_sources WHERE id = $1::uuid", copyID).
		Scan(&location, &key, &token)
	if err != nil {
		slog.Warn("a film's file could not be looked at", "copy", copyID, "error", err)
		return false
	}
	if token != nil {
		files := looker.Files[location]
		if files == nil || !looker.take(location) {
			return false
		}
		defer looker.release(location)
		return RecordIfGone(ctx, looker.Pool, files, location, key, *token)
	}
	lost, err := fileLost(ctx, looker.Pool, copyID)
	return err == nil && lost
}

func (looker *Looker) take(location string) bool {
	looker.mu.Lock()
	defer looker.mu.Unlock()
	if looker.inFlight == nil {
		looker.inFlight = map[string]int{}
	}
	if looker.inFlight[location] == looksPerLocation {
		return false
	}
	looker.inFlight[location]++
	return true
}

func (looker *Looker) release(location string) {
	looker.mu.Lock()
	defer looker.mu.Unlock()
	looker.inFlight[location]--
}

// RecordIfGone looks at the file a copy was checked at, and records it as the
// checker does when it is definitely gone: the store says there is no such file,
// in a location that holds others. Anything else changes nothing. It says
// whether it recorded.
func RecordIfGone(ctx context.Context, pool *pgxpool.Pool, files store.Store, location, key, token string) bool {
	if _, err := files.Stat(ctx, key); !errors.Is(err, store.ErrNotFound) {
		return false
	}
	// A disk that is not mounted leaves an empty folder, where every file is not found.
	if holds, err := files.Holds(ctx); err != nil || !holds {
		slog.Warn("a file is not found in a location that lists nothing or does not answer: nothing is recorded", "location", location, "error", err)
		return false
	}
	var copies []string
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `UPDATE media_sources SET checked_token = NULL, changes = changes + 1
			WHERE location = $1 AND store_key = $2 AND checked_token = $3 RETURNING id::text`, location, key, token)
		if err != nil {
			return err
		}
		if copies, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
		for _, id := range copies {
			if _, err := queueForMissingFilm(ctx, tx, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		slog.Warn("a file that is no longer there could not be recorded", "location", location, "error", err)
		return false
	}
	if len(copies) > 0 {
		slog.Info("a file is no longer there: a scan is queued", "location", location, "copy", copies[0])
		Notify(ctx, pool, ScanNotify)
	}
	return len(copies) > 0
}

// Gone are the title's versions with no file: each copy of one was looked at
// and is not there. "" stands for a copy that has no version yet.
func Gone(ctx context.Context, pool *pgxpool.Pool, titleID string) ([]string, error) {
	rows, err := pool.Query(ctx, `SELECT COALESCE(reading_id::text, '') FROM media_sources
		WHERE item_id = $1::uuid AND state IN ('present', 'held')
		GROUP BY reading_id HAVING bool_and(missing AND checked_token IS NULL)`, titleID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}
