//go:build integration

package collection

// The order a reader takes work in: checks before first reads, then the fewest
// attempts, then the newest film. Each piece is taken by one call of the reader
// and the order is read off what each call changed, so what is checked is what
// the queue picks, however it finds it.

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/store"
)

// orderRig is files on disk that a scan lists in this process, and a database
// to take them from.
type orderRig struct {
	t       *testing.T
	pool    *pgxpool.Pool
	folder  string
	files   *store.Posix
	scanner *Scanner
}

func newOrderRig(t *testing.T) *orderRig {
	t.Helper()
	pool := tracedPool(t, nil)
	folder := t.TempDir()
	files := store.NewPosix(folder)
	scanner := &Scanner{Pool: pool, Locations: []Location{{Name: "films", Files: files}}, Worker: "scanner", Out: io.Discard,
		Disagree: func(context.Context, pgx.Tx) (bool, error) { return false, nil }}
	return &orderRig{t: t, pool: pool, folder: folder, files: files, scanner: scanner}
}

// body is bytes that no video holds, and that no other seed gives.
func orderBody(seed string) []byte { return []byte(strings.Repeat(seed+" ", 200)) }

func (rig *orderRig) write(key string, body []byte) {
	rig.t.Helper()
	if err := os.WriteFile(filepath.Join(rig.folder, key), body, 0o644); err != nil {
		rig.t.Fatal(err)
	}
}

// known gives the content of the file at key a reading with a fingerprint, as
// a film read before has, so that a copy of it is a check and not a first read.
func (rig *orderRig) known(key string) {
	rig.t.Helper()
	ctx := context.Background()
	object, err := rig.files.Stat(ctx, key)
	if err != nil {
		rig.t.Fatal(err)
	}
	identity, err := contentIdentity(ctx, rig.files, video{Key: object.Key, Size: object.Size, Token: object.ETag})
	if err != nil {
		rig.t.Fatal(err)
	}
	run(rig.t, rig.pool, `INSERT INTO readings (id, kind, content_identity, fingerprint, state, reader, claimed_reader)
		VALUES (gen_random_uuid(), 'video', $1, 'f', 'read', $2, $2)`, identity, readerVersion)
}

// scan has a scan list the files, in this process.
func (rig *orderRig) scan() {
	rig.t.Helper()
	ctx := context.Background()
	if _, err := Request(ctx, rig.pool, nil); err != nil {
		rig.t.Fatal(err)
	}
	next, err := rig.scanner.claim(ctx)
	if err != nil || next == nil {
		rig.t.Fatalf("claiming the scan: %v, %v", next, err)
	}
	rig.scanner.run(ctx, *next)
	if finished := rig.number("SELECT count(*) FROM scans WHERE state = 'finished'"); finished == 0 {
		rig.t.Fatal("the scan did not finish")
	}
}

func (rig *orderRig) number(sql string, args ...any) int {
	rig.t.Helper()
	var found int
	if err := rig.pool.QueryRow(context.Background(), sql, args...).Scan(&found); err != nil {
		rig.t.Fatalf("%s: %v", sql, err)
	}
	return found
}

// signatures are a text for each key that changes when the work of that key is
// taken.
func (rig *orderRig) signatures(sql string) map[string]string {
	rig.t.Helper()
	rows, err := rig.pool.Query(context.Background(), sql)
	if err != nil {
		rig.t.Fatalf("%s: %v", sql, err)
	}
	found := map[string]string{}
	var key, signature string
	if _, err := pgx.ForEachRow(rows, []any{&key, &signature}, func() error {
		found[key] = signature
		return nil
	}); err != nil {
		rig.t.Fatal(err)
	}
	return found
}

// reader is a reader of the files, or of none when files is nil, in which case
// every check finds its film gone.
func (rig *orderRig) reader(files Files) *Reader {
	if files == nil {
		files = store.NewPosix(rig.t.TempDir())
	}
	return costReader(rig.pool, files)
}

// taken has the reader take that many pieces of work one at a time, and returns
// the keys they were of, in order.
func (rig *orderRig) taken(reader *Reader, takes []takeWork, signatures string, pieces int) []string {
	rig.t.Helper()
	before := rig.signatures(signatures)
	var order []string
	for range pieces {
		worked, err := reader.next(context.Background(), takes)
		if err != nil || !worked {
			rig.t.Fatalf("taking piece %d of work: worked %v, %v; after %v", len(order)+1, worked, err, order)
		}
		after := rig.signatures(signatures)
		var changed []string
		for key, signature := range after {
			if before[key] != signature {
				changed = append(changed, key)
			}
		}
		if len(changed) != 1 {
			rig.t.Fatalf("piece %d of work changed %v; want exactly one", len(order)+1, changed)
		}
		order = append(order, changed[0])
		before = after
	}
	return order
}

