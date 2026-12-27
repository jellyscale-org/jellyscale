//go:build integration

package collection

// A film's peak: what a reading stores of it, and how a scan makes that of a
// Matroska film exact. The readers are driven a step at a time, so that each
// interleaving is the one a test names.

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
)

// peakFilm is four seconds of a picture and a sound track, as ffmpeg writes them
// with more.
func peakFilm(t *testing.T, extension string, more ...string) []byte {
	t.Helper()
	args := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration=4",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=4",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac"}
	return testenv.FFmpegFixture(t, extension, append(args, more...)...)
}

// peakStored is what a reading stores of its peak, and its scan if it has one.
type peakStored struct {
	Bps, VideoBps, InitBytes *int64
	Exact                    *bool
	Scan                     bool
	Attempts                 int
	Reason, Worker           *string
}

// shown is what a column holds, or NULL, for a failure to say what it found.
func shown[T any](value *T) any {
	if value == nil {
		return "NULL"
	}
	return *value
}

func (found peakStored) String() string {
	return fmt.Sprintf("{peak %v, picture %v, init %v, exact %v; scan %v, tried %d, reason %v, worker %v}", shown(found.Bps),
		shown(found.VideoBps), shown(found.InitBytes), shown(found.Exact), found.Scan, found.Attempts, shown(found.Reason), shown(found.Worker))
}

func storedPeakOf(t *testing.T, pool *pgxpool.Pool, reading string) (found peakStored) {
	t.Helper()
	err := pool.QueryRow(context.Background(), `SELECT r.peak_bps, r.video_peak_bps, r.init_bytes, r.peak_exact,
			s.id IS NOT NULL, COALESCE(s.attempts, 0), s.reason, s.worker
		FROM readings r LEFT JOIN peak_scans s ON s.id = r.id WHERE r.id = $1::uuid`, reading).
		Scan(&found.Bps, &found.VideoBps, &found.InitBytes, &found.Exact, &found.Scan, &found.Attempts, &found.Reason, &found.Worker)
	if err != nil {
		t.Fatalf("reading the stored peak: %v", err)
	}
	return found
}

// peak is the stored peak, or the zero Peak when the reading has none.
func (found peakStored) peak() media.Peak {
	if found.Bps == nil || found.VideoBps == nil || found.InitBytes == nil || found.Exact == nil {
		return media.Peak{}
	}
	return media.Peak{Bps: *found.Bps, VideoBps: *found.VideoBps, InitBytes: *found.InitBytes, Exact: *found.Exact}
}

// none says whether every one of the four columns is NULL.
func (found peakStored) none() bool {
	return found.Bps == nil && found.VideoBps == nil && found.InitBytes == nil && found.Exact == nil
}

// nonDiskFiles wraps a store so eagerPeak treats it like object storage
// (on-demand peak counting) without modifying the underlying store.
type nonDiskFiles struct{ Files }

// peakReadNonDisk is peakRead against a non-disk location, where Matroska peak
// scans stay on-demand until QueueScan is called.
func peakReadNonDisk(t *testing.T, pool *pgxpool.Pool, film []byte, key string) (reader *Reader, reading, title string) {
	t.Helper()
	reader, copies := listedFilm(t, pool, film, key)
	reader.Locations[0].Files = nonDiskFiles{reader.Locations[0].Files}
	takeEverythingDue(t, reader)
	err := pool.QueryRow(context.Background(), "SELECT reading_id::text, item_id::text FROM media_sources WHERE id = $1::uuid", copies[0]).Scan(&reading, &title)
	if err != nil || !holds(t, pool, "(SELECT state = 'read' FROM readings WHERE id = $1::uuid)", reading) {
		t.Fatalf("the film was not read: %v", err)
	}
	return reader, reading, title
}

// peakRead has the reader read the one film it lists, and returns its reading
// and the title it is a copy of.
func peakRead(t *testing.T, pool *pgxpool.Pool, film []byte, key string) (reader *Reader, reading, title string) {
	t.Helper()
	reader, copies := listedFilm(t, pool, film, key)
	takeEverythingDue(t, reader)
	err := pool.QueryRow(context.Background(), "SELECT reading_id::text, item_id::text FROM media_sources WHERE id = $1::uuid", copies[0]).Scan(&reading, &title)
	if err != nil || !holds(t, pool, "(SELECT state = 'read' FROM readings WHERE id = $1::uuid)", reading) {
		t.Fatalf("the film was not read: %v", err)
	}
	return reader, reading, title
}

// scanAsked has a Play ask for the film's scan, as the playback does when the
// bound a film's Cues give does not settle whether it fits a cap.
func scanAsked(t *testing.T, pool *pgxpool.Pool, reading string) {
	t.Helper()
	if err := QueueScan(context.Background(), pool, reading); err != nil {
		t.Fatalf("asking for the film's scan: %v", err)
	}
}

// peakQueued is peakRead for a film whose scan a Play has asked for.
func peakQueued(t *testing.T, pool *pgxpool.Pool, film []byte, key string) (reader *Reader, reading, title string) {
	t.Helper()
	reader, reading, title = peakRead(t, pool, film, key)
	scanAsked(t, pool, reading)
	if !storedPeakOf(t, pool, reading).Scan {
		t.Fatal("the film's scan is not queued once a Play asked for it")
	}
	return reader, reading, title
}

