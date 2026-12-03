//go:build integration

package finding_test

import (
	"context"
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
