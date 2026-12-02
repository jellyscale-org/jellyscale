//go:build integration

package collection_test

// A film that is playing while its file gets another version, and what a check
// of a file with scattered chapter names costs.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"jellyscale/internal/collection"
	"jellyscale/internal/library"
	"jellyscale/internal/store"
	"jellyscale/internal/testenv/servertest"
)

// confirming is a reader that only confirms playing films: nothing it does is
// queued work.
func (deploy *rig) confirming(files collection.Files) *collection.Reader {
	return &collection.Reader{
		Pool: deploy.pool("", ""), Worker: servertest.RandomHex(deploy.t, 8),
		Locations: []collection.Location{{Name: "films", Files: files}},
	}
}

type playing struct{ Source, Reading, TrackList string }

func (deploy *rig) played(key string) playing {
	deploy.t.Helper()
	found := deploy.awaitRead("films", key)
	return playing{
		Source: rowsOf[struct {
			ID string `db:"id"`
		}](deploy.t, deploy.db.Name, "SELECT id::text AS id FROM media_sources WHERE store_key = '"+key+"'")[0].ID,
		Reading: found.ID, TrackList: found.TrackList,
	}
}

// listedAndStopped reads the films, then stops the worker, so that only the
// check a playback asks for looks at them again.
func listedAndStopped(t *testing.T, films map[string][]byte) (deploy *rig, folder string, found map[string]playing) {
	t.Helper()
	deploy = newRig(t)
	placed := deploy.disk("films")
	for key, body := range films {
		deploy.put("films", key, body)
	}
	worker := deploy.startOn()
	found = map[string]playing{}
	for key := range films {
		found[key] = deploy.played(key)
	}
	worker.Terminate()
	worker.ExitCode(t)
	return deploy, placed.folder, found
}

func TestAPlayingFilmGoesOnOnlyWhereItsFileIsConfirmedUnchanged(t *testing.T) {
	const touched, replaced, streamed = "Touched (2001).mkv", "Changed (2001).mkv", "Unfingerprinted (2001).ts"
	deploy, folder, films := listedAndStopped(t, map[string][]byte{
		touched: smallFilm(t, ".mkv", "red"), replaced: smallFilm(t, ".mkv", "blue"), streamed: smallFilm(t, ".ts", "white"),
	})
	reader := deploy.confirming(store.NewPosix(folder))
	sources := &library.Sources{Pool: reader.Pool, Made: "made"}
	_, before := deploy.tokens(touched)

	restamp(t, folder, touched)
	ctx := context.Background()
	if _, err := reader.Pool.Exec(ctx, `UPDATE media_sources
		SET missing = true, scan_token = 'stale', worker = 'other', lease_expires_at = clock_timestamp() + interval '5 minutes'
		WHERE id = $1::uuid`, films[touched].Source); err != nil {
		t.Fatal(err)
	}
	var changesBefore int64
	if err := reader.Pool.QueryRow(ctx, "SELECT changes FROM media_sources WHERE id = $1::uuid", films[touched].Source).Scan(&changesBefore); err != nil {
		t.Fatal(err)
	}
	token, err := reader.Confirm(ctx, films[touched].Source, films[touched].Reading)
	if err != nil || token == before {
		t.Fatalf("a touched film: token %q, %v; want it confirmed at its new version", token, err)
	}
	var changesAfter int64
	var stale bool
	if err := reader.Pool.QueryRow(ctx, `SELECT changes, missing OR scan_token IS NOT NULL OR worker IS NOT NULL OR lease_expires_at IS NOT NULL
		FROM media_sources WHERE id = $1::uuid`, films[touched].Source).Scan(&changesAfter, &stale); err != nil {
		t.Fatal(err)
	}
	if changesAfter != changesBefore+1 || stale {
		t.Errorf("after confirming: changes %d -> %d, stale lease or scan fields %v; want changes incremented and stale fields cleared",
			changesBefore, changesAfter, stale)
	}
	now := deploy.played(touched)
	if now != films[touched] {
		t.Errorf("a touched film plays %+v; want the same %+v", now, films[touched])
	}
	if keyframes, _, err := sources.Keyframes(ctx, films[touched].Source); err != nil || len(keyframes) == 0 {
		t.Errorf("seek data at the new version: %d keyframes, %v", len(keyframes), err)
	}

	// Confirming a reading that is not read must be refused even when fingerprinted.
	if _, err := reader.Pool.Exec(ctx, "UPDATE readings SET state = 'failed' WHERE id = $1::uuid", films[touched].Reading); err != nil {
		t.Fatal(err)
	}
	restamp(t, folder, touched)
	if _, err := reader.Confirm(ctx, films[touched].Source, films[touched].Reading); !errors.Is(err, collection.ErrNotConfirmed) {
		t.Errorf("a reading not in read state: %v; want ErrNotConfirmed", err)
	}

	deploy.put("films", replaced, smallFilm(t, ".mkv", "green", "-metadata", "title=longer"))
	if _, err := reader.Confirm(ctx, films[replaced].Source, films[replaced].Reading); !errors.Is(err, collection.ErrNotConfirmed) {
		t.Errorf("a changed film: %v; want ErrNotConfirmed", err)
	}
	restamp(t, folder, streamed)
	if _, err := reader.Confirm(ctx, films[streamed].Source, films[streamed].Reading); !errors.Is(err, collection.ErrNotConfirmed) {
		t.Errorf("a film with no fingerprint: %v; want ErrNotConfirmed", err)
	}
}

