// Package librarytest stores what the engine reads of the films in a store, for
// tests that need films as workers find them. It reads each film with the
// engine's own reading, and is not a scanner: a film is known by its key, and
// one that has gone is removed at once.
package librarytest

import (
	"context"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strings"
	"testing"

	"jellyscale/internal/library/librarytest/storetest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/store"
)

var filmExtensions = []string{".mkv", ".mp4", ".ts"}

// Library is the films of one store, and the store of what is made from them. A
// test may replace Media to watch what reading the films asks of the store.
type Library struct {
	ID                  string
	Media, Assets       store.Store
	MediaURI, AssetsURI string
	// ChapterImages says whether the films are to have chapter pictures.
	ChapterImages bool
	pool          *pgxpool.Pool
	// folders is what each film's folder and version held when it was last read.
	folders map[string]string
}

// New opens the two stores.
func New(t testing.TB, pool *pgxpool.Pool, mediaURI, assetsURI string, chapterImages bool) *Library {
	t.Helper()
	films, err := storetest.Open(mediaURI)
	if err != nil {
		t.Fatal(err)
	}
	assets, err := storetest.Open(assetsURI)
	if err != nil {
		t.Fatal(err)
	}
	return &Library{ID: uuid.NewString(), Media: films, Assets: assets, MediaURI: mediaURI, AssetsURI: assetsURI,
		ChapterImages: chapterImages, pool: pool, folders: map[string]string{}}
}

// Chapters is which of the library's films are to have chapter pictures.
func (l *Library) Chapters() library.ChapterSettings {
	if !l.ChapterImages {
		return library.ChapterSettings{}
	}
	return library.ChapterSettings{Locations: []string{l.MediaURI}}
}

// Read brings the rows up to date with the media store and queues the chapter
// image jobs. A film is read when its row is gone or its folder or version has
// changed. A film keeps its id, which is its item's and its source's, while its
// key stays.
func (l *Library) Read(t testing.TB) {
	t.Helper()
	if err := l.read(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func (l *Library) read(ctx context.Context) error {
	objects, _, err := l.Media.List(ctx, "")
	if err != nil {
		return err
	}
	folders := map[string][]store.Object{}
	for _, object := range objects {
		folders[path.Dir(object.Key)] = append(folders[path.Dir(object.Key)], object)
	}
	ids := []string{}
	for _, object := range objects {
		if !slices.Contains(filmExtensions, strings.ToLower(path.Ext(object.Key))) {
			continue
		}
		id := uuid.NewSHA1(uuid.MustParse(l.ID), []byte(object.Key)).String()
		ids = append(ids, id)
		if err := l.readFilm(ctx, id, object, folders[path.Dir(object.Key)]); err != nil {
			return fmt.Errorf("%s: %w", object.Key, err)
		}
	}
	// The files beside a film go before the readings they name.
	_, err = l.pool.Exec(ctx, `DELETE FROM side_files WHERE media_source_id IN (
		SELECT id FROM media_sources WHERE location = $1 AND id::text <> ALL($2))`, l.MediaURI, ids)
	if err != nil {
		return err
	}
	_, err = l.pool.Exec(ctx, `DELETE FROM readings WHERE media_source_id IN (
		SELECT id FROM media_sources WHERE location = $1 AND id::text <> ALL($2))`, l.MediaURI, ids)
	if err != nil {
		return err
	}
	_, err = l.pool.Exec(ctx, "DELETE FROM items WHERE id IN (SELECT item_id FROM media_sources WHERE location = $1) AND id::text <> ALL($2)", l.MediaURI, ids)
	if err != nil {
		return err
	}
	return library.EnqueueChapterImages(ctx, l.pool, l.Chapters())
}

func (l *Library) readFilm(ctx context.Context, id string, film store.Object, folder []store.Object) error {
	held := fmt.Sprint(folder) + "\x00" + film.ETag
	if l.folders[film.Key] == held {
		return nil
	}
	log := slog.New(slog.DiscardHandler)
	probe, err := library.ReadFilm(ctx, l.Media, film, log)
	if err != nil {
		return err
	}
	besides, err := l.readBesides(ctx, film, folder)
	if err != nil {
		return err
	}
	identity := fmt.Sprintf("%s:%s:%s", l.ID, film.Key, film.ETag)
	var keyframeState, cueState *string
	if probe.Keyframes != nil {
		state := "none"
		if len(probe.Keyframes) > 0 {
			state = "read"
		}
		keyframeState = &state
	}
	if probe.ImageCues != nil {
		state := "none"
		if len(probe.ImageCues) > 0 {
			state = "read"
		}
		cueState = &state
	}
	err = pgx.BeginFunc(ctx, l.pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO items (id, kind) VALUES ($1, 'film') ON CONFLICT (id) DO NOTHING", id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size,
				content_identity, read_key, state, seen_token)
			VALUES ($1, $1, $2, $3, $4, $5, $6, $3, 'present', $4)
			ON CONFLICT (id) DO UPDATE SET item_id = excluded.item_id, location = excluded.location,
				store_key = excluded.store_key, object_etag = excluded.object_etag, size = excluded.size,
				content_identity = excluded.content_identity, read_key = excluded.read_key, state = 'present',
				reading_id = NULL, checked_token = NULL, seen_token = excluded.seen_token`,
			id, l.MediaURI, film.Key, film.ETag, film.Size, identity)
		if err != nil {
			return err
		}
		// A film that returns to content read before finds its reading, as in a
		// deployment.
		if _, err := tx.Exec(ctx, `INSERT INTO readings (id, kind, content_identity, media_source_id, token,
				track_list_id, state, container, length_ms, start_ms, tracks, keyframes, video_end, image_cues,
				keyframe_state, cue_state)
			VALUES ($1, 'video', $2, $3, $4, $5, 'read', $6, $7, $8, $9, $10, $11, $12, $13, $14)
			ON CONFLICT DO NOTHING`,
			uuid.NewString(), identity, id, film.ETag, uuid.NewString(), probe.Container, probe.LengthMs, probe.StartMs,
			probe.Reading(), probe.Keyframes, probe.VideoEnd, probe.ImageCues, keyframeState, cueState); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE media_sources SET checked_token = object_etag,
			reading_id = (SELECT id FROM readings WHERE content_identity = $2) WHERE id = $1`, id, identity)
		if err != nil {
			return err
		}
		return storeBesides(ctx, tx, id, besides)
	})
	if err == nil {
		l.folders[film.Key] = held
	}
	return err
}