// probedPeak is the peak the library finds when it reads the film at key.
func probedPeak(t *testing.T, reader *Reader, key string) media.Peak {
	t.Helper()
	files := reader.films("films")
	object, err := files.Stat(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	probe, err := library.ReadFilm(context.Background(), files, object, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("reading the film: %v", err)
	}
	return probe.Peak
}

// scanTried claims the next scan and makes one attempt at it, as the reader of
// scans does.
func scanTried(t *testing.T, reader *Reader) {
	t.Helper()
	job, err := reader.claimScan(context.Background())
	if err != nil || job == nil {
		t.Fatalf("claiming the scan: %v, %v", job, err)
	}
	reader.scan(context.Background(), *job)
}

// scanCounts says whether the reader takes a scan now, and does it.
func scanCounts(t *testing.T, reader *Reader) bool {
	t.Helper()
	worked, err := reader.nextScan(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return worked
}

func TestAFilmReadHasItsPeakStoredWithIt(t *testing.T) {
	for _, each := range []struct {
		name            string
		film            []byte
		key             string
		measured, exact bool
	}{
		{"an MP4 film's peak is exact", peakFilm(t, ".mp4"), "film.mp4", true, true},
		{"a Matroska film's is the bound its Cues give", peakFilm(t, ".mkv"), "film.mkv", true, false},
		{"a fragmented MP4 film has none", peakFilm(t, ".mp4", "-movflags", "frag_keyframe+empty_moov"), "film.mp4", false, false},
		{"a Matroska film without Cues has none", peakFilm(t, ".mkv", "-live", "1"), "film.mkv", false, false},
	} {
		t.Run(each.name, func(t *testing.T) {
			pool := tracedPool(t, nil)
			reader, reading, title := peakRead(t, pool, each.film, each.key)

			// The fixture is what its name says, or the rest proves nothing.
			want := probedPeak(t, reader, each.key)
			if want.Measured() != each.measured || want.Measured() && want.Exact != each.exact {
				t.Fatalf("the library finds the peak %+v; want measured %v, exact %v", want, each.measured, each.exact)
			}
			if !each.measured {
				want = media.Peak{}
			}

			stored := storedPeakOf(t, pool, reading)
			if each.measured && stored.peak() != want || !each.measured && !stored.none() {
				t.Errorf("the reading stores %+v; want %+v, and every column NULL when there is none", stored, want)
			}
			// Reads write no row to peak_scans: Play-asked scans are queued by QueueScan,
			// and eligible disk Matroska bounds are claimed eagerly at claim time.
			if stored.Scan {
				t.Error("a read queued a scan row; want none until claimed eagerly or requested by Play")
			}

			present, err := PresentCopies(context.Background(), pool, title)
			if err != nil {
				t.Fatal(err)
			}
			listed, _, err := Copies(context.Background(), pool, title)
			if err != nil {
				t.Fatal(err)
			}
			for what, copies := range map[string][]Copy{"PresentCopies": present, "Copies": listed} {
				if len(copies) != 1 || copies[0].Peak != want {
					t.Errorf("%s gives %+v; want the one copy with the peak %+v", what, copies, want)
				}
			}
		})
	}
}

// newFakeS3 returns a minimal single-object *store.S3 backed by httptest, plus
// a counter of GET requests received.
func newFakeS3(t *testing.T, key string, body []byte) (*store.S3, *atomic.Int64) {
	t.Helper()
	sum := md5.Sum(body)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	var gets atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && strings.TrimPrefix(r.URL.Path, "/bucket/") == key:
			w.Header().Set("ETag", etag)
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && strings.TrimPrefix(r.URL.Path, "/bucket/") == key:
			gets.Add(1)
			w.Header().Set("ETag", etag)
			w.Header().Set("Accept-Ranges", "bytes")
			http.ServeContent(w, r, key, time.Unix(0, 0), bytes.NewReader(body))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	s3Store, err := store.NewS3(store.S3Location{
		Name: "s3films", Endpoint: srv.URL, Bucket: "bucket", Region: "us-east-1",
		AccessKeyID: "k", SecretAccessKey: "s",
	})
	if err != nil {
		t.Fatal(err)
	}
	return s3Store, &gets
}

// An S3-backed Matroska film is NOT scanned eagerly; it keeps its Cue bound
// until QueueScan asks for the exact count.
func TestAnS3MatroskaFilmStaysOnDemandUntilAPlayAsks(t *testing.T) {
	pool := tracedPool(t, nil)
	mkv := peakFilm(t, ".mkv")
	const key = "film.mkv"
	s3Store, gets := newFakeS3(t, key, mkv)

	ctx := context.Background()
	object, err := s3Store.Stat(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := contentIdentity(ctx, s3Store, video{Key: object.Key, Size: object.Size, Token: object.ETag})
	if err != nil {
		t.Fatal(err)
	}
	item, copyID := uuid.NewString(), uuid.NewString()
	run(t, pool, "INSERT INTO items (id, kind) VALUES ($1, 'film')", item)
	run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity, read_key, state)
		VALUES ($1, $2, 's3films', $3, $4, $4, $5, $6, '', 'present')`, copyID, item, key, object.ETag, object.Size, identity)

	reader := &Reader{
		Pool: pool, Worker: "w",
		Locations: []Location{{Name: "s3films", Files: s3Store}},
		Disagree:  func(context.Context, pgx.Tx) (bool, error) { return false, nil },
	}
	takeEverythingDue(t, reader)

	var reading string
	if err := pool.QueryRow(ctx, `SELECT reading_id::text FROM media_sources WHERE id = $1::uuid`, copyID).Scan(&reading); err != nil {
		t.Fatal(err)
	}
	stored := storedPeakOf(t, pool, reading)
	if stored.Exact == nil || *stored.Exact || stored.Scan {
		t.Fatalf("S3 MKV after initial read holds %+v; want non-exact bound and no scan queued", stored)
	}
	if scanCounts(t, reader) {
		t.Fatal("reader scanned an S3 MKV nobody asked for")
	}

	gets.Store(0)
	scanAsked(t, pool, reading)
	if !storedPeakOf(t, pool, reading).Scan {
		t.Fatal("QueueScan did not queue the S3 MKV")
	}
	if !scanCounts(t, reader) {
		t.Fatal("reader did not take the queued S3 MKV scan")
	}
	if gets.Load() == 0 {
		t.Error("expected Play-asked scan to read from S3")
	}
	counted := storedPeakOf(t, pool, reading)
	if counted.Exact == nil || !*counted.Exact || counted.Scan {
		t.Fatalf("after QueueScan completed, reading holds %+v; want exact peak and no scan", counted)
	}
}

// An unasked eager scan reads only disk copies and never object storage: even
// when an S3 copy is older, when the disk copy vanishes, or after a transient
// error on the disk copy. QueueScan promotes an eager-retry row so Play-asked
// counts can jump ahead and fall over to S3.
func TestEagerDiskScanNeverReadsObjectStorage(t *testing.T) {
	mkv := peakFilm(t, ".mkv")
	const key = "dual.mkv"
	ctx := context.Background()

	setup := func(t *testing.T) (*pgxpool.Pool, *Reader, *store.Posix, *atomic.Int64, string, string, string) {
		t.Helper()
		pool := tracedPool(t, nil)
		s3Store, gets := newFakeS3(t, key, mkv)
		dir := t.TempDir()
		diskStore := store.NewPosix(dir)
		if err := diskStore.Put(ctx, key, bytes.NewReader(mkv)); err != nil {
			t.Fatal(err)
		}
		diskObj, err := diskStore.Stat(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		s3Obj, err := s3Store.Stat(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		identity, err := contentIdentity(ctx, diskStore, video{Key: diskObj.Key, Size: diskObj.Size, Token: diskObj.ETag})
		if err != nil {
			t.Fatal(err)
		}
		item, s3Copy, diskCopy := uuid.NewString(), uuid.NewString(), uuid.NewString()
		run(t, pool, "INSERT INTO items (id, kind) VALUES ($1, 'film')", item)
		// S3 copy is older than disk copy.
		run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity, read_key, state, added_at)
			VALUES ($1, $2, 's3films', $3, $4, $4, $5, $6, '', 'present', clock_timestamp() - interval '1 hour')`,
			s3Copy, item, key, s3Obj.ETag, s3Obj.Size, identity)
		reader := &Reader{
			Pool: pool, Worker: "w",
			Locations: []Location{{Name: "s3films", Files: s3Store}, {Name: "films", Files: diskStore}},
			Disagree:  func(context.Context, pgx.Tx) (bool, error) { return false, nil },
		}
		takeEverythingDue(t, reader)
		var reading string
		if err := pool.QueryRow(ctx, `SELECT reading_id::text FROM media_sources WHERE id = $1::uuid`, s3Copy).Scan(&reading); err != nil {
			t.Fatal(err)
		}
		// Attach a checked disk copy of the same reading (simulating dual storage / S3-to-disk move).
		run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, checked_token, size, content_identity, reading_id, read_key, state, added_at)
			VALUES ($1, $2, 'films', $3, $4, $4, $4, $5, $6, $7::uuid, '', 'present', clock_timestamp())`,
			diskCopy, item, key, diskObj.ETag, diskObj.Size, identity, reading)
		gets.Store(0)
		return pool, reader, diskStore, gets, reading, diskCopy, s3Copy
	}

	t.Run("picks disk ahead of older s3 copy", func(t *testing.T) {
		pool, reader, _, gets, reading, _, _ := setup(t)
		if !scanCounts(t, reader) {
			t.Fatal("eager scan did not claim dual-location reading")
		}
		if gets.Load() != 0 {
			t.Errorf("eager scan issued %d GETs to S3; want 0", gets.Load())
		}
		if got := storedPeakOf(t, pool, reading); got.Exact == nil || !*got.Exact || got.Scan {
			t.Errorf("reading holds %+v; want exact peak and no scan row", got)
		}
	})

	t.Run("vanished disk file never fails over to s3", func(t *testing.T) {
		pool, reader, diskStore, gets, reading, diskCopy, _ := setup(t)
		if err := diskStore.Delete(ctx, key); err != nil {
			t.Fatal(err)
		}
		if !scanCounts(t, reader) {
			t.Fatal("eager scan did not attempt disk copy")
		}
		if scanCounts(t, reader) {
			t.Error("eager scan fell over to S3 after disk copy vanished")
		}
		if gets.Load() != 0 {
			t.Errorf("S3 received %d GETs after disk vanished; want 0", gets.Load())
		}
		if got := storedPeakOf(t, pool, reading); got.Scan || *got.Exact {
			t.Errorf("after disk store fault, reading holds %+v; want no scan row left and peak still a bound", got)
		}
		if !holds(t, pool, "(SELECT reason IS NOT NULL FROM media_sources WHERE id = $1::uuid)", diskCopy) {
			t.Error("expected store fault recorded on the vanished disk copy")
		}
		// QueueScan promotes to Play-asked, which IS allowed to read S3 when disk is unavailable.
		scanAsked(t, pool, reading)
		if !scanCounts(t, reader) {
			t.Fatal("Play-asked scan did not fall back to S3")
		}
		if gets.Load() == 0 {
			t.Error("expected Play-asked scan to read from S3 when disk is gone")
		}
		if got := storedPeakOf(t, pool, reading); got.Exact == nil || !*got.Exact {
			t.Errorf("reading holds %+v; want exact peak", got)
		}
	})

	t.Run("transient non-store failure keeps retry strictly on disk", func(t *testing.T) {
		pool, reader, _, gets, reading, _, _ := setup(t)
		job, err := reader.claimScan(ctx)
		if err != nil || job == nil || !job.eager || job.location != "films" {
			t.Fatalf("claiming eager disk scan: %+v, %v", job, err)
		}
		origDisk := reader.Locations[1].Files
		reader.Locations[1].Files = brokenFiles{origDisk}
		reader.scan(ctx, *job)
		got := storedPeakOf(t, pool, reading)
		if got.Reason == nil || *got.Reason != eagerScanMarker || got.Worker != nil || got.Attempts != 1 {
			t.Fatalf("after transient eager failure, reading holds %+v; want reason=%q, worker=nil, attempts=1", got, eagerScanMarker)
		}
		run(t, pool, "UPDATE peak_scans SET retry_at = NULL WHERE id = $1::uuid", reading)
		reader.Locations[1].Files = origDisk
		if !scanCounts(t, reader) {
			t.Fatal("eager retry did not run")
		}
		if gets.Load() != 0 {
			t.Errorf("eager retry issued %d GETs to S3; want 0", gets.Load())
		}
		if got := storedPeakOf(t, pool, reading); got.Exact == nil || !*got.Exact || got.Scan {
			t.Errorf("after eager retry succeeded, reading holds %+v; want exact peak and no scan row", got)
		}
	})

	t.Run("concluded or backing-off eager row stays off s3 after re-read", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			finish func(*Reader, string, *pgxpool.Pool)
			want   string
		}{
			{
				name: "concluded no-peak",
				finish: func(reader *Reader, reading string, _ *pgxpool.Pool) {
					job, err := reader.claimScan(ctx)
					if err != nil || job == nil || !job.eager {
						t.Fatalf("claiming eager scan: %+v, %v", job, err)
					}
					reader.endScan(ctx, *job, "no-peak")
				},
				want: "eager:no-peak",
			},
			{
				name: "backing off eager-retry",
				finish: func(reader *Reader, reading string, _ *pgxpool.Pool) {
					job, err := reader.claimScan(ctx)
					if err != nil || job == nil || !job.eager {
						t.Fatalf("claiming eager scan: %+v, %v", job, err)
					}
					reader.endScan(ctx, *job, "")
				},
				want: eagerScanMarker,
			},
			{
				name: "lapsed past scanAttempts",
				finish: func(reader *Reader, reading string, pool *pgxpool.Pool) {
					job, err := reader.claimScan(ctx)
					if err != nil || job == nil || !job.eager {
						t.Fatalf("claiming eager scan: %+v, %v", job, err)
					}
					run(t, pool, `UPDATE peak_scans SET attempts = $2, lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1::uuid`, reading, scanAttempts)
					if err := reader.endLapsedScans(ctx); err != nil {
						t.Fatal(err)
					}
				},
				want: "eager:read-failed",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				pool, reader, _, gets, reading, diskCopy, _ := setup(t)
				tc.finish(reader, reading, pool)
				if got := storedPeakOf(t, pool, reading); got.Reason == nil || *got.Reason != tc.want {
					t.Fatalf("after %s, reason=%v; want %q", tc.name, got.Reason, tc.want)
				}
				// Hide the disk copy so only S3 remains, then force a re-read.
				run(t, pool, "UPDATE media_sources SET state = 'hidden' WHERE id = $1::uuid", diskCopy)
				run(t, pool, "UPDATE readings SET reader = 5 WHERE id = $1::uuid", reading)
				takeEverythingDue(t, reader)
				gets.Store(0) // Ignore S3 reads from the forced re-read itself.
				if got := storedPeakOf(t, pool, reading); got.Scan {
					t.Fatalf("re-read left peak_scans row %+v behind; want eager row deleted", got)
				}
				if scanCounts(t, reader) {
					t.Error("re-read turned eager row into Play-asked S3 scan")
				}
				if gets.Load() != 0 {
					t.Errorf("S3 received %d GETs from peak scan after re-read; want 0", gets.Load())
				}
			})
		}
	})
}

// Play-asked scans are always claimed ahead of unasked eager disk scans, even
// when the eager disk films are newer. When a Play-asked reading has both disk
// and S3 copies, the disk copy is chosen first.
func TestPlayAskedScansAreClaimedBeforeEagerDiskScans(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	mkv := peakFilm(t, ".mkv")
	const s3Key = "older-s3.mkv"
	s3Store, gets := newFakeS3(t, s3Key, mkv)

	dir := t.TempDir()
	diskStore := store.NewPosix(dir)
	var diskReadings []string
	reader := &Reader{
		Pool: pool, Worker: "w",
		Locations: []Location{{Name: "s3films", Files: s3Store}, {Name: "films", Files: diskStore}},
		Disagree:  func(context.Context, pgx.Tx) (bool, error) { return false, nil },
	}
	// Insert older S3 reading first.
	s3Obj, err := s3Store.Stat(ctx, s3Key)
	if err != nil {
		t.Fatal(err)
	}
	s3ID, err := contentIdentity(ctx, s3Store, video{Key: s3Obj.Key, Size: s3Obj.Size, Token: s3Obj.ETag})
	if err != nil {
		t.Fatal(err)
	}
	s3Item, s3Copy := uuid.NewString(), uuid.NewString()
	run(t, pool, "INSERT INTO items (id, kind) VALUES ($1, 'film')", s3Item)
	run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity, read_key, state, added_at)
		VALUES ($1, $2, 's3films', $3, $4, $4, $5, $6, '', 'present', clock_timestamp() - interval '2 hours')`,
		s3Copy, s3Item, s3Key, s3Obj.ETag, s3Obj.Size, s3ID)
	takeEverythingDue(t, reader)
	var askedReading string
	if err := pool.QueryRow(ctx, `SELECT reading_id::text FROM media_sources WHERE id = $1::uuid`, s3Copy).Scan(&askedReading); err != nil {
		t.Fatal(err)
	}

	// Insert three newer disk MKVs (unasked, eligible for eager scan).
	for i := range 3 {
		k := fmt.Sprintf("disk-%d.mkv", i)
		body := testenv.FFmpegFixture(t, ".mkv", "-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=160x90:rate=24:duration=4", []string{"red", "green", "blue"}[i]),
			"-f", "lavfi", "-i", "sine=duration=4", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
		if err := diskStore.Put(ctx, k, bytes.NewReader(body)); err != nil {
			t.Fatal(err)
		}
		obj, err := diskStore.Stat(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		id, err := contentIdentity(ctx, diskStore, video{Key: obj.Key, Size: obj.Size, Token: obj.ETag})
		if err != nil {
			t.Fatal(err)
		}
		item, cid := uuid.NewString(), uuid.NewString()
		run(t, pool, "INSERT INTO items (id, kind) VALUES ($1, 'film')", item)
		run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity, read_key, state, added_at)
			VALUES ($1, $2, 'films', $3, $4, $4, $5, $6, '', 'present', clock_timestamp())`,
			cid, item, k, obj.ETag, obj.Size, id)
		takeEverythingDue(t, reader)
		var rid string
		if err := pool.QueryRow(ctx, `SELECT reading_id::text FROM media_sources WHERE id = $1::uuid`, cid).Scan(&rid); err != nil {
			t.Fatal(err)
		}
		diskReadings = append(diskReadings, rid)
	}

	// Play asks for the older S3 reading; it must be claimed before all 3 newer disk films.
	scanAsked(t, pool, askedReading)
	first, err := reader.claimScan(ctx)
	if err != nil || first == nil {
		t.Fatalf("claimScan: %v, %v", first, err)
	}
	if first.readingID != askedReading || first.eager {
		t.Fatalf("claimed %s (eager=%t) first; want Play-asked reading %s (eager=false)", first.readingID, first.eager, askedReading)
	}
	reader.scan(ctx, *first)
	if gets.Load() == 0 {
		t.Error("expected Play-asked S3 reading to read from S3")
	}
	// Remaining 3 disk MKVs are then claimed eagerly.
	for i := range diskReadings {
		job, err := reader.claimScan(ctx)
		if err != nil || job == nil || !job.eager || job.location != "films" {
			t.Fatalf("eager claim %d: %+v, %v; want eager disk claim", i, job, err)
		}
		reader.scan(ctx, *job)
	}
}

// An already-read film moved from S3 to disk (or already holding a bound with
// no peak_scans row) is counted eagerly with no re-read and no QueueScan.
func TestAlreadyReadDiskFilmsAndS3ToDiskMovesAreCountedEagerly(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	mkv := peakFilm(t, ".mkv")
	const key = "moved.mkv"
	s3Store, gets := newFakeS3(t, key, mkv)
	dir := t.TempDir()
	diskStore := store.NewPosix(dir)
	if err := diskStore.Put(ctx, key, bytes.NewReader(mkv)); err != nil {
		t.Fatal(err)
	}
	s3Obj, err := s3Store.Stat(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	diskObj, err := diskStore.Stat(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := contentIdentity(ctx, diskStore, video{Key: diskObj.Key, Size: diskObj.Size, Token: diskObj.ETag})
	if err != nil {
		t.Fatal(err)
	}
	item, s3Copy, diskCopy := uuid.NewString(), uuid.NewString(), uuid.NewString()
	run(t, pool, "INSERT INTO items (id, kind) VALUES ($1, 'film')", item)
	run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, size, content_identity, read_key, state)
		VALUES ($1, $2, 's3films', $3, $4, $4, $5, $6, '', 'present')`, s3Copy, item, key, s3Obj.ETag, s3Obj.Size, identity)
	reader := &Reader{
		Pool: pool, Worker: "w",
		Locations: []Location{{Name: "s3films", Files: s3Store}, {Name: "films", Files: diskStore}},
		Disagree:  func(context.Context, pgx.Tx) (bool, error) { return false, nil },
	}
	takeEverythingDue(t, reader)
	var reading string
	if err := pool.QueryRow(ctx, `SELECT reading_id::text FROM media_sources WHERE id = $1::uuid`, s3Copy).Scan(&reading); err != nil {
		t.Fatal(err)
	}
	if scanCounts(t, reader) {
		t.Fatal("S3-only reading was scanned eagerly")
	}

	// Simulate moving the copy to disk (add checked disk copy, remove S3 copy).
	run(t, pool, `INSERT INTO media_sources (id, item_id, location, store_key, object_etag, seen_token, checked_token, size, content_identity, reading_id, read_key, state)
		VALUES ($1, $2, 'films', $3, $4, $4, $4, $5, $6, $7::uuid, '', 'present')`,
		diskCopy, item, key, diskObj.ETag, diskObj.Size, identity, reading)
	run(t, pool, `UPDATE media_sources SET state = 'hidden' WHERE id = $1::uuid`, s3Copy)
	gets.Store(0)

	if !scanCounts(t, reader) {
		t.Fatal("moved disk copy was not scanned eagerly")
	}
	if gets.Load() != 0 {
		t.Errorf("eager scan touched S3 (%d GETs)", gets.Load())
	}
	if got := storedPeakOf(t, pool, reading); got.Exact == nil || !*got.Exact || got.Scan {
		t.Errorf("after eager backfill, reading holds %+v; want exact peak and no scan row", got)
	}
}