// A mostly blank file has no shared content identity. When it is unchecked
// after being replaced in place, checking it must never hijack or reuse its old
// concluded reading.
func TestAMostlyBlankFileReplacedAfterUncheckNeverReusesItsOldReading(t *testing.T) {
	const name = "Blank (2001).mp4"
	blankFilm := func(color string, pad int) []byte {
		return slices.Concat(smallFilm(t, ".mp4", color), boxed("free", make([]byte, pad)))
	}
	deploy := newRig(t)
	placed := deploy.disk("films")
	deploy.put("films", name, blankFilm("red", 300<<10))
	deploy.startOn()
	first := deploy.awaitRead("films", name)
	release := deploy.holdScans()
	defer release()

	pool, ctx := deploy.pool("", ""), context.Background()
	var title, source, identity string
	if err := pool.QueryRow(ctx, "SELECT item_id::text, id::text, content_identity FROM media_sources WHERE store_key = $1", name).
		Scan(&title, &source, &identity); err != nil {
		t.Fatal(err)
	}
	if identity != "" {
		t.Fatalf("content_identity = %q; want empty for a mostly blank file", identity)
	}
	versions, err := collection.Versions(ctx, pool, title)
	if err != nil || len(versions) != 1 || len(versions[0].Tracks) == 0 {
		t.Fatalf("first versions %+v, %v; want one read version with tracks", versions, err)
	}
	firstTrack := versions[0].Tracks[0].ID
	_, firstToken := deploy.tokens(name)

	// Replace with another valid mostly blank film and uncheck without scanning.
	deploy.put("films", name, blankFilm("blue", 320<<10))
	restamp(t, placed.folder, name)
	if err := collection.Uncheck(ctx, pool, source, firstToken); err != nil {
		t.Fatal(err)
	}
	var second stored
	eventually(t, "replaced blank file to be checked and read", func() (bool, string) {
		current, ok := deploy.storedNow("films", name)
		second = current
		_, checked := deploy.tokens(name)
		return ok && current.Checked && checked != firstToken && current.State != "waiting", current.State + " " + current.Reason
	})
	if second.State != "read" {
		t.Fatalf("replaced blank file: state %q (%q); want read", second.State, second.Reason)
	}
	if second.ID == first.ID || second.TrackList == first.TrackList {
		t.Errorf("replaced blank file kept old reading %s (%s); want a new reading and track list", second.ID, second.TrackList)
	}
	if _, err := collection.LookUpTrack(ctx, pool, title, firstTrack); !errors.Is(err, collection.ErrTrackGone) {
		t.Errorf("old track after replacement: %v; want ErrTrackGone", err)
	}

	// Replace with corrupt mostly blank bytes and uncheck without scanning.
	_, secondToken := deploy.tokens(name)
	deploy.put("films", name, make([]byte, 340<<10))
	restamp(t, placed.folder, name)
	if err := collection.Uncheck(ctx, pool, source, secondToken); err != nil {
		t.Fatal(err)
	}
	var failed stored
	eventually(t, "corrupt blank file to be checked and fail", func() (bool, string) {
		current, ok := deploy.storedNow("films", name)
		failed = current
		_, checked := deploy.tokens(name)
		return ok && current.Checked && checked != secondToken && current.State != "waiting", current.State + " " + current.Reason
	})
	if failed.State != "failed" || failed.Reason != "not-a-video" {
		t.Errorf("corrupt blank file: state %q, reason %q; want failed (not-a-video)", failed.State, failed.Reason)
	}
	if failed.ID == second.ID {
		t.Errorf("corrupt blank file overwrote its previous reading %s", second.ID)
	}
	var oldToken string
	if err := pool.QueryRow(ctx, "SELECT token FROM readings WHERE id = $1::uuid", second.ID).Scan(&oldToken); err != nil {
		t.Fatal(err)
	}
	if oldToken != secondToken {
		t.Errorf("previous reading token mutated from %q to %q", secondToken, oldToken)
	}
}

