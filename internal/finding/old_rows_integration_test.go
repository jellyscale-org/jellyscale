//go:build integration

package finding_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/testenv/servertest"
)

// Titles stored before there were sort facts are listed in name, letter and added
// order from the first answer of an upgraded server, with no scan.
func TestTitlesStoredBeforeSortFactsAreInOrderAfterTheUpgrade(t *testing.T) {
	deploy := newDeployment(t)
	applyMigrationsBefore(t, deploy.db, "0010_")
	// The titles an older release's scans left. Neither the ids nor the shows' own
	// places in the order made agree with the added order, so that only the
	// migration can give it: The Echo was made before Delta and got the newest
	// listed episode, and Delta's newest episode is hidden.
	runSQL(deploy, `INSERT INTO items (id, kind, parent_id, name, year, created, season, episode, hidden_since) VALUES
		('10000000-0000-4000-8000-000000000093', 'film', NULL, 'The Zephyr', 1990, 1, NULL, NULL, NULL),
		('10000000-0000-4000-8000-000000000022', 'show', NULL, 'The Echo', 2000, 2, NULL, NULL, NULL),
		('10000000-0000-4000-8000-000000000091', 'film', NULL, 'Mellow', NULL, 3, NULL, NULL, NULL),
		('10000000-0000-4000-8000-000000000004', 'season', '10000000-0000-4000-8000-000000000022', '', NULL, 4, 1, NULL, NULL),
		('10000000-0000-4000-8000-000000000005', 'episode', '10000000-0000-4000-8000-000000000004', 'One', NULL, 5, 1, 1, NULL),
		('10000000-0000-4000-8000-000000000077', 'show', NULL, 'Delta', 2000, 6, NULL, NULL, NULL),
		('10000000-0000-4000-8000-000000000007', 'season', '10000000-0000-4000-8000-000000000077', '', NULL, 7, 1, NULL, NULL),
		('10000000-0000-4000-8000-000000000008', 'episode', '10000000-0000-4000-8000-000000000007', 'One', NULL, 8, 1, 1, NULL),
		('10000000-0000-4000-8000-000000000009', 'episode', '10000000-0000-4000-8000-000000000004', 'Two', NULL, 9, 1, 2, NULL),
		('10000000-0000-4000-8000-000000000010', 'episode', '10000000-0000-4000-8000-000000000007', 'Two', NULL, 10, 1, 2, now()),
		('10000000-0000-4000-8000-000000000092', 'film', NULL, 'Ångström', 2001, 11, NULL, NULL, NULL),
		('10000000-0000-4000-8000-000000000012', 'film', NULL, 'Gone', 2001, 12, NULL, NULL, now())`)
	deploy.serve()
	deploy.signIn()

	checkLetters(t, deploy, "films", "asc", []group{{"A", []string{"Ångström"}}, {"M", []string{"Mellow"}}, {"Z", []string{"The Zephyr"}}})
	checkLetters(t, deploy, "shows", "asc", []group{{"D", []string{"Delta"}}, {"E", []string{"The Echo"}}})
	if got := names(deploy.all("films", "added", "asc", 0)); !slices.Equal(got, []string{"The Zephyr", "Mellow", "Ångström"}) {
		t.Errorf("films in the order added: %q", got)
	}
	if got := names(deploy.all("shows", "added", "desc", 0)); !slices.Equal(got, []string{"The Echo", "Delta"}) {
		t.Errorf("shows newest first: %q, want The Echo then Delta", got)
	}
}