// age makes the film at key as old as given, and says how often it was tried.
func (rig *orderRig) age(key, added string, attempts int) {
	rig.t.Helper()
	run(rig.t, rig.pool, `UPDATE media_sources SET added_at = now() - $2::interval, attempts = $3,
			claimed_reader = CASE WHEN $3 > 0 THEN $4 ELSE 0 END,
			retry_at = CASE WHEN $3 > 0 THEN now() - interval '1 hour' END
		WHERE store_key = $1`, key, added, attempts, readerVersion)
}

func expectOrder(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s were taken in the order\n  %v\nwant\n  %v", what, got, want)
	}
}

const copySignatures = "SELECT store_key, attempts || '/' || COALESCE(retry_at::text, '') FROM media_sources"

// Films whose content was read before are checked first, a check takes no
// reading of the film, and a film never read waits behind them. Within each,
// a copy tried less goes first, and of those the newest.
func TestChecksAreTakenBeforeFirstReadsFewestAttemptsThenNewest(t *testing.T) {
	rig := newOrderRig(t)
	films := []struct {
		key      string
		seen     bool
		added    string
		attempts int
	}{
		{"Bravo (2001).mkv", true, "10 minutes", 0},
		{"Delta (2001).mkv", true, "1 minute", 0},
		{"Foxtrot (2001).mkv", true, "30 seconds", 2},
		{"Alpha (2001).mkv", false, "1 second", 0},
		{"Echo (2001).mkv", false, "20 minutes", 0},
		{"Charlie (2001).mkv", false, "5 seconds", 1},
	}
	for _, film := range films {
		rig.write(film.key, orderBody(film.key))
		if film.seen {
			rig.known(film.key)
		}
	}
	rig.scan()
	for _, film := range films {
		rig.age(film.key, film.added, film.attempts)
	}
	reader := rig.reader(nil)
	general, _ := reader.takes()
	got := rig.taken(reader, general, copySignatures, len(films))
	// The first three are those of content read before, the newest of them first.
	expectOrder(t, "copies", got, []string{"Delta (2001).mkv", "Bravo (2001).mkv", "Foxtrot (2001).mkv",
		"Alpha (2001).mkv", "Echo (2001).mkv", "Charlie (2001).mkv"})
}

// The three films of the checks that follow: the oldest, the newest, and one
// that has been tried twice, which is also new. Their names are in no order
// that the one they are taken in follows.
var orderedFilms = []struct {
	name, added string
	attempts    int
}{
	{"Kilo", "10 minutes", 0}, {"Zulu", "1 minute", 0}, {"Papa", "30 seconds", 2},
}

func orderedKey(name, suffix string) string { return name + " (2001)" + suffix }

// checked has films of the three ages, as copies of content read before that
// no tool can describe, so that checking each leaves it waiting to be read. The
// files beside them, if beside is not empty, are made once the films have their
// ages.
func (rig *orderRig) checked(beside string) *Reader {
	rig.t.Helper()
	for _, film := range orderedFilms {
		rig.write(orderedKey(film.name, ".mkv"), orderBody(film.name))
		rig.known(orderedKey(film.name, ".mkv"))
	}
	rig.scan()
	for _, film := range orderedFilms {
		rig.age(orderedKey(film.name, ".mkv"), film.added, 0)
	}
	if beside != "" {
		for _, film := range orderedFilms {
			rig.write(orderedKey(film.name, beside), orderBody("beside "+film.name))
		}
		rig.scan()
	}
	reader := rig.reader(rig.files)
	_, checks := reader.takes()
	for range orderedFilms {
		if worked, err := reader.next(context.Background(), checks[:1]); err != nil || !worked {
			rig.t.Fatalf("checking a film: %v, %v", worked, err)
		}
	}
	if checked := rig.number("SELECT count(*) FROM media_sources WHERE checked_token = object_etag"); checked != len(orderedFilms) {
		rig.t.Fatalf("%d films were checked; want %d", checked, len(orderedFilms))
	}
	return reader
}

func orderedAs(suffix string) []string {
	return []string{orderedKey("Zulu", suffix), orderedKey("Kilo", suffix), orderedKey("Papa", suffix)}
}

func TestFilmsWaitingToBeReadAreTakenFewestAttemptsThenNewest(t *testing.T) {
	rig := newOrderRig(t)
	reader := rig.checked("")
	waiting := rig.number("SELECT count(*) FROM readings WHERE state = 'waiting' AND content_identity = ''")
	if waiting != len(orderedFilms) {
		t.Fatalf("%d films wait to be read; want %d", waiting, len(orderedFilms))
	}
	for _, film := range orderedFilms {
		run(t, rig.pool, `UPDATE readings r SET attempts = $2, claimed_reader = CASE WHEN $2 > 0 THEN $3 ELSE 0 END
			FROM media_sources m WHERE m.reading_id = r.id AND m.store_key = $1`, orderedKey(film.name, ".mkv"), film.attempts, readerVersion)
	}
	general, _ := reader.takes()
	got := rig.taken(reader, general, `SELECT m.store_key, r.state FROM readings r JOIN media_sources m ON m.reading_id = r.id`, len(orderedFilms))
	expectOrder(t, "films waiting to be read", got, orderedAs(".mkv"))
}