// boxed is an MP4 box.
func boxed(kind string, body ...[]byte) []byte {
	joined := slices.Concat(body...)
	return slices.Concat(binary.BigEndian.AppendUint32(nil, uint32(8+len(joined))), []byte(kind), joined)
}

type mp4Box struct {
	kind string
	body []byte
}

func boxesOf(body []byte) []mp4Box {
	var found []mp4Box
	for len(body) >= 8 {
		size := int(binary.BigEndian.Uint32(body))
		if size < 8 || size > len(body) {
			break
		}
		found = append(found, mp4Box{string(body[4:8]), body[8:size]})
		body = body[size:]
	}
	return found
}

func childOf(body []byte, path ...string) []byte {
	for _, kind := range path {
		at := slices.IndexFunc(boxesOf(body), func(each mp4Box) bool { return each.kind == kind })
		if at < 0 {
			return nil
		}
		body = boxesOf(body)[at].body
	}
	return body
}

// rebuilt is body with the boxes named by replaced swapped for them, wherever
// they lie under the containers on the way to a sample table.
func rebuilt(body []byte, replaced map[string][]byte) []byte {
	var out []byte
	for _, each := range boxesOf(body) {
		switch {
		case replaced[each.kind] != nil:
			out = append(out, boxed(each.kind, replaced[each.kind])...)
		case each.kind == "mdia" || each.kind == "minf" || each.kind == "stbl":
			out = append(out, boxed(each.kind, rebuilt(each.body, replaced))...)
		default:
			out = append(out, boxed(each.kind, each.body)...)
		}
	}
	return out
}

func words(values ...int) []byte {
	var out []byte
	for _, value := range values {
		out = binary.BigEndian.AppendUint32(out, uint32(value))
	}
	return out
}

