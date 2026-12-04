//go:build integration

package finding_test

// What the checks of a title's details share: real synthetic films, and the
// answers read as an app reads them.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/testenv/servertest"
)

func writeFile(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// made is what ffmpeg writes with args, into a file with the extension.
func made(t *testing.T, extension string, args ...string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "made"+extension)
	full := append([]string{"-nostdin", "-v", "error", "-y"}, args...)
	if output, err := exec.Command("ffmpeg", append(full, out)...).CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v: %v: %s", args, err, output)
	}
	return readFile(t, out)
}

// clip is a short film with a picture and one sound track. Two colors are two films.
func clip(t *testing.T, color string) []byte {
	t.Helper()
	return made(t, ".mkv", "-f", "lavfi", "-i", "color=c="+color+":size=320x180:rate=24:duration=2",
		"-f", "lavfi", "-i", "sine=duration=2", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac")
}

// putContent writes a file of the films with the content given.
func (deploy *deployment) putContent(key string, content []byte) {
	deploy.t.Helper()
	path := filepath.Join(deploy.films, key)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		deploy.t.Fatal(err)
	}
	writeFile(deploy.t, path, content)
}

// titleID is the id the list of a kind gives the one title with the name and label.
func (deploy *deployment) titleID(kind, name, label string) string {
	deploy.t.Helper()
	var found []string
	for _, entry := range deploy.all(kind, "name", "asc", 0) {
		got, _ := entry["label"].(string)
		if entry["name"] == name && got == label {
			id, _ := entry["id"].(string)
			found = append(found, id)
		}
	}
	if len(found) != 1 || found[0] == "" {
		deploy.t.Fatalf("the %s list has %d titles named %q %q, want one", kind, len(found), name, label)
	}
	return found[0]
}

// details are a title's details.
func (deploy *deployment) details(id string) map[string]any {
	deploy.t.Helper()
	var body map[string]any
	deploy.decode("/api/v1/titles/"+id, &body)
	return body
}

// collectionTrackIDs are the track identities Collection gives each version of a
// title, in its order.
func (deploy *deployment) collectionTrackIDs(title string) map[string][]string {
	deploy.t.Helper()
	ctx := context.Background()
	host, port := servertest.PostgresAddress(deploy.t)
	pool, err := pgxpool.New(ctx, fmt.Sprintf("postgres://%s:%s@%s:%d/%s?sslmode=disable",
		deploy.db.User, deploy.db.Password, host, port, deploy.db.Name))
	if err != nil {
		deploy.t.Fatal(err)
	}
	defer pool.Close()
	versions, err := collection.Versions(ctx, pool, title)
	if err != nil {
		deploy.t.Fatal(err)
	}
	ids := map[string][]string{}
	for _, version := range versions {
		for _, track := range version.Tracks {
			ids[version.ID] = append(ids[version.ID], track.ID)
		}
	}
	return ids
}

// objects reads a field that holds a list of objects, empty or not.
func objects(t *testing.T, holder map[string]any, field string) []map[string]any {
	t.Helper()
	list, isList := holder[field].([]any)
	if !isList {
		t.Fatalf("%s is %v, want a list, in %v", field, holder[field], holder)
	}
	out := []map[string]any{}
	for _, each := range list {
		object, isObject := each.(map[string]any)
		if !isObject {
			t.Fatalf("%s holds %v, want objects", field, each)
		}
		out = append(out, object)
	}
	return out
}

// asJSON writes a value with its keys sorted, to compare and to show.
func asJSON(t *testing.T, value any) string {
	t.Helper()
	body, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// same compares an answer, or a part of one, with the JSON wanted: every key and
// value, and no other.
func same(t *testing.T, what string, got any, want string) {
	t.Helper()
	var parsed any
	if err := json.Unmarshal([]byte(want), &parsed); err != nil {
		t.Fatalf("%s: the wanted JSON %s: %v", what, want, err)
	}
	if gotJSON, wantJSON := asJSON(t, got), asJSON(t, parsed); gotJSON != wantJSON {
		t.Errorf("%s:\n got %s\nwant %s", what, gotJSON, wantJSON)
	}
}

func keysOf(object map[string]any) []string {
	var keys []string
	for key := range object {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// wantRefused fails unless the answer is the refusal, with its status and action.
func wantRefused(t *testing.T, what string, got answer, status int, reason, action string) {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(got.body, &body); err != nil || got.status != status {
		t.Errorf("%s: %d %s, want %d %s", what, got.status, got.body, status, reason)
		return
	}
	same(t, what, body, `{"service":"jellyscale","reason":"`+reason+`","action":"`+action+`"}`)
}

func (deploy *deployment) wantNotFound(what, id string) {
	deploy.t.Helper()
	wantRefused(deploy.t, what, deploy.get("/api/v1/titles/"+id), http.StatusNotFound, "title-not-found", "reload")
}
