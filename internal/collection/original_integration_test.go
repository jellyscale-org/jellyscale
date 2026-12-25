//go:build integration

package collection_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"jellyscale/internal/collection"
	"jellyscale/internal/testenv/servertest"
)

const originalSoundsKey = "Marked (2001).mkv"

// withOriginalSounds is a deployment that has read a film whose file marks its
// first sound track original and its second a dub, leaves its third unmarked
// and has a subtitle track, with a sound file beside it that is marked original
// too. It returns the film's title.
func withOriginalSounds(t *testing.T) (deploy *rig, title string) {
	t.Helper()
	cues := madeText(t, "cues.srt", "1\n00:00:00,100 --> 00:00:01,500\nsynthetic\n")
	film := madeFilm(t, ".mkv", slices.Concat(picture("320x180", "2"), tone("2"), tone("2"), tone("2"), []string{"-i", cues,
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:a", "-map", "4:s", "-c:v", "libx264", "-preset", "ultrafast",
		"-c:a", "aac", "-c:s", "srt", "-disposition:a:0", "original", "-disposition:a:1", "dub"})...)
	beside := madeFilm(t, ".mka", slices.Concat(tone("1"), []string{"-c:a", "ac3", "-disposition:a:0", "original"})...)

	deploy = newRig(t)
	deploy.disk("films")
	deploy.put("films", originalSoundsKey, film)
	deploy.put("films", "Marked (2001).it.mka", beside)
	deploy.startOn()
	deploy.awaitRead("films", originalSoundsKey)
	deploy.sidesChecked(1)
	title, _ = deploy.sidedCopy()
	return deploy, title
}

// What a version says of the tracks of the film withOriginalSounds reads, with
// its marks and without them.
var (
	saidWithMarks = []string{
		"audio beside false: original true from file",
		"audio beside false: original false from file",
		"audio beside false: original false from file",
		"subtitle beside false: unknown",
		"audio beside true: unknown",
	}
	saidWithoutMarks = []string{
		"audio beside false: unknown",
		"audio beside false: unknown",
		"audio beside false: unknown",
		"subtitle beside false: unknown",
		"audio beside true: unknown",
	}
	storedWithMarks = []string{"audio original", "audio dub", "audio silent", "subtitle silent"}
)

// storedMarks are what the file said of each stored track: original, dub or
// nothing.
func storedMarks(tracks []trackFact) []string {
	var marks []string
	for _, track := range tracks {
		switch {
		case track.Original == nil:
			marks = append(marks, track.Kind+" silent")
		case *track.Original:
			marks = append(marks, track.Kind+" original")
		default:
			marks = append(marks, track.Kind+" dub")
		}
	}
	return marks
}

// answers are what a title's version says of each track, in its order.
func answers(t *testing.T, deploy *rig, title string) []string {
	t.Helper()
	versions, err := collection.Versions(context.Background(), deploy.pool("", ""), title)
	if err != nil || len(versions) != 1 || versions[0].State != "read" {
		t.Fatalf("the versions are %+v (%v), want the one film read", versions, err)
	}
	var found []string
	for _, track := range versions[0].Tracks {
		answer := "unknown"
		if track.Original != nil {
			answer = fmt.Sprintf("original %v from %s", *track.Original, track.OriginalSource)
		}
		found = append(found, fmt.Sprintf("%s beside %v: %s", track.Kind, track.Beside, answer))
	}
	return found
}

// A reading keeps only what the film's file says of each of its sound tracks,
// and what a version says of them follows from it. A sound file beside the film
// is its own file: it says nothing, though it carries a mark itself.
func TestAFilmsOriginalMarksAreStoredAsItsFileSaysAndAnsweredPerSoundTrack(t *testing.T) {
	deploy, title := withOriginalSounds(t)

	if got := storedMarks(deploy.awaitRead("films", originalSoundsKey).tracks(t).Tracks); !slices.Equal(got, storedWithMarks) {
		t.Errorf("the stored tracks are %q, want %q", got, storedWithMarks)
	}
	if got := answers(t, deploy, title); !slices.Equal(got, saidWithMarks) {
		t.Errorf("the version's tracks say\n%q\nwant\n%q", got, saidWithMarks)
	}
}

