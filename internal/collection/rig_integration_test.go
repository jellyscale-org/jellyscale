//go:build integration

// Package collection_test checks what the scan makes of a deployment's films,
// through the worker role and the scan commands, as an operator runs them.
package collection_test

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// waitBound only ends a wait that never comes. A right build finishes a scan of
// these fixtures in well under a second.
const waitBound = 60 * time.Second

// objectStore is one S3-compatible target the integration tier started.
type objectStore struct {
	endpoint, bucket, region, key, secret string
}

// objectStoreNamed returns the target the integration tier started under name.
func objectStoreNamed(t *testing.T, name string) objectStore {
	t.Helper()
	for _, entry := range testenv.S3(t) {
		started, uri, _ := strings.Cut(entry, "=")
		if started != name {
			continue
		}
		parsed, err := url.Parse(uri)
		if err != nil {
			t.Fatal(err)
		}
		query := parsed.Query()
		return objectStore{
			endpoint: query.Get("endpoint"), bucket: parsed.Host, region: cmp.Or(query.Get("region"), "seaweed"),
			key: query.Get("key"), secret: query.Get("secret"),
		}
	}
	t.Fatalf("the integration tier started no object store called %s", name)
	return objectStore{}
}

// rig is one deployment a check runs: its database, its locations and the
// configuration every role reads.
type rig struct {
	t      *testing.T
	db     servertest.Database
	lines  []string // The configuration: the database's lines first.
	creds  []string // The environment of the object-storage locations.
	places map[string]place
}

// place is a location a check writes through its store.
type place struct {
	remote store.Store
	folder string // A disk location's folder; empty for object storage.
}

// newRig makes a database for a deployment, and declares the made location, a
// folder of its own.
func newRig(t *testing.T) *rig {
	t.Helper()
	db := servertest.NewDatabase(t)
	deploy := &rig{t: t, db: db, lines: servertest.Settings(t, db, "127.0.0.1:0"), places: map[string]place{}}
	deploy.disk("made")
	deploy.lines = append(deploy.lines, "made.location = made")
	return deploy
}

// disk declares a location called name, a folder of its own on disk.
func (deploy *rig) disk(name string) place {
	folder := deploy.t.TempDir()
	placed := place{remote: store.NewPosix(folder), folder: folder}
	deploy.places[name] = placed
	deploy.lines = append(deploy.lines, "location."+name+".kind = disk", "location."+name+".path = "+folder)
	return placed
}

// objects declares a location called name, under a prefix of the object store
// called started. The check empties the prefix when it ends.
func (deploy *rig) objects(name, started string) place {
	deploy.t.Helper()
	return deploy.objectsUnder(name, started, "")
}

// objectsUnder is objects with the location's prefix inside parent, which is
// empty or ends in a slash.
func (deploy *rig) objectsUnder(name, started, parent string) place {
	deploy.t.Helper()
	target := objectStoreNamed(deploy.t, started)
	prefix := parent + "films-" + servertest.RandomHex(deploy.t, 6)
	remote, err := store.NewS3(store.S3Location{
		Name: name, Endpoint: target.endpoint, Bucket: target.bucket, Region: target.region,
		Prefix: prefix, AccessKeyID: target.key, SecretAccessKey: target.secret,
	})
	if err != nil {
		deploy.t.Fatal(err)
	}
	deploy.t.Cleanup(func() { emptyPrefix(deploy.t, remote) })
	placed := place{remote: remote}
	deploy.places[name] = placed
	upper := strings.ToUpper(name)
	deploy.lines = append(deploy.lines,
		"location."+name+".kind = s3",
		"location."+name+".endpoint = "+target.endpoint,
		"location."+name+".bucket = "+target.bucket,
		"location."+name+".region = "+target.region,
		"location."+name+".prefix = "+prefix,
	)
	deploy.creds = append(deploy.creds,
		"JELLYSCALE_LOCATION_"+upper+"_ACCESS_KEY_ID="+target.key,
		"JELLYSCALE_LOCATION_"+upper+"_SECRET_ACCESS_KEY="+target.secret,
	)
	return placed
}