// applyMigrationsBefore sets the database up as the release before the one that
// holds the migration numbered stop did.
func applyMigrationsBefore(t *testing.T, database servertest.Database, stop string) {
	t.Helper()
	ctx := context.Background()
	host, port := servertest.PostgresAddress(t)
	conn, err := pgx.Connect(ctx, fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable", database.User, database.Password, host, port, database.Name))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	paths, err := filepath.Glob(filepath.Join("..", "db", "migrations", "*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(paths)
	for index, path := range paths {
		if filepath.Base(path) >= stop {
			return
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Exec(ctx, string(body)); err != nil {
			t.Fatalf("apply %s: %v", path, err)
		}
		if _, err := conn.Exec(ctx, "UPDATE jellyscale_schema SET revision = $1", index+1); err != nil {
			t.Fatal(err)
		}
	}
}

// waitingBehind counts the sessions waiting for the holder, directly or behind
// one that is.
const waitingBehind = `WITH RECURSIVE behind AS (
		SELECT pid FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid))
		UNION SELECT waiting.pid FROM pg_stat_activity waiting JOIN behind ON behind.pid = ANY(pg_blocking_pids(waiting.pid))
	) SELECT count(*) FROM behind`

// When the sort rules change, a migration empties the sort facts. Every starting
// api replica fills them all before it is ready, and does not overwrite a title
// renamed while it was filling.
func TestEveryReplicaFillsSortFactsBeforeItIsReady(t *testing.T) {
	deploy := started(t)
	const count = 520 // More than one batch of the fill.
	var want []string
	for number := 1; number <= count; number++ {
		name := fmt.Sprintf("Mill %04d", number)
		deploy.put(name + " (2001).mkv")
		want = append(want, name)
	}
	deploy.scan()
	deploy.worker.Kill()
	deploy.api.Kill()
	runSQL(deploy, "UPDATE items SET sort_name = NULL, sort_group = NULL")
	// A scan renames one title while the replicas fill.
	holder, release := deploy.holdRow(`UPDATE items SET name = 'Zulu', sort_name = 'zulu', sort_group = 'Z' WHERE name = 'Mill 0007'`)

	config := servertest.ConfigFile(t, servertest.WithSetting(t, deploy.lines, "listen", "127.0.0.1:0"))
	var replicas []*servertest.Process
	var addresses []string
	for range 2 {
		replica := servertest.Start(t, deploy.env, "api", "--config", config)
		addresses = append(addresses, "http://"+replica.Await(t, "the listening line", servertest.ListenedLine)[1])
		replicas = append(replicas, replica)
	}
	servertest.WaitUntil(t, "both replicas waiting for the held title", func() bool {
		for _, replica := range replicas {
			if strings.Contains(replica.Out().String(), servertest.ReadyLine) {
				t.Fatalf("a replica said it was ready with sort facts still to fill:\n%s", replica.Out().String())
			}
		}
		return servertest.CountRows(t, deploy.db.Name, waitingBehind, holder) == 2
	})
	for _, address := range addresses {
		got := getAt(t, address, deploy.credential, "/api/v1/films")
		if got.status != http.StatusServiceUnavailable {
			t.Errorf("a replica still filling answered %d %s, want unavailable", got.status, got.body)
		}
	}
	release()

	want = slices.DeleteFunc(want, func(name string) bool { return name == "Mill 0007" })
	for index, replica := range replicas {
		replica.Await(t, "the ready line", servertest.Text(servertest.ReadyLine))
		deploy.base = addresses[index]
		checkLetters(t, deploy, "films", "asc", []group{{"M", want}, {"Z", []string{"Zulu"}}})
	}
	jumped := deploy.page("films", url.Values{"limit": {"1"}, "from": {deploy.letters("films", "asc")[0].From}})
	if got := names(jumped.entries); !slices.Equal(got, []string{"Mill 0001"}) {
		t.Errorf("the jump to M gives %q", got)
	}
}

// storedBeside is a track of a file beside a film as the earlier reader stored
// it, and what it must be listed as.
type storedBeside struct {
	kind, codec, file, language, title string
	wantLanguage, wantTitle            string
}

// Films already read give every track the language and name a read gives now,
// as soon as the upgraded api is ready, with no scan or worker, and every track
// keeps its identity. The stored values are those the earlier reader left.
func TestAlreadyReadFilmsGiveCanonicalTrackLanguagesAfterTheUpgrade(t *testing.T) {
	deploy := newDeployment(t)
	applyMigrationsBefore(t, deploy.db, trackLanguagesMigration(t))
	const (
		itemID   = "20000000-0000-4000-8000-000000000001"
		sourceID = "20000000-0000-4000-8000-000000000002"
		videoID  = "20000000-0000-4000-8000-000000000003"
	)

	// What the film's own tracks say: the earlier reader stored it as written.
	inside := []struct{ stored, want string }{
		{"ENG", "eng"}, {"fre", "fra"}, {"ger\t\n", "deu"}, {"English", "eng"}, {"French", "fra"},
		{"en-UK", "eng-GB"}, {"en-GB-oxendict", "eng-GB"}, {"zht", "<null>"}, {"xxx", "<null>"},
		{"qaa", "<null>"}, {"sh", "srp-Latn"}, {"tgl", "fil"},
	}
	// The files beside it, with the language and title the earlier reader stored.
	beside := []storedBeside{
		{"subtitle", "subrip", "zh-Hant.srt", "", "zh-Hant", "zho-Hant", ""},
		{"subtitle", "subrip", "zh-Hans.srt", "", "zh-Hans", "zho-Hans", ""},
		{"subtitle", "subrip", "es-419.srt", "", "es-419", "spa-419", ""},
		{"subtitle", "subrip", "por-BR.srt", "", "por-BR", "por-BR", ""},
		{"subtitle", "subrip", "pt-BR.srt", "pt-br", "", "por-BR", ""},
		{"subtitle", "subrip", "scc.srt", "", "scc", "srp", ""},
		{"subtitle", "subrip", "mo.srt", "ron", "", "ron-MD", ""},
		{"subtitle", "subrip", "und.srt", "und", "", "<null>", ""},
		{"subtitle", "subrip", "en-sdh.srt", "", "en-sdh", "<null>", "en-sdh"},
		{"subtitle", "dvd_subtitle", "multi.idx", "de", "multi", "deu", "multi"},
		{"audio", "ac3", "fr.mka", "qaa", "", "fra", ""},
		{"audio", "ac3", "zh-Hant.ac3", "", "zh-Hant", "zho-Hant", ""},
		{"audio", "ac3", "mo.ac3", "ron", "", "ron-MD", ""},
		{"audio", "ac3", "en.Directors Cut.ac3", "ger", "Directors Cut", "deu", "Directors Cut"},
		{"audio", "ac3", "scc.mka", "eng", "Its own title", "eng", "Its own title"},
	}

	var tracks, want []string
	for index, track := range inside {
		tracks = append(tracks, fmt.Sprintf(`{"index":%d,"kind":"audio","codec":"aac","language":%s}`, index+1, quoted(t, track.stored)))
		want = append(want, fmt.Sprintf("%s.%d|%s|", videoID, index, track.want))
	}
	runSQL(deploy, fmt.Sprintf(`
		INSERT INTO items (id, kind, name, year, name_key, sort_name, sort_group, created, added_order)
		VALUES ('%[1]s', 'film', 'Harbour', 2005, 'film|harbour|2005|', 'harbour', 'H', 1, 1);
		INSERT INTO media_sources (id, item_id, location, store_key, size, object_etag, content_identity, read_key, state, seen_token, next_index, seen)
		VALUES ('%[2]s', '%[1]s', 'films', 'Harbour (2005).mkv', 1000, 'etag-1', 'cid-1', 'film|harbour|2005|', 'present', 'etag-1', 1100, true);
		INSERT INTO readings (id, kind, content_identity, fingerprint, media_source_id, token, track_list_id, state, reader, claimed_reader, container, length_ms, start_ms, tracks, chapters)
		VALUES ('%[3]s', 'video', 'cid-1', 'fp-1', '%[2]s', 'etag-1', '%[3]s', 'read', 1, 1, 'mkv', 2000, 0,
			'{"picture":{"index":0,"codec":"h264","width":320,"height":180},"tracks":[%[4]s],"attachments":[]}', '[]');
		UPDATE media_sources SET reading_id = '%[3]s', checked_token = 'etag-1' WHERE id = '%[2]s';`,
		itemID, sourceID, videoID, strings.Join(tracks, ",")))
	// Listed in file name order.
	slices.SortFunc(beside, func(first, second storedBeside) int {
		return strings.Compare(strings.ToLower(first.file), strings.ToLower(second.file))
	})
	for number, file := range beside {
		readingID := fmt.Sprintf("20000000-0000-4000-8000-%012d", 100+number)
		key := "Harbour (2005)." + file.file
		runSQL(deploy, fmt.Sprintf(`
			INSERT INTO readings (id, kind, media_source_id, token, track_list_id, state, reader, claimed_reader, tracks)
			VALUES ('%[1]s', '%[2]s', '%[3]s', '%[4]d', '%[1]s', 'read', 1, 1,
				jsonb_build_object('tracks', jsonb_build_array(jsonb_build_object('index', 0, 'kind', '%[2]s', 'codec', '%[5]s',
					'language', %[6]s::text, 'title', %[7]s::text, 'beside', true, 'key', %[8]s::text)), 'attachments', '[]'::jsonb));
			INSERT INTO side_files (media_source_id, key, reading_id, checked_token, seen_token, numbers)
			VALUES ('%[3]s', %[8]s, '%[1]s', 'e', 'e', ARRAY[%[9]d]);`,
			readingID, file.kind, sourceID, number, file.codec, literal(file.language), literal(file.title), literal(key), 1025+number))
		want = append(want, fmt.Sprintf("%s.0|%s|%s", readingID, file.wantLanguage, file.wantTitle))
	}

	// Only the upgraded api: no worker, no scan.
	deploy.serve()
	deploy.signIn()

	var got []string
	for _, track := range objects(t, objects(t, deploy.details(itemID), "versions")[0], "tracks") {
		language, ok := track["language"].(string)
		if !ok {
			language = "<null>"
		}
		title, _ := track["title"].(string)
		got = append(got, fmt.Sprintf("%s|%s|%s", track["id"], language, title))
	}
	if !slices.Equal(got, want) {
		t.Errorf("upgraded tracks:\n got %q\nwant %q", got, want)
	}
}

// A worker converts what is stored before it is ready, so that no reread of its
// own is compared with the old form.
func TestAWorkerConvertsStoredTrackLanguagesBeforeItIsReady(t *testing.T) {
	deploy := newDeployment(t)
	applyMigrationsBefore(t, deploy.db, trackLanguagesMigration(t))
	runSQL(deploy, `INSERT INTO readings (id, kind, token, state, tracks) VALUES (gen_random_uuid(), 'video', 'e', 'read',
		'{"tracks":[{"index":1,"kind":"audio","codec":"aac","language":"ger"}],"attachments":[]}')`)

	worker := servertest.Start(t, deploy.env, "worker", "--config", servertest.ConfigFile(t, deploy.lines))
	worker.Await(t, "the ready line", servertest.Text("Ready: jellyscale worker."))

	if got := servertest.CountRows(t, deploy.db.Name, `SELECT count(*) FROM readings WHERE tracks -> 'tracks' -> 0 ->> 'language' = 'deu'`); got != 1 {
		t.Errorf("%d readings hold the converted language when the worker is ready, want 1", got)
	}
}

func trackLanguagesMigration(t *testing.T) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join("..", "db", "migrations", "*_track_languages.sql"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("expected one *_track_languages.sql migration, found %v (%v)", matches, err)
	}
	return filepath.Base(matches[0])
}

// literal is a text as SQL writes it.
func literal(text string) string { return "'" + strings.ReplaceAll(text, "'", "''") + "'" }

func quoted(t *testing.T, text string) string {
	t.Helper()
	encoded, err := json.Marshal(text)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