func TestAScanCountsAMatroskaFilmsPacketsOnceAndNeverAgain(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, reading, title := peakReadNonDisk(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	bound := storedPeakOf(t, pool, reading)
	if bound.Exact == nil || *bound.Exact || bound.Scan {
		t.Fatalf("a Matroska film on object storage is read with a bound and no scan; its reading holds %+v", bound)
	}
	if scanCounts(t, reader) {
		t.Fatal("the reader counted the packets of a film nobody asked about")
	}

	scanAsked(t, pool, reading)
	if !scanCounts(t, reader) {
		t.Fatal("the reader took no scan, with one queued")
	}

	files := reader.films("films")
	object, err := files.Stat(context.Background(), "film.mkv")
	if err != nil {
		t.Fatal(err)
	}
	// ffmpeg writes the picture first.
	packets, err := library.ScanPeak(context.Background(), files, object, 0)
	if err != nil {
		t.Fatal(err)
	}
	// The init bytes are the ones the Cues' bound came with: the packets do not give them.
	want := media.Peak{Bps: packets.Bps, VideoBps: packets.VideoBps, InitBytes: bound.peak().InitBytes, Exact: true}
	counted := storedPeakOf(t, pool, reading)
	if counted.peak() != want || counted.Scan {
		t.Errorf("after the scan the reading holds %+v; want the peak %+v and no scan", counted, want)
	}
	if want.Bps > bound.peak().Bps || want.VideoBps > bound.peak().VideoBps {
		t.Errorf("the packets' peak %+v is above the bound %+v the Cues gave", want, bound.peak())
	}
	if copies, err := PresentCopies(context.Background(), pool, title); err != nil || len(copies) != 1 || copies[0].Peak != want {
		t.Errorf("PresentCopies gives %+v (%v); want the one copy with the peak %+v", copies, err, want)
	}
	// A Play that asks again has nothing left to ask for.
	scanAsked(t, pool, reading)
	if storedPeakOf(t, pool, reading).Scan || scanCounts(t, reader) {
		t.Error("a film whose packets were counted was queued or scanned again")
	}
}

// A release before peaks were stored read every film with no peak, so each is
// read again by this one, which stores its peak and queues no scan.
func TestAFilmAnEarlierReaderReadIsReadAgainForItsPeak(t *testing.T) {
	for _, each := range []struct {
		name string
		film []byte
		key  string
	}{
		{"an MP4 film", peakFilm(t, ".mp4"), "film.mp4"},
		{"a Matroska film", peakFilm(t, ".mkv"), "film.mkv"},
	} {
		t.Run(each.name, func(t *testing.T) {
			pool := tracedPool(t, nil)
			reader, reading, _ := peakRead(t, pool, each.film, each.key)
			want := storedPeakOf(t, pool, reading)
			if want.none() {
				t.Fatal("the film has no peak to be found again")
			}
			run(t, pool, `UPDATE readings SET reader = 5, peak_bps = NULL, video_peak_bps = NULL, init_bytes = NULL, peak_exact = NULL
				WHERE id = $1::uuid`, reading)

			takeEverythingDue(t, reader)

			if got := storedPeakOf(t, pool, reading); !reflect.DeepEqual(got, want) {
				t.Errorf("the film read again holds %+v; want %+v", got, want)
			}
			if !holds(t, pool, "(SELECT reader = $2 FROM readings WHERE id = $1::uuid)", reading, readerVersion) {
				t.Error("the film was not read by the current reader")
			}
		})
	}
}

// spoiledChapters has the database keep chapters that nothing can decode,
// whenever a reading is stored as read.
const spoiledChapters = `
CREATE FUNCTION spoil_chapters() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  NEW.chapters := '{}';
  RETURN NEW;
END $$;
CREATE TRIGGER spoil_chapters BEFORE UPDATE OF state ON readings
  FOR EACH ROW WHEN (NEW.state = 'read') EXECUTE FUNCTION spoil_chapters();`

func TestAReadThatDoesNotDecodeLeavesNoPeakAndNoScan(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	before := storedPeakOf(t, pool, reading)
	if before.none() || !before.Scan {
		t.Fatalf("the film has a peak and a scan to lose; its reading holds %+v", before)
	}

	run(t, pool, spoiledChapters)
	run(t, pool, "UPDATE readings SET reader = 5 WHERE id = $1::uuid", reading)
	takeEverythingDue(t, reader)

	if !holds(t, pool, "(SELECT state = 'failed' FROM readings WHERE id = $1::uuid)", reading) {
		t.Fatal("the film's spoiled facts were kept as read")
	}
	if failed := storedPeakOf(t, pool, reading); !failed.none() || failed.Scan {
		t.Errorf("a reading that failed holds %+v; want no peak and no scan", failed)
	}

	run(t, pool, "DROP TRIGGER spoil_chapters ON readings")
	madeDue(t, pool)
	takeEverythingDue(t, reader)
	// Reads write no scan row; the claim loop picks up the disk bound eagerly.
	if again := storedPeakOf(t, pool, reading); again.peak() != before.peak() || again.Scan {
		t.Errorf("the film read again holds %+v; want its peak %+v and no scan row written at read time", again, before.peak())
	}
}

// What the packets counted is the film's, whatever a Cues' bound says of it
// later, so a film read again keeps its exact peak, and is not scanned again.
func TestAFilmReadAgainKeepsItsExactPeak(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	if !scanCounts(t, reader) {
		t.Fatal("the film was not scanned")
	}
	exact := storedPeakOf(t, pool, reading)
	if exact.Exact == nil || !*exact.Exact || exact.Scan {
		t.Fatalf("the scan left the reading %+v; want an exact peak and no scan", exact)
	}

	run(t, pool, "UPDATE readings SET reader = 5 WHERE id = $1::uuid", reading)
	takeEverythingDue(t, reader)

	if !holds(t, pool, "(SELECT reader = $2 FROM readings WHERE id = $1::uuid)", reading, readerVersion) {
		t.Fatal("the film was not read again")
	}
	if again := storedPeakOf(t, pool, reading); !reflect.DeepEqual(again, exact) {
		t.Errorf("the film read again holds %+v; want the exact peak kept and no scan: %+v", again, exact)
	}
	if scanCounts(t, reader) {
		t.Error("a film read again was scanned again with its exact peak kept")
	}
}

// A scan that ended without counting is open again when the film is read again,
// as a later release may count what an earlier could not, and one under way is
// left to end.
func TestAFilmReadAgainOpensItsConcludedScanButNotOneUnderWay(t *testing.T) {
	for _, each := range []struct {
		name      string
		scan      string
		open      bool
		underWay  bool
		wantTried int
	}{
		{"a concluded scan", "reason = 'read-failed', attempts = 3, retry_at = clock_timestamp() + interval '1 day'", true, false, 0},
		{"a scan under way", "worker = 'another', lease_expires_at = clock_timestamp() + interval '1 hour', attempts = 1", false, true, 1},
	} {
		t.Run(each.name, func(t *testing.T) {
			pool := tracedPool(t, nil)
			reader, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
			run(t, pool, "UPDATE peak_scans SET "+each.scan+" WHERE id = $1::uuid", reading)
			run(t, pool, "UPDATE readings SET reader = 5 WHERE id = $1::uuid", reading)

			takeEverythingDue(t, reader)

			got := storedPeakOf(t, pool, reading)
			if !got.Scan || got.Attempts != each.wantTried || (got.Reason != nil) || (got.Worker != nil) != each.underWay {
				t.Errorf("the scan of the film read again is %+v; want tried %d times, no reason, and under way: %v", got, each.wantTried, each.underWay)
			}
			if each.open && !scanCounts(t, reader) {
				t.Error("the reopened scan was not taken")
			}
		})
	}
}

// A Play asks for the scan of a film whose peak is a bound, and of no other: a
// peak that is exact or not known has no packets worth counting.
func TestAPlayQueuesTheScanOfAFilmWhosePeakIsABoundAndOfNoOther(t *testing.T) {
	for _, each := range []struct {
		name   string
		film   []byte
		key    string
		queued bool
	}{
		{"a Matroska film whose peak is a bound", peakFilm(t, ".mkv"), "film.mkv", true},
		{"an MP4 film whose peak is exact", peakFilm(t, ".mp4"), "film.mp4", false},
		{"a fragmented MP4 film, which has none", peakFilm(t, ".mp4", "-movflags", "frag_keyframe+empty_moov"), "film.mp4", false},
		{"a Matroska film without Cues, which has none", peakFilm(t, ".mkv", "-live", "1"), "film.mkv", false},
	} {
		t.Run(each.name, func(t *testing.T) {
			pool := tracedPool(t, nil)
			_, reading, _ := peakReadNonDisk(t, pool, each.film, each.key)
			before := storedPeakOf(t, pool, reading)

			scanAsked(t, pool, reading)

			got := storedPeakOf(t, pool, reading)
			if got.Scan != each.queued || got.Attempts != 0 || got.Reason != nil || got.Worker != nil {
				t.Errorf("after a Play asked, the reading holds %+v; want a scan queued, untried and not held: %v", got, each.queued)
			}
			if got.peak() != before.peak() {
				t.Errorf("asking for a scan changed the peak from %+v to %+v", before.peak(), got.peak())
			}
		})
	}
}

// scanRow is the whole row of a reading's scan.
func scanRow(t *testing.T, pool *pgxpool.Pool, reading string) (row string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), "SELECT to_jsonb(s)::text FROM peak_scans s WHERE id = $1::uuid", reading).Scan(&row); err != nil {
		t.Fatalf("reading the scan: %v", err)
	}
	return row
}