// A film read before marks were kept says nothing of its sound tracks until it
// is read again, and is read again with the identities its tracks had.
func TestAFilmReadBeforeMarksWereKeptSaysNothingUntilItIsReadAgain(t *testing.T) {
	deploy, title := withOriginalSounds(t)
	first := deploy.awaitRead("films", originalSoundsKey)

	// As the reader before marks were kept stored it: no track has a mark.
	deploy.exec(`UPDATE readings SET tracks = jsonb_set(tracks, '{tracks}',
		(SELECT jsonb_agg(track - 'original') FROM jsonb_array_elements(tracks->'tracks') AS track)) WHERE id::text = $1`, first.ID)
	if got := answers(t, deploy, title); !slices.Equal(got, saidWithoutMarks) {
		t.Fatalf("a film read before marks were kept says\n%q\nwant\n%q", got, saidWithoutMarks)
	}

	// Version 4 was the last reader that did not keep marks.
	deploy.exec("UPDATE readings SET reader = 4, attempts = 0, retry_at = NULL WHERE id::text = $1", first.ID)
	deploy.awaitReread(first.ID, strconv.Itoa(collection.ReaderVersion))
	again := deploy.awaitRead("films", originalSoundsKey)
	if again.TrackList != first.TrackList || first.TrackList == "" {
		t.Errorf("a reread that finds the marks got track list %q, want %q kept", again.TrackList, first.TrackList)
	}
	if got := storedMarks(again.tracks(t).Tracks); !slices.Equal(got, storedWithMarks) {
		t.Errorf("the tracks read again are %q, want %q", got, storedWithMarks)
	}
	if got := answers(t, deploy, title); !slices.Equal(got, saidWithMarks) {
		t.Errorf("the film read again says\n%q\nwant\n%q", got, saidWithMarks)
	}
}

