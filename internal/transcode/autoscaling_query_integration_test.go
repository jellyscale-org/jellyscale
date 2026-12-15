//go:build integration

package transcode

import (
	"context"
	"os"
	"strings"
	"testing"

	"jellyscale/internal/dbtest"
)

// scaleQuery is the folded query of the optional KEDA component. Reading the
// example keeps one definition of the signal: a query that stops counting
// running jobs fails the test below.
func scaleQuery(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/kustomize/components/autoscaling/scaledobject.yaml")
	if err != nil {
		t.Fatalf("read the autoscaling example: %v", err)
	}
	lines := strings.Split(string(raw), "\n")
	start := 0
	for index, line := range lines {
		if strings.TrimSpace(line) == "query: >-" {
			start = index + 1
			break
		}
	}
	if start == 0 {
		t.Fatal("the autoscaling example has no query")
	}
	var parts []string
	for _, line := range lines[start:] {
		if !strings.HasPrefix(line, "          ") {
			break
		}
		parts = append(parts, strings.TrimSpace(line))
	}
	if len(parts) == 0 {
		t.Fatal("the autoscaling example's query is empty")
	}
	return strings.Join(parts, " ")
}

// Scale-down must not take a worker that running, admitted jobs occupy. Three
// busy workers with no unmet demand ask for at least three replicas; with their
// jobs gone the same workers go back to the two warm replicas.
func TestTheScalingQueryKeepsBusyWorkers(t *testing.T) {
	pool, err := dbtest.OpenDSN(context.Background(), ownDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	ctx := context.Background()
	exec := func(sql string) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	workersWanted := func() int {
		t.Helper()
		var got float64
		if err := pool.QueryRow(ctx, scaleQuery(t)).Scan(&got); err != nil {
			t.Fatalf("the autoscaling query: %v", err)
		}
		return int(got)
	}

	exec(`TRUNCATE transcode_jobs, transcode_nodes, playbacks, transcode_viewers, spec_generations, playback_failures`)
	exec(`INSERT INTO transcode_nodes (id, cores) VALUES ('a', 4), ('b', 4), ('c', 4)`)
	exec(`INSERT INTO transcode_jobs (spec_hash, spec, owner, start_segment, next_segment, state, worker, lease_expires_at, cost)
		VALUES ('a', '{}', 'a', 0, 0, 'running', 'a', now() + interval '1 hour', 3),
		       ('b', '{}', 'b', 0, 0, 'running', 'b', now() + interval '1 hour', 3),
		       ('c', '{}', 'c', 0, 0, 'running', 'c', now() + interval '1 hour', 2)`)
	if got := workersWanted(); got < 3 {
		t.Errorf("three workers with running jobs costing 3, 3 and 2 cores want %d replicas, want at least 3", got)
	}
	exec(`DELETE FROM transcode_jobs`)
	if got := workersWanted(); got != 2 {
		t.Errorf("the same workers with no running jobs want %d replicas, want 2", got)
	}
}