// scatteredChapters moves each chapter name of an MP4 with its index at the end
// into a chunk of its own, gap bytes from the next.
func scatteredChapters(t *testing.T, film []byte, gap int) []byte {
	t.Helper()
	top := boxesOf(film)
	if len(top) < 2 || top[len(top)-1].kind != "moov" {
		t.Fatal("the fixture's index is not at its end")
	}
	moov := top[len(top)-1].body
	head := film[:len(film)-len(moov)-8]
	tracks := boxesOf(moov)
	chaptered := slices.IndexFunc(tracks, func(each mp4Box) bool {
		handler := childOf(each.body, "mdia", "hdlr")
		return each.kind == "trak" && len(handler) >= 12 && string(handler[8:12]) == "text"
	})
	if chaptered < 0 {
		t.Fatal("the fixture has no chapter text track")
	}
	table := childOf(tracks[chaptered].body, "mdia", "minf", "stbl")
	sizes, offsets := childOf(table, "stsz"), childOf(table, "stco")
	if binary.BigEndian.Uint32(offsets[4:]) != 1 || binary.BigEndian.Uint32(sizes[4:]) != 0 {
		t.Fatal("the fixture's chapter names are not one run of listed sizes")
	}
	count := int(binary.BigEndian.Uint32(sizes[8:]))
	var entries [][]byte
	from := int(binary.BigEndian.Uint32(offsets[8:]))
	for entry := range count {
		size := int(binary.BigEndian.Uint32(sizes[12+4*entry:]))
		entries = append(entries, film[from:from+size])
		from += size
	}
	rewritten := func(places []int) []byte {
		var movie []byte
		for position, each := range tracks {
			body := each.body
			if position == chaptered {
				body = rebuilt(body, map[string][]byte{
					"stco": words(append([]int{0, count}, places...)...),
					"stsc": words(0, 1, 1, 1, 1),
				})
			}
			movie = append(movie, boxed(each.kind, body)...)
		}
		return boxed("moov", movie)
	}
	start := len(head) + len(rewritten(make([]int, count))) + 8
	places := make([]int, count)
	var data []byte
	for entry := range count {
		places[entry] = start + entry*gap
		data = append(data, entries[entry]...)
		data = append(data, make([]byte, gap-len(entries[entry]))...)
	}
	return slices.Concat(head, rewritten(places), boxed("mdat", data))
}

// slowStore answers each request late, and counts the requests and bytes.
type slowStore struct {
	*store.Posix
	delay           time.Duration
	requests, bytes atomic.Int64
}

func (slow *slowStore) ask() {
	slow.requests.Add(1)
	time.Sleep(slow.delay)
}

func (slow *slowStore) Stat(ctx context.Context, key string) (store.Object, error) {
	slow.ask()
	return slow.Posix.Stat(ctx, key)
}

func (slow *slowStore) ReadRange(ctx context.Context, key string, from, length int64, version string) ([]byte, error) {
	slow.ask()
	data, err := slow.Posix.ReadRange(ctx, key, from, length, version)
	slow.bytes.Add(int64(len(data)))
	return data, err
}

func (slow *slowStore) Open(ctx context.Context, key string, from int64, version string) (io.ReadCloser, store.Object, error) {
	slow.ask()
	return slow.Posix.Open(ctx, key, from, version)
}

// A 4K PQ film with several sound tracks and 80 chapter names, each in its own
// place, is read within every bound by the real worker, its three probes
// included. The check a playback asks for then costs one read of each name.
// Its time against a store 100 ms away is logged, never judged.
func TestAFilmWithScatteredChapterNamesIsReadAndConfirmedWithinTheBounds(t *testing.T) {
	const chapters, key = 80, "Scattered names (2001).mp4"
	args := slices.Concat(picture("3840x2160", "2"), tone("2"), []string{
		"-f", "ffmetadata", "-i", madeText(t, "chapters.txt", manyChapters(chapters))})
	args = append(args, "-map", "0:v", "-map", "1:a", "-map", "1:a", "-map", "1:a", "-map", "1:a", "-map_chapters", "2",
		"-c:v", "libx265", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le", "-x265-params", "log-level=error",
		"-color_primaries", "bt2020", "-color_trc", "smpte2084", "-colorspace", "bt2020nc", "-c:a", "aac")
	film := scatteredChapters(t, madeFilm(t, ".mp4", args...), 64<<10)
	deploy, folder, films := listedAndStopped(t, map[string][]byte{key: film})
	read := deploy.played(key)
	if names := deploy.awaitRead("films", key).chapters(t); len(names) != chapters || names[chapters-1].Name == nil || *names[chapters-1].Name != "part 79" {
		t.Fatalf("%d chapters were read", len(names))
	}

	_, before := deploy.tokens(key)
	restamp(t, folder, key)
	slow := &slowStore{Posix: store.NewPosix(folder), delay: 100 * time.Millisecond}
	began := time.Now()
	token, err := deploy.confirming(slow).Confirm(context.Background(), films[key].Source, read.Reading)
	took := time.Since(began)
	if err != nil || token == before {
		t.Fatalf("the touched film: %q, %v", token, err)
	}
	t.Logf("check of a %d byte film with %d scattered chapter names, 100 ms a request: %d requests, %d bytes, %s",
		len(film), chapters, slow.requests.Load(), slow.bytes.Load(), took.Round(time.Millisecond))
	// The version, five samples of the content, the index and one for each name.
	if asked := slow.requests.Load(); asked < chapters+6 || asked > chapters+6+8 {
		t.Errorf("the check made %d requests", asked)
	}
	if slow.bytes.Load() > int64(len(film))/4 || bytes.Count(film, []byte("part 79")) == 0 {
		t.Errorf("the check read %d of %d bytes", slow.bytes.Load(), len(film))
	}
}