// A Play that asks again changes nothing: a scan that was tried, concluded or is
// under way stays as it is, so that no Play restarts a count that failed. It is
// open again when the film is read again.
func TestAPlayAskingAgainLeavesAScanAsItIs(t *testing.T) {
	for _, each := range []struct{ name, scan string }{
		{"a scan tried and waiting", "attempts = 2, retry_at = clock_timestamp() + interval '1 hour'"},
		{"a concluded scan", "reason = 'no-peak', attempts = 1"},
		{"a scan under way", "worker = 'another', lease_expires_at = clock_timestamp() + interval '1 hour', attempts = 1"},
	} {
		t.Run(each.name, func(t *testing.T) {
			pool := tracedPool(t, nil)
			_, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
			run(t, pool, "UPDATE peak_scans SET "+each.scan+" WHERE id = $1::uuid", reading)
			before := scanRow(t, pool, reading)

			scanAsked(t, pool, reading)

			if got := scanRow(t, pool, reading); got != before {
				t.Errorf("a Play that asked again left the scan %s; want it as it was: %s", got, before)
			}
		})
	}
}

// A Play that asks as the count of the film's packets commits queues nothing:
// the film is counted by then, and a scan queued for it would never be taken
// or ended.
func TestAPlayThatAsksAsTheCountCommitsQueuesNothing(t *testing.T) {
	pool := tracedPool(t, nil)
	ctx := context.Background()
	const reading = "9c4a1f3e-0000-4000-8000-000000000001"
	run(t, pool, `INSERT INTO readings (id, kind, content_identity, fingerprint, media_source_id, token, state, reader,
			peak_bps, video_peak_bps, init_bytes, peak_exact)
		VALUES ($1::uuid, 'video', 'identity', 'f', $1::uuid, 't', 'read', $2, 8000000, 6000000, 1000, false)`, reading, readerVersion)

	// The count has made the peak exact and ended the scan, and is yet to commit.
	counting, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { counting.Rollback(ctx) }) //nolint:errcheck // Closed by the commit when the test goes well.
	for _, statement := range []string{
		"SELECT id FROM readings WHERE id = $1::uuid FOR UPDATE",
		"UPDATE readings SET peak_exact = true WHERE id = $1::uuid",
		"DELETE FROM peak_scans WHERE id = $1::uuid",
	} {
		if _, err := counting.Exec(ctx, statement, reading); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}

	// The ask is made with the commit still to come. It waits on the count, or it
	// does not, and has ended.
	asking, stop := context.WithTimeout(ctx, time.Minute)
	defer stop()
	asked := make(chan error, 1)
	go func() { asked <- QueueScan(asking, pool, reading) }()
	var askErr error
	var ended bool
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for !ended && !holds(t, pool, "EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock')") {
		select {
		case askErr = <-asked:
			ended = true
		case <-poll.C:
		}
	}
	if err := counting.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if !ended {
		askErr = <-asked
	}

	if askErr != nil {
		t.Fatalf("asking for the film's scan: %v", askErr)
	}
	if got := storedPeakOf(t, pool, reading); got.Scan || got.Exact == nil || !*got.Exact {
		t.Errorf("the reading holds %+v; want its exact peak and no scan queued", got)
	}
}

