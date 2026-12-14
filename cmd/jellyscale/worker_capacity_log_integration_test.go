//go:build integration

package main_test

import (
	"regexp"
	"testing"

	"jellyscale/internal/testenv/servertest"
)

// The worker's start line is where an operator always reads its capacity
// (/metrics serves it only where metricsListen is set), and no setting caps
// cores today, so a real worker says its figure came from the processors it
// may use.
var workerCapacityLine = regexp.MustCompile(`"msg":"transcode capacity".*"source":"assumed".*"processors":[0-9]+`)

func TestAWorkerSaysItsCapacityAtStart(t *testing.T) {
	database := servertest.NewDatabase(t)
	lines := servertest.Settings(t, database, "127.0.0.1:0")
	lines = append(lines, "made.location = made", "location.made.kind = disk", "location.made.path = "+t.TempDir(),
		"location.films.kind = disk", "location.films.path = "+t.TempDir())
	worker := servertest.Start(t, servertest.Env(database.Password), "worker", "--config", servertest.ConfigFile(t, lines))
	worker.Await(t, "the capacity line", workerCapacityLine)
}