// A film that moves to another kind of storage has another version and the same
// content and description.
func TestAFilmMovedBetweenKindsOfStorageKeepsItsReadingWithoutAnotherRead(t *testing.T) {
	setting, runs := countingFFprobe(t)
	deploy := newRig(t)
	deploy.disk("films")
	deploy.objects("shelf", "garage")
	const key = "Moved (2001).mkv"
	film := markedFilm(t, ".mkv")
	deploy.put("films", key, film)
	worker := deploy.startOn(setting)
	first := deploy.awaitRead("films", key)
	read := runs()

	deploy.put("shelf", key, film)
	deploy.remove("films", key)
	deploy.scan(worker)
	moved := deploy.awaitRead("shelf", key)
	if moved.ID != first.ID || moved.TrackList != first.TrackList || runs() != read {
		t.Errorf("moved: reading %s, track list %s, %d more ffprobe runs; want %s %s and none",
			moved.ID, moved.TrackList, runs()-read, first.ID, first.TrackList)
	}
}

// An edit that puts the file's time back leaves its version on disk as it was,
// so nothing sees it. Updating the time afterwards has it checked and caught.
func TestUpdatingTheTimeOfAFileEditedWithItsTimeRestoredHasItCaught(t *testing.T) {
	original, edited := editedInPlace(t)
	deploy := newRig(t)
	films := deploy.disk("films")
	const key = "Restored (2001).mkv"
	deploy.put("films", key, original)
	worker := deploy.startOn()
	first := deploy.awaitRead("films", key)
	path := filepath.Join(films.folder, key)
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, edited, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	deploy.scan(worker)
	if unseen := deploy.awaitRead("films", key); unseen.ID != first.ID {
		t.Fatalf("the edit with its time restored was seen: reading %s", unseen.ID)
	}

	_, checked := deploy.tokens(key)
	restamp(t, films.folder, key)
	deploy.scan(worker)
	caught := deploy.awaitCheckedAnew("films", key, checked)
	if caught.ID == first.ID || caught.TrackList == first.TrackList {
		t.Errorf("after the time was updated the film kept reading %s", caught.ID)
	}
}

// A store's fault is the copy's until the film is read from it again.
func TestAStoreFaultOnARereadIsNotReportedOnceTheRereadSucceeds(t *testing.T) {
	deploy := newRig(t)
	proxy := deploy.throughProxy("films", "seaweedfs")
	const key = "Reread later (2001).mkv"
	deploy.put("films", key, smallFilm(t, ".mkv", "red"))
	deploy.startOn()
	read := deploy.awaitRead("films", key)

	proxy.setRefuse(func(method, path string, _ int) bool {
		return method == http.MethodGet && strings.HasSuffix(path, ".mkv")
	})
	current := deploy.asOlderReader(read.ID)
	deploy.reportSays(couldNot(key, "the store refused access", triedAgain))

	proxy.setRefuse(nil)
	deploy.exec("UPDATE media_sources SET retry_at = NULL")
	deploy.awaitReread(read.ID, current)
	if report := strings.Join(deploy.report(), "\n"); strings.Contains(report, "Could not read what") {
		t.Errorf("after the reread succeeded the report still says it failed:\n%s", report)
	}
}