// A scan commits only what it may: its lease is its worker's still, and the copy
// it read is the one the reading was made from, with nothing seen of it since.
func TestAScanThatMayNotCommitCommitsNothing(t *testing.T) {
	for _, each := range []struct {
		name   string
		change string
		// worker is who holds the scan afterwards, and tried how many times.
		worker *string
		tried  int
	}{
		{"the copy changed since the scan began", "UPDATE media_sources SET changes = changes + 1", nil, 0},
		{"its lease is another worker's", "UPDATE peak_scans SET worker = 'another'", ptr("another"), 1},
		{"its lease has lapsed", "UPDATE peak_scans SET lease_expires_at = clock_timestamp() - interval '1 second'", ptr("w"), 1},
	} {
		t.Run(each.name, func(t *testing.T) {
			pool := tracedPool(t, nil)
			reader, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
			bound := storedPeakOf(t, pool, reading)
			job, err := reader.claimScan(context.Background())
			if err != nil || job == nil {
				t.Fatalf("claiming the scan: %v, %v", job, err)
			}
			run(t, pool, each.change)

			reader.scan(context.Background(), *job)

			got := storedPeakOf(t, pool, reading)
			if got.Bps == nil || *got.Bps != *bound.Bps || *got.Exact || !got.Scan || got.Reason != nil || got.Attempts != each.tried ||
				!reflect.DeepEqual(got.Worker, each.worker) {
				t.Errorf("the scan left the reading %+v (worker %v); want the bound %+v kept, the scan tried %d times and held by %v",
					got, got.Worker, bound, each.tried, each.worker)
			}
		})
	}
}

