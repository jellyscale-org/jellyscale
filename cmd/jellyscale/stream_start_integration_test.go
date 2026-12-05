//go:build integration

package main

import (
	"strings"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// The stream role keeps a file or a connection open for each poster and film it
// sends, so it refuses to start where it may not open 4,096 at once. Go raises
// the soft limit to the hard one, so only the hard limit counts.
func TestStreamStartsOnlyWithAHardOpenFileLimitOf4096(t *testing.T) {
	db := servertest.NewDatabase(t)
	lines := append(servertest.Settings(t, db, "127.0.0.1:0"),
		"location.films.kind = disk", "location.films.path = "+t.TempDir(),
		"location.made.kind = disk", "location.made.path = "+t.TempDir(), "made.location = made")
	config := servertest.ConfigFile(t, lines)
	env := servertest.Env(db.Password)

	refused := servertest.StartUnder(t, env, []string{"prlimit", "--nofile=1024:1024"}, "stream", "--config", config)
	if code := refused.ExitCode(t); code == 0 {
		t.Errorf("stream started under a hard open-file limit of 1024:\n%s", refused.Out())
	}
	want := "Not started: the open-file limit is 1024; jellyscale stream needs 4,096."
	if !strings.Contains(refused.Out().String(), want) {
		t.Errorf("stream did not say %q:\n%s", want, refused.Out())
	}

	started := servertest.StartUnder(t, env, []string{"prlimit", "--nofile=1024:4096"}, "stream", "--config", config)
	started.Await(t, "the stream ready line", servertest.Text("Ready: jellyscale stream"))
}
