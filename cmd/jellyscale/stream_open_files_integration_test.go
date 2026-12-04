//go:build integration

package main_test

import (
	"regexp"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// The stream role refuses to start when its hard open-file limit is below
// 4,096, and says so in fixed words; a soft limit below it is no reason to
// refuse, since the role may raise it to the hard limit itself.
func TestStreamRefusesToStartWithFewerThan4096OpenFiles(t *testing.T) {
	db := servertest.NewDatabase(t)
	// The api role brings the database to the current migrations.
	servertest.StartServing(t, db)
	lines := append(servertest.Settings(t, db, "127.0.0.1:0"),
		"location.films.kind = disk", "location.films.path = "+t.TempDir(),
		"location.made.kind = disk", "location.made.path = "+t.TempDir(), "made.location = made")
	config := servertest.ConfigFile(t, lines)
	env := servertest.Env(db.Password)

	low := servertest.StartUnder(t, env, []string{"prlimit", "--nofile=1024:1024", "--"}, "stream", "--config", config)
	const want = "Not started: the open-file limit is 1024; jellyscale stream needs 4,096."
	said := low.Await(t, "the stream role's ready or refusal line", regexp.MustCompile(`Ready: jellyscale stream\.|Not started: [^\n]*`))[0]
	if said != want {
		t.Errorf("with a hard open-file limit of 1024 the stream role said %q, want %q; its output:\n%s", said, want, low.Out().String())
		low.Kill()
	}
	if code := low.ExitCode(t); code == 0 {
		t.Error("the stream role exited 0 with a hard open-file limit of 1024")
	}

	enough := servertest.StartUnder(t, env, []string{"prlimit", "--nofile=1024:4096", "--"}, "stream", "--config", config)
	enough.Await(t, "the stream ready line with a hard limit of 4,096", servertest.Text("Ready: jellyscale stream."))
}