// A scan, as a read, takes nothing while workers disagree on the locations: what
// each would count may not be the same files.
func TestNoScanIsTakenWhileWorkersDisagreeOnTheLocations(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	disagree := true
	reader.Disagree = func(context.Context, pgx.Tx) (bool, error) { return disagree, nil }

	if scanCounts(t, reader) {
		t.Error("a scan was taken while the workers disagreed")
	}
	if got := storedPeakOf(t, pool, reading); !got.Scan || got.Attempts != 0 || got.Worker != nil || got.Reason != nil || *got.Exact {
		t.Errorf("a scan left while the workers disagreed holds %+v; want it queued, untried and not held", got)
	}

	disagree = false
	if !scanCounts(t, reader) {
		t.Fatal("the scan was not taken once the workers agreed")
	}
	if got := storedPeakOf(t, pool, reading); got.Exact == nil || !*got.Exact || got.Scan {
		t.Errorf("the scan left the reading %+v; want an exact peak and no scan", got)
	}
}

// A scan counts the packets of a copy only while the copy is checked as the one
// its reading was made from, as a read does. A copy seen to change is checked
// again first, and until then its peak is neither counted nor served.
func TestNoScanIsTakenForACopyThatIsUnchecked(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, reading, title := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	var source, token string
	err := pool.QueryRow(context.Background(), "SELECT id::text, object_etag FROM media_sources WHERE reading_id = $1::uuid", reading).Scan(&source, &token)
	if err != nil {
		t.Fatal(err)
	}
	if err := Uncheck(context.Background(), pool, source, token); err != nil {
		t.Fatal(err)
	}

	if scanCounts(t, reader) {
		t.Error("a scan was taken from a copy that is not checked")
	}
	if got := storedPeakOf(t, pool, reading); !got.Scan || got.Attempts != 0 || got.Worker != nil || got.Reason != nil || *got.Exact {
		t.Errorf("a scan of an unchecked copy left the reading %+v; want it queued, untried and not held", got)
	}
	if copies, err := PresentCopies(context.Background(), pool, title); err != nil || len(copies) != 0 {
		t.Errorf("PresentCopies gives %+v (%v) for a copy that is not checked; want none", copies, err)
	}

	takeEverythingDue(t, reader)
	if !scanCounts(t, reader) {
		t.Fatal("the scan was not taken once the copy was checked again")
	}
	if got := storedPeakOf(t, pool, reading); got.Exact == nil || !*got.Exact || got.Scan {
		t.Errorf("the scan left the reading %+v; want an exact peak and no scan", got)
	}
}