// undeclare takes a location out of the configuration. Its files stay where they are.
func (deploy *rig) undeclare(name string) {
	deploy.t.Helper()
	var kept []string
	for _, line := range deploy.lines {
		if !strings.HasPrefix(line, "location."+name+".") {
			kept = append(kept, line)
		}
	}
	deploy.lines = kept
	delete(deploy.places, name)
}

// setMade names the location for what the server makes, in place of the line that did.
func (deploy *rig) setMade(name string) {
	for index, line := range deploy.lines {
		if strings.HasPrefix(line, "made.location = ") {
			deploy.lines[index] = "made.location = " + name
		}
	}
}

// emptyPrefix removes every object a check left under its prefix.
func emptyPrefix(t *testing.T, remote store.Store) {
	t.Helper()
	ctx := context.Background()
	objects, _, err := remote.List(ctx, "")
	if err != nil {
		t.Errorf("list the objects a check left: %v", err)
		return
	}
	for _, object := range objects {
		if err := remote.Delete(ctx, object.Key); err != nil {
			t.Errorf("delete a fixture: %v", err)
		}
	}
}

// config writes the configuration the roles read, from the rig's lines.
func (deploy *rig) config() string { return servertest.ConfigFile(deploy.t, deploy.lines) }

// env is the environment a role runs in: the database's password and the
// object-storage locations' pairs.
func (deploy *rig) env() []string { return servertest.Env(deploy.db.Password, deploy.creds...) }

// migrate starts the api role once, so that the database holds the schema before
// a scan command runs.
func (deploy *rig) migrate() {
	deploy.t.Helper()
	process, _ := servertest.Serve(deploy.t, deploy.env(), deploy.config())
	process.Kill()
	servertest.NoPictureJobs(deploy.t, deploy.db.Name)
}

// worker starts the worker role and waits until it says it is ready.
func (deploy *rig) worker() *servertest.Process {
	deploy.t.Helper()
	process := servertest.Start(deploy.t, deploy.env(), "worker", "--config", deploy.config())
	process.Await(deploy.t, "the ready line", servertest.Text("Ready: jellyscale worker."))
	return process
}

// run runs a jellyscale command with args, and returns its status and everything it printed.
func (deploy *rig) run(args ...string) (int, string) {
	process := servertest.Start(deploy.t, deploy.env(), args...)
	return process.ExitCode(deploy.t), process.Out().String()
}

// request asks the scan command for a scan, with each name as a location that is gone.
func (deploy *rig) request(gone ...string) (int, string) {
	args := []string{"scan", "request", "--config", deploy.config()}
	for _, name := range gone {
		args = append(args, "--gone", name)
	}
	return deploy.run(args...)
}

// report returns the lines of the scan report, which every scan writes once it has finished.
func (deploy *rig) report() []string {
	deploy.t.Helper()
	code, out := deploy.run("scan", "report", "--config", deploy.config())
	if code != 0 {
		deploy.t.Fatalf("scan report exited %d:\n%s", code, out)
	}
	return strings.Split(strings.TrimRight(out, "\n"), "\n")
}

// finishLine is the line a worker writes when it has finished a scan.
var finishLine = regexp.MustCompile(`(?m)^Scan \S+ finished: `)

// scanIDPattern extracts the queued scan ID printed by scan request.
var scanIDPattern = regexp.MustCompile(`(?m)^Scan ([0-9]+) is waiting to run since `)

// finished counts the scans a worker has finished, as its own output says.
func finished(process *servertest.Process) int {
	return len(finishLine.FindAllString(process.Out().String(), -1))
}