func TestUncheckedFilesBesideFilmsAreTakenFewestAttemptsThenNewest(t *testing.T) {
	rig := newOrderRig(t)
	reader := rig.checked(".en.srt")
	for _, film := range orderedFilms {
		run(t, rig.pool, `UPDATE side_files s SET checked_token = NULL, attempts = $2, retry_at = CASE WHEN $2 > 0 THEN now() - interval '1 hour' END
			FROM media_sources m WHERE m.id = s.media_source_id AND m.store_key = $1`, orderedKey(film.name, ".mkv"), film.attempts)
	}
	general, _ := reader.takes()
	got := rig.taken(reader, general, `SELECT m.store_key, (s.checked_token IS NULL)::text FROM side_files s JOIN media_sources m ON m.id = s.media_source_id`, len(orderedFilms))
	expectOrder(t, "files beside films", got, orderedAs(".mkv"))
}

func TestReadingsOfFilesBesideFilmsAreTakenFewestAttemptsThenNewest(t *testing.T) {
	rig := newOrderRig(t)
	reader := rig.checked(".en.sup")
	for _, film := range orderedFilms {
		run(t, rig.pool, `UPDATE readings r SET attempts = $2, claimed_reader = CASE WHEN $2 > 0 THEN $3 ELSE 0 END
			FROM side_files s JOIN media_sources m ON m.id = s.media_source_id
			WHERE s.reading_id = r.id AND m.store_key = $1`, orderedKey(film.name, ".mkv"), film.attempts, readerVersion)
	}
	if waiting := rig.number("SELECT count(*) FROM readings r JOIN side_files s ON s.reading_id = r.id WHERE r.state = 'waiting'"); waiting != len(orderedFilms) {
		t.Fatalf("%d files beside films wait to be read; want %d", waiting, len(orderedFilms))
	}
	general, _ := reader.takes()
	got := rig.taken(reader, general, `SELECT m.store_key, r.state FROM readings r JOIN side_files s ON s.reading_id = r.id
		JOIN media_sources m ON m.id = s.media_source_id`, len(orderedFilms))
	expectOrder(t, "files beside films waiting to be read", got, orderedAs(".mkv"))
}

// olderRead has the films' readings, or their files', read by the reader before
// this one, tried as often as orderedFilms says.
func (rig *orderRig) olderRead(beside bool) {
	rig.t.Helper()
	copyOf := "r.media_source_id = m.id AND r.kind = 'video'"
	if beside {
		copyOf = "r.id = s.reading_id"
	}
	for _, film := range orderedFilms {
		run(rig.t, rig.pool, `UPDATE readings r SET state = 'read', reader = $3 - 1, claimed_reader = $3 - 1, attempts = $2, retry_at = NULL
			FROM media_sources m LEFT JOIN side_files s ON s.media_source_id = m.id
			WHERE `+copyOf+` AND m.store_key = $1`, orderedKey(film.name, ".mkv"), film.attempts, readerVersion)
	}
}

func TestFilmsAnOlderReaderReadAreReadAgainFewestAttemptsThenNewest(t *testing.T) {
	rig := newOrderRig(t)
	reader := rig.checked("")
	rig.olderRead(false)
	general, _ := reader.takes()
	got := rig.taken(reader, general, `SELECT m.store_key, r.claimed_reader || '/' || r.attempts
		FROM readings r JOIN media_sources m ON m.reading_id = r.id`, len(orderedFilms))
	expectOrder(t, "films read again", got, orderedAs(".mkv"))
}

func TestFilesBesideFilmsAnOlderReaderReadAreReadAgainFewestAttemptsThenNewest(t *testing.T) {
	rig := newOrderRig(t)
	reader := rig.checked(".en.sup")
	run(t, rig.pool, "UPDATE readings SET state = 'read', reader = $1, claimed_reader = $1, attempts = 0, retry_at = NULL WHERE kind = 'video'", readerVersion)
	general, _ := reader.takes()
	// The files beside are read first, as they wait.
	rig.taken(reader, general, `SELECT m.store_key, r.state || r.attempts FROM readings r JOIN side_files s ON s.reading_id = r.id
		JOIN media_sources m ON m.id = s.media_source_id`, len(orderedFilms))
	rig.olderRead(true)
	got := rig.taken(reader, general, `SELECT m.store_key, r.claimed_reader || '/' || r.attempts FROM readings r JOIN side_files s ON s.reading_id = r.id
		JOIN media_sources m ON m.id = s.media_source_id`, len(orderedFilms))
	expectOrder(t, "files beside films read again", got, orderedAs(".mkv"))
}