// A scan is taken only for a film whose peak is a bound: a Play may ask for one
// just as another count makes the peak exact, and reading the whole film then
// would count nothing.
func TestNoScanIsTakenForAFilmWhosePeakIsNotABound(t *testing.T) {
	for _, each := range []struct {
		name string
		film []byte
		key  string
	}{
		{"an exact peak", peakFilm(t, ".mp4"), "film.mp4"},
		{"no peak", peakFilm(t, ".mp4", "-movflags", "frag_keyframe+empty_moov"), "film.mp4"},
	} {
		t.Run(each.name, func(t *testing.T) {
			pool := tracedPool(t, nil)
			reader, reading, _ := peakRead(t, pool, each.film, each.key)
			run(t, pool, "INSERT INTO peak_scans (id) VALUES ($1::uuid)", reading)

			if scanCounts(t, reader) {
				t.Error("a scan was taken for a film whose peak is not a bound")
			}
			if got := storedPeakOf(t, pool, reading); got.Attempts != 0 || got.Worker != nil {
				t.Errorf("the scan was left %+v; want it untried and not held", got)
			}
		})
	}
}

// A film whose picture has no packets to count ends its scan at once with the
// bound its Cues gave, as another try would find the same, and is not scanned
// again until it is read again.
func TestAFilmWithNoPicturePacketsHasItsScanConcludedAndKeepsItsBound(t *testing.T) {
	pool := tracedPool(t, nil)
	reader, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
	bound := storedPeakOf(t, pool, reading)
	// The reading says the picture is a stream the film has no packet of.
	run(t, pool, "UPDATE readings SET tracks = jsonb_set(tracks, '{picture,index}', '99') WHERE id = $1::uuid", reading)

	scanTried(t, reader)

	got := storedPeakOf(t, pool, reading)
	if got.Reason == nil || *got.Reason != "no-peak" || got.Worker != nil || got.Attempts != 1 || got.peak() != bound.peak() {
		t.Errorf("a scan with no picture packets left the reading %+v; want it concluded as no-peak after one try, with the bound %+v kept", got, bound.peak())
	}
	run(t, pool, "UPDATE peak_scans SET retry_at = NULL")
	if scanCounts(t, reader) {
		t.Error("a scan concluded as no-peak was taken again")
	}
}

func ptr[T any](value T) *T { return &value }

// refusingFiles is a store that has stopped giving the bytes of any film, as one
// that refuses a read does.
type refusingFiles struct{ Files }

func (refusingFiles) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return nil, store.Object{}, store.ErrRefused
}

func (refusingFiles) ReadRange(context.Context, string, int64, int64, string) ([]byte, error) {
	return nil, store.ErrRefused
}