// awaitFinished waits until the worker has finished n scans.
func (deploy *rig) awaitFinished(process *servertest.Process, n int) {
	deploy.t.Helper()
	deadline := time.Now().Add(waitBound)
	for finished(process) < n {
		if time.Now().After(deadline) {
			deploy.t.Fatalf("the worker did not finish %d scans within %v; its output:\n%s", n, waitBound, process.Out().String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// requestScan queues a scan with gone confirmed gone and returns its scan ID.
func (deploy *rig) requestScan(gone ...string) int64 {
	deploy.t.Helper()
	code, out := deploy.request(gone...)
	if code != 0 {
		deploy.t.Fatalf("scan request exited %d:\n%s", code, out)
	}
	found := scanIDPattern.FindStringSubmatch(out)
	if found == nil {
		deploy.t.Fatalf("scan request printed no scan ID:\n%s", out)
	}
	id, err := strconv.ParseInt(found[1], 10, 64)
	if err != nil {
		deploy.t.Fatalf("parse scan ID %q: %v", found[1], err)
	}
	return id
}

// awaitScan waits until the scan with id has finished, failing early if it stopped.
func (deploy *rig) awaitScan(process *servertest.Process, id int64) {
	deploy.t.Helper()
	done := regexp.MustCompile(fmt.Sprintf(`(?m)^Scan %d finished: `, id))
	deadline := time.Now().Add(waitBound)
	for {
		if done.MatchString(process.Out().String()) {
			return
		}
		var state string
		conn := servertest.Connect(deploy.t, deploy.db.Name)
		err := conn.QueryRow(context.Background(), "SELECT state FROM scans WHERE id = $1", id).Scan(&state)
		_ = conn.Close(context.Background())
		if err == nil && state == "finished" {
			return
		}
		if err == nil && state == "stopped" {
			deploy.t.Fatalf("scan %d stopped; worker output:\n%s", id, process.Out().String())
		}
		if time.Now().After(deadline) {
			deploy.t.Fatalf("scan %d did not finish within %v (last state %q); worker output:\n%s", id, waitBound, state, process.Out().String())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// reportNotes returns the stored report lines for scan id.
func (deploy *rig) reportNotes(id int64) []string {
	deploy.t.Helper()
	conn := servertest.Connect(deploy.t, deploy.db.Name)
	defer conn.Close(context.Background())
	rows, err := conn.Query(context.Background(), "SELECT line FROM scan_notes WHERE scan_id = $1 ORDER BY id", id)
	if err != nil {
		deploy.t.Fatalf("read notes of scan %d: %v", id, err)
	}
	lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		deploy.t.Fatalf("collect notes of scan %d: %v", id, err)
	}
	return lines
}

// scan asks for a scan and waits until that exact scan finishes.
func (deploy *rig) scan(process *servertest.Process, gone ...string) {
	deploy.t.Helper()
	deploy.awaitScan(process, deploy.requestScan(gone...))
}

// put writes content under key in the location called name.
func (deploy *rig) put(name, key string, content []byte) {
	deploy.t.Helper()
	if err := deploy.places[name].remote.Put(context.Background(), key, bytes.NewReader(content)); err != nil {
		deploy.t.Fatalf("put %s in %s: %v", key, name, err)
	}
}

// remove deletes key from the location called name.
func (deploy *rig) remove(name, key string) {
	deploy.t.Helper()
	if err := deploy.places[name].remote.Delete(context.Background(), key); err != nil {
		deploy.t.Fatalf("delete %s from %s: %v", key, name, err)
	}
}

// copyKey copies key to newKey, in the same location or another, and keeps the original.
func (deploy *rig) copyKey(from, key, to, newKey string) {
	deploy.t.Helper()
	reader, _, err := deploy.places[from].remote.Open(context.Background(), key, 0, "")
	if err != nil {
		deploy.t.Fatalf("open %s in %s: %v", key, from, err)
	}
	defer reader.Close()
	body, err := io.ReadAll(reader)
	if err != nil {
		deploy.t.Fatalf("read %s in %s: %v", key, from, err)
	}
	deploy.put(to, newKey, body)
}

// rename gives a file a new key in its location, as a copy then a removal.
func (deploy *rig) rename(name, key, newKey string) {
	deploy.t.Helper()
	deploy.copyKey(name, key, name, newKey)
	deploy.remove(name, key)
}

// content is size bytes that depend on seed alone: two seeds are two films.
func content(seed string, size int) []byte {
	var out []byte
	for counter := 0; len(out) < size; counter++ {
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%d", seed, counter)))
		out = append(out, sum[:]...)
	}
	return out[:size]
}

// blank is size zero bytes: a file with no content identity.
func blank(size int) []byte { return make([]byte, size) }

// titleRow is one title as the scan wrote it. A number that is absent reads -1,
// and a link that is absent reads "".
type titleRow struct {
	ID          string `db:"id"`
	Kind        string `db:"kind"`
	Name        string `db:"name"`
	Label       string `db:"label"`
	Year        int    `db:"year"`
	Season      int    `db:"season"`
	Episode     int    `db:"episode"`
	EpisodeLast int    `db:"episode_last"`
	TMDB        string `db:"tmdb_id"`
	IMDb        string `db:"imdb_id"`
	Parent      string `db:"parent_id"`
	LinkedTo    string `db:"linked_to"`
	MergedInto  string `db:"merged_into"`
	Hidden      bool   `db:"hidden"`
}

const titlesSQL = `SELECT id::text AS id, kind, name, COALESCE(label, '') AS label,
	COALESCE(year, -1) AS year, COALESCE(season, -1) AS season, COALESCE(episode, -1) AS episode,
	COALESCE(episode_last, -1) AS episode_last, COALESCE(tmdb_id, '') AS tmdb_id, COALESCE(imdb_id, '') AS imdb_id,
	COALESCE(parent_id::text, '') AS parent_id, COALESCE(linked_to::text, '') AS linked_to,
	COALESCE(merged_into::text, '') AS merged_into, hidden_since IS NOT NULL AS hidden
	FROM items ORDER BY id`

// fileRow is one stored file of a title: a version, or a copy of one.
type fileRow struct {
	ItemID   string `db:"item_id"`
	Location string `db:"location"`
	Key      string `db:"store_key"`
	ETag     string `db:"object_etag"`
	Size     int64  `db:"size"`
	State    string `db:"state"`
	Identity string `db:"content_identity"`
}

const filesSQL = `SELECT item_id::text AS item_id, location, store_key, object_etag, size, state,
	COALESCE(content_identity, '') AS content_identity FROM media_sources ORDER BY location, store_key`

// rowsOf reads the rows of a query on the check's database, one T each.
func rowsOf[T any](t *testing.T, database, sql string) []T {
	t.Helper()
	conn := servertest.Connect(t, database)
	defer conn.Close(context.Background())
	rows, err := conn.Query(context.Background(), sql)
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByName[T])
	if err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
	return found
}

// titles returns every title the scan wrote, hidden and merged ones included.
func (deploy *rig) titles() []titleRow { return rowsOf[titleRow](deploy.t, deploy.db.Name, titlesSQL) }

// files returns every stored file row.
func (deploy *rig) files() []fileRow { return rowsOf[fileRow](deploy.t, deploy.db.Name, filesSQL) }

// listed is a title every list shows: not hidden, and not joined into another.
func listed(titles []titleRow) []titleRow {
	var out []titleRow
	for _, row := range titles {
		if !row.Hidden && row.MergedInto == "" {
			out = append(out, row)
		}
	}
	return out
}

// diskLines are the lines that declare a disk location called name at folder.
func diskLines(name, folder string) []string {
	return []string{"location." + name + ".kind = disk", "location." + name + ".path = " + folder}
}

// diff returns the lines of want that got lacks, and the lines of got that want lacks.
func diff(want, got []string) (missing, extra []string) {
	for _, line := range want {
		if !slices.Contains(got, line) {
			missing = append(missing, line)
		}
	}
	for _, line := range got {
		if !slices.Contains(want, line) {
			extra = append(extra, line)
		}
	}
	return missing, extra
}