// When a film's file leaves its audio tracks unmarked, cached provider enrichment
// supplies the original language with source "provider" while leaving untagged
// tracks, beside files and subtitles unknown, and keeping every track ID stable.
// A file mark always wins even when it contradicts the provider.
func TestProviderOriginalLanguageFillsSilentFilesWithoutOverridingFileMarks(t *testing.T) {
	ctx := context.Background()
	silentKey := "Silent Harbour (2008).mkv"
	markedKey := "Marked Harbour (2008).mkv"
	cues := madeText(t, "cues.srt", "1\n00:00:00,100 --> 00:00:01,500\nsynthetic\n")
	silentFilm := madeFilm(t, ".mkv", slices.Concat(picture("320x180", "2"), tone("2"), tone("2"), []string{"-i", cues,
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:s", "-c:v", "libx264", "-preset", "ultrafast",
		"-c:a", "aac", "-c:s", "srt",
		"-metadata:s:a:0", "language=nob", "-metadata:s:a:1", "language=fra", "-metadata:s:s:0", "language=nor"})...)
	markedFilm := madeFilm(t, ".mkv", slices.Concat(picture("320x180", "2"), tone("2"), tone("2"), []string{
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-c:v", "libx264", "-preset", "ultrafast",
		"-c:a", "aac", "-disposition:a:0", "original",
		"-metadata:s:a:0", "language=fra", "-metadata:s:a:1", "language=eng"})...)
	beside := madeFilm(t, ".mka", slices.Concat(tone("1"), []string{"-c:a", "ac3", "-metadata:s:a:0", "language=nor"})...)

	deploy := newRig(t)
	deploy.disk("films")
	deploy.put("films", silentKey, silentFilm)
	deploy.put("films", markedKey, markedFilm)
	deploy.put("films", "Silent Harbour (2008).no.mka", beside)
	deploy.startOn()
	deploy.awaitRead("films", silentKey)
	deploy.awaitRead("films", markedKey)
	deploy.sidesChecked(1)

	pool := deploy.pool("", "")
	var silentID, markedID string
	if err := pool.QueryRow(ctx, `SELECT item_id::text FROM media_sources WHERE store_key = $1`, silentKey).Scan(&silentID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT item_id::text FROM media_sources WHERE store_key = $1`, markedKey).Scan(&markedID); err != nil {
		t.Fatal(err)
	}

	beforeVersions, err := collection.Versions(ctx, pool, silentID)
	if err != nil || len(beforeVersions) != 1 {
		t.Fatalf("versions before enrichment = %+v (%v)", beforeVersions, err)
	}
	var idsBefore []string
	for _, track := range beforeVersions[0].Tracks {
		idsBefore = append(idsBefore, track.ID)
	}
	wantUnenriched := []string{
		"audio beside false: unknown",
		"audio beside false: unknown",
		"subtitle beside false: unknown",
		"audio beside true: unknown",
	}
	if got := answers(t, deploy, silentID); !slices.Equal(got, wantUnenriched) {
		t.Fatalf("unenriched silent film says %q, want %q", got, wantUnenriched)
	}

	// Run the real enricher against a stubbed TMDB endpoint returning original_language.
	tmdb := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/3/search/movie":
			switch request.URL.Query().Get("query") {
			case "Silent Harbour":
				io.WriteString(writer, `{"results":[{"id":71,"title":"Silent Harbour","release_date":"2008-01-01"}]}`)
			case "Marked Harbour":
				io.WriteString(writer, `{"results":[{"id":72,"title":"Marked Harbour","release_date":"2008-01-01"}]}`)
			default:
				io.WriteString(writer, `{"results":[]}`)
			}
		case "/3/movie/71":
			io.WriteString(writer, `{"id":71,"original_language":"no"}`)
		case "/3/movie/72":
			io.WriteString(writer, `{"id":72,"original_language":"en"}`)
		default:
			http.NotFound(writer, request)
		}
	}))
	defer tmdb.Close()

	enrichCtx, stopEnrich := context.WithCancel(ctx)
	enricher := &collection.Enricher{
		Pool: pool, Key: "fake-operator-key",
		APIBase: tmdb.URL, ImageBase: tmdb.URL + "/image", BackdropBase: tmdb.URL + "/backdrop",
		HTTPClient: tmdb.Client(), Now: func() time.Time { return time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC) },
		Poll: 20 * time.Millisecond, MinInterval: time.Nanosecond, RequestTimeout: 5 * time.Second,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		enricher.Run(enrichCtx)
	}()
	defer func() {
		stopEnrich()
		<-done
	}()

	servertest.WaitUntil(t, "both films enriched", func() bool {
		var count int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM title_enrichment WHERE fetched_at IS NOT NULL`).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count == 2
	})

	wantEnriched := []string{
		"audio beside false: original true from provider",
		"audio beside false: original false from provider",
		"subtitle beside false: unknown",
		"audio beside true: unknown",
	}
	if got := answers(t, deploy, silentID); !slices.Equal(got, wantEnriched) {
		t.Errorf("enriched silent film says\n%q\nwant\n%q", got, wantEnriched)
	}

	afterVersions, err := collection.Versions(ctx, pool, silentID)
	if err != nil || len(afterVersions) != 1 {
		t.Fatalf("versions after enrichment = %+v (%v)", afterVersions, err)
	}
	var idsAfter []string
	for _, track := range afterVersions[0].Tracks {
		idsAfter = append(idsAfter, track.ID)
	}
	if !slices.Equal(idsAfter, idsBefore) {
		t.Errorf("track IDs changed after enrichment: got %q, want %q", idsAfter, idsBefore)
	}
	for _, track := range afterVersions[0].Tracks {
		lookedUp, err := collection.LookUpTrack(ctx, pool, silentID, track.ID)
		if err != nil {
			t.Fatalf("LookUpTrack(%s) failed: %v", track.ID, err)
		}
		if lookedUp.OriginalSource != track.OriginalSource || (lookedUp.Original == nil) != (track.Original == nil) ||
			(lookedUp.Original != nil && *lookedUp.Original != *track.Original) {
			t.Errorf("LookUpTrack(%s) gave (%v, %q), Versions gave (%v, %q)",
				track.ID, lookedUp.Original, lookedUp.OriginalSource, track.Original, track.OriginalSource)
		}
	}

	wantMarked := []string{
		"audio beside false: original true from file",
		"audio beside false: original false from file",
	}
	if got := answers(t, deploy, markedID); !slices.Equal(got, wantMarked) {
		t.Errorf("marked film contradicting provider says\n%q\nwant\n%q", got, wantMarked)
	}

	// Ambiguous provider values ("xx", "cn") yield unknown even when tracks are tagged.
	for _, ambiguous := range []string{"xx", "cn", "sh", "hbs"} {
		deploy.exec(`UPDATE title_enrichment SET facts = jsonb_build_object('originalLanguage', $2::text) WHERE item_id = $1::uuid`, silentID, ambiguous)
		if got := answers(t, deploy, silentID); !slices.Equal(got, wantUnenriched) {
			t.Errorf("provider originalLanguage %q gave\n%q\nwant\n%q", ambiguous, got, wantUnenriched)
		}
	}

	// Database errors reading title_enrichment must propagate from both Versions
	// and LookUpTrack instead of silently dropping original and originalSource.
	role, password := servertest.NewRole(t)
	deploy.exec(fmt.Sprintf(`GRANT SELECT ON checked_sources, media_sources, readings, side_files TO %s`, servertest.Quote(role)))
	t.Cleanup(func() {
		deploy.exec(fmt.Sprintf(`REVOKE SELECT ON checked_sources, media_sources, readings, side_files FROM %s`, servertest.Quote(role)))
	})
	restricted := deploy.pool(role, password)
	if _, err := collection.Versions(ctx, restricted, silentID); err == nil {
		t.Error("Versions swallowed title_enrichment permission error")
	} else if pgErr := (*pgconn.PgError)(nil); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Errorf("Versions error = %v, want SQLSTATE 42501", err)
	}
	if _, err := collection.LookUpTrack(ctx, restricted, silentID, idsAfter[0]); err == nil {
		t.Error("LookUpTrack swallowed title_enrichment permission error")
	} else if pgErr := (*pgconn.PgError)(nil); !errors.As(err, &pgErr) || pgErr.Code != "42501" {
		t.Errorf("LookUpTrack error = %v, want SQLSTATE 42501", err)
	}
}