// A scan that a stopping worker cut short, or a store would not serve, is not
// counted against the film: it is due again as soon as it can be done.
func TestAScanThatWasCutShortOrRefusedIsNotCounted(t *testing.T) {
	t.Run("a worker that is stopping", func(t *testing.T) {
		pool := tracedPool(t, nil)
		reader, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
		job, err := reader.claimScan(context.Background())
		if err != nil || job == nil {
			t.Fatalf("claiming the scan: %v, %v", job, err)
		}
		stopped, stop := context.WithCancel(context.Background())
		stop()

		reader.scan(stopped, *job)

		if got := storedPeakOf(t, pool, reading); !got.Scan || got.Attempts != 0 || got.Worker != nil || got.Reason != nil || *got.Exact {
			t.Errorf("a scan cut short left the reading %+v; want it queued, not counted and not held", got)
		}
		if !scanCounts(t, reader) {
			t.Error("a scan cut short was not due at once")
		}
	})

	t.Run("a store that refuses the film", func(t *testing.T) {
		pool := tracedPool(t, nil)
		reader, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
		files := reader.Locations[0].Files
		reader.Locations[0].Files = refusingFiles{files}
		var readAttempts int
		if err := pool.QueryRow(context.Background(), "SELECT attempts FROM readings WHERE id = $1::uuid", reading).Scan(&readAttempts); err != nil {
			t.Fatal(err)
		}

		scanTried(t, reader)

		if got := storedPeakOf(t, pool, reading); !got.Scan || got.Attempts != 0 || got.Worker != nil || got.Reason != nil || *got.Exact {
			t.Errorf("a refused scan left the reading %+v; want it queued, not counted and not held", got)
		}
		if !holds(t, pool, "(SELECT reason = 'store-refused' AND attempts = 1 FROM media_sources WHERE reading_id = $1::uuid)", reading) {
			t.Error("the store's refusal is not recorded on the copy it would not give")
		}
		if !holds(t, pool, "(SELECT state = 'read' AND reason IS NULL AND attempts = $2 FROM readings WHERE id = $1::uuid)", reading, readAttempts) {
			t.Error("the store's refusal is recorded against the film")
		}
		if scanCounts(t, reader) {
			t.Error("the scan was taken again at once, from a copy that waits for its own retry time")
		}

		reader.Locations[0].Files = files
		madeDue(t, pool)
		if !scanCounts(t, reader) {
			t.Fatal("the scan was not taken once the copy was due")
		}
		if got := storedPeakOf(t, pool, reading); got.Exact == nil || !*got.Exact || got.Scan {
			t.Errorf("the scan left the reading %+v; want an exact peak and no scan", got)
		}
		if !holds(t, pool, "(SELECT reason IS NULL AND attempts = 0 FROM media_sources WHERE reading_id = $1::uuid)", reading) {
			t.Error("the store's refusal stays recorded on the copy it gave the film")
		}
	})
}

// garbledFiles is a store whose films are all zeros, as a film is that is no
// video.
type garbledFiles struct{ Files }

func (garbled garbledFiles) Open(ctx context.Context, key string, from int64, _ string) (io.ReadCloser, store.Object, error) {
	object, err := garbled.Files.Stat(ctx, key)
	return io.NopCloser(io.LimitReader(zeros{}, object.Size-from)), object, err
}

func (garbledFiles) ReadRange(_ context.Context, _ string, _, length int64, _ string) ([]byte, error) {
	return make([]byte, length), nil
}

type zeros struct{}

func (zeros) Read(into []byte) (int, error) {
	clear(into)
	return len(into), nil
}

// brokenFiles is a store that fails in a way no one has a name for.
type brokenFiles struct{ Files }

func (brokenFiles) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return nil, store.Object{}, errors.New("the store is on fire")
}

func (brokenFiles) ReadRange(context.Context, string, int64, int64, string) ([]byte, error) {
	return nil, errors.New("the store is on fire")
}

// A scan that failed is tried again only if another try may do better, and a
// scan concluded is not taken again until the film is read again.
func TestAScanThatFailedIsConcludedWhenAnotherTryCouldNotDoBetter(t *testing.T) {
	t.Run("a film that is no video is concluded at once", func(t *testing.T) {
		pool := tracedPool(t, nil)
		reader, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
		reader.Locations[0].Files = garbledFiles{reader.Locations[0].Files}

		scanTried(t, reader)

		got := storedPeakOf(t, pool, reading)
		if got.Reason == nil || *got.Reason != "not-a-video" || got.Worker != nil || *got.Exact {
			t.Errorf("a scan of a film that is no video left the reading %+v; want it concluded as not a video, with its bound", got)
		}
		run(t, pool, "UPDATE peak_scans SET retry_at = NULL")
		if scanCounts(t, reader) {
			t.Error("a concluded scan was taken again")
		}
	})

	t.Run("a failure no one can name is tried scanAttempts times", func(t *testing.T) {
		pool := tracedPool(t, nil)
		reader, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
		reader.Locations[0].Files = brokenFiles{reader.Locations[0].Files}

		for attempt := 1; attempt <= scanAttempts; attempt++ {
			run(t, pool, "UPDATE peak_scans SET retry_at = NULL")
			scanTried(t, reader)

			got := storedPeakOf(t, pool, reading)
			concluded := attempt == scanAttempts
			if got.Attempts != attempt || got.Worker != nil || *got.Exact || concluded != (got.Reason != nil) ||
				concluded && *got.Reason != "read-failed" {
				t.Fatalf("after %d of %d attempts the scan is %+v (reason %v); want it concluded as read-failed only after the last",
					attempt, scanAttempts, got, got.Reason)
			}
		}
		run(t, pool, "UPDATE peak_scans SET retry_at = NULL")
		if scanCounts(t, reader) {
			t.Error("a scan that failed scanAttempts times was taken again")
		}
	})
}

// A scan whose worker went away without a result is ended by the next worker
// that looks, as a lapsed reading is, and is tried again until it has had
// scanAttempts tries.
func TestAScanWhoseWorkerWentAwayIsEndedAndConcludedAfterScanAttempts(t *testing.T) {
	for _, each := range []struct {
		tried     int
		concluded bool
	}{{1, false}, {scanAttempts, true}} {
		t.Run(fmt.Sprintf("tried %d times", each.tried), func(t *testing.T) {
			pool := tracedPool(t, nil)
			reader, reading, _ := peakQueued(t, pool, peakFilm(t, ".mkv"), "film.mkv")
			run(t, pool, `UPDATE peak_scans SET worker = 'gone', attempts = $2, lease_expires_at = clock_timestamp() - interval '1 second',
				retry_at = clock_timestamp() + interval '1 hour' WHERE id = $1::uuid`, reading, each.tried)

			if scanCounts(t, reader) {
				t.Error("a scan was done that was not due")
			}

			got := storedPeakOf(t, pool, reading)
			if got.Worker != nil || got.Attempts != each.tried || (got.Reason != nil) != each.concluded {
				t.Errorf("the scan of a worker that went away is %+v (reason %v); want it ended, tried %d times, concluded: %v",
					got, got.Reason, each.tried, each.concluded)
			}
			if holds(t, pool, "(SELECT lease_expires_at IS NOT NULL FROM peak_scans WHERE id = $1::uuid)", reading) {
				t.Error("the lease of a scan that ended is still held")
			}
			if each.concluded {
				return
			}
			run(t, pool, "UPDATE peak_scans SET retry_at = NULL")
			if !scanCounts(t, reader) {
				t.Error("a scan that ended without a result was not tried again")
			}
		})
	}
}
