//go:build integration

package playback_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/db"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv/servertest"
)

// A Play refused machines-too-slow keeps what was counted when it was refused,
// for the operator to read with the trace: the workers and the cores each held,
// the spec's summary and its cost, the figures the operator's line gives. It
// names no film, file, place or credential. Repeats stay one failure, and its
// inputs are those of the occurrence nearest the moment asked.
func TestAMachinesTooSlowRefusalIsTracedWithWhatWasCounted(t *testing.T) {
	deploy := started(t, map[string][]byte{"Tall Tide (2004).mp4": hdr1080(t, "navy", 2)},
		withOptions(rigOptions{workerCores: 0.5}))
	titleID := deploy.filmID("Tall Tide")
	version := deploy.onlyVersion(titleID).ID
	refuse := func() {
		t.Helper()
		wantRefused(t, "no machine holds the job", deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": mp4Browser()}),
			http.StatusUnprocessableEntity, "machines-too-slow", "choose-another")
	}
	refuse()
	servertest.WaitUntil(t, "the failure record", func() bool {
		return deploy.count("SELECT count(*) FROM playback_failures WHERE title_id = $1::uuid", titleID) == 1
	})

	host, port := servertest.PostgresAddress(t)
	ctx := context.Background()
	pool, err := db.Open(ctx, db.Settings{
		Host: host, Port: port, Name: deploy.db.Name, User: deploy.db.User, Password: deploy.db.Password, TLS: "disable",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	found, _, err := playbacks.Trace(ctx, pool, "Tall Tide", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(found) != 1 || found[0].Reason != "machines-too-slow" {
		t.Fatalf("trace found %+v, want the one machines-too-slow refusal", found)
	}
	text := found[0].Inputs
	if text == "" {
		t.Fatal("the trace gives none of what was counted when the Play was refused")
	}
	var inputs struct {
		Cost     float64
		Workers  []struct{ Cores, StartedWith float64 }
		SlowPair bool
		Spec     struct {
			Hash, SourceCodec, ToneMap string
			Copy                       bool
			Width, Height              int
		}
	}
	if err := json.Unmarshal([]byte(text), &inputs); err != nil {
		t.Fatalf("the inputs are not JSON: %v: %s", err, text)
	}

	// The operator's line for the same refusal gives the same cost and machines.
	var line struct {
		Cost     float64
		Machines []struct{ Start, Held float64 }
	}
	for _, each := range strings.Split(deploy.logs(), "\n") {
		var entry struct{ Msg string }
		if json.Unmarshal([]byte(each), &entry) == nil && strings.HasPrefix(entry.Msg, "a conversion was refused: no machine is fast enough") {
			if err := json.Unmarshal([]byte(each), &line); err != nil {
				t.Fatal(err)
			}
		}
	}
	if line.Cost <= 0.5 || len(line.Machines) != 1 {
		t.Fatalf("the operator's line gives cost %v and machines %+v, want a cost above the worker's 0.5 cores and its one machine", line.Cost, line.Machines)
	}
	if inputs.Cost != line.Cost {
		t.Errorf("the record's cost is %v, the operator's line says %v", inputs.Cost, line.Cost)
	}
	if len(inputs.Workers) != 1 || inputs.Workers[0].Cores != 0.5 || inputs.Workers[0].StartedWith != 0.5 {
		t.Errorf("the record counts workers %+v, want the one worker with 0.5 cores that started with 0.5", inputs.Workers)
	}
	if inputs.SlowPair {
		t.Error("the record says the refusal is a slow pair's, for a worker that cannot hold the job")
	}
	if len(inputs.Spec.Hash) != 32 || inputs.Spec.SourceCodec != "hevc" || inputs.Spec.ToneMap == "" || inputs.Spec.Copy || inputs.Spec.Width == 0 || inputs.Spec.Height == 0 {
		t.Errorf("the record's spec is %+v, want the tone mapped re-encode of an HEVC film", inputs.Spec)
	}

	// Nothing in it places the film or opens the server: not its name, file or
	// place, its ids, nor the device's credential.
	for _, secret := range []string{"Tall Tide", ".mp4", deploy.films, deploy.credential,
		titleID, version, strings.ReplaceAll(version, "-", ""), strings.ReplaceAll(titleID, "-", ""), "/"} {
		if strings.Contains(text, secret) {
			t.Errorf("the record names %q: %s", secret, text)
		}
	}

	// A repeat is the same failure, though its figures differ: the trace keeps one
	// failure of two and shows the inputs of the occurrence nearest the moment.
	refuse()
	servertest.WaitUntil(t, "the repeated failure record", func() bool {
		return deploy.count("SELECT count(*) FROM playback_failures WHERE title_id = $1::uuid", titleID) == 2
	})
	deploy.sql(`UPDATE playback_failures SET at = at - interval '2 hours', inputs = jsonb_set(inputs, '{workers,0,cores}', '0.25')
		WHERE id = (SELECT id FROM playback_failures WHERE title_id = $1::uuid ORDER BY at LIMIT 1)`, titleID)
	coresAt := func(at time.Time) (count int64, cores float64) {
		t.Helper()
		found, _, err := playbacks.Trace(ctx, pool, "Tall Tide", at)
		if err != nil || len(found) != 1 {
			t.Fatalf("trace at %s found %+v (error %v), want the one failure of the repeats", at, found, err)
		}
		var each struct{ Workers []struct{ Cores float64 } }
		if err := json.Unmarshal([]byte(found[0].Inputs), &each); err != nil || len(each.Workers) != 1 {
			t.Fatalf("the nearest occurrence's inputs are %q (error %v)", found[0].Inputs, err)
		}
		return found[0].Count, each.Workers[0].Cores
	}
	if count, cores := coresAt(time.Now()); count != 2 || cores != 0.5 {
		t.Errorf("trace now: %d failures with %v cores, want both with the latest's 0.5", count, cores)
	}
	if count, cores := coresAt(time.Now().Add(-2 * time.Hour)); count != 2 || cores != 0.25 {
		t.Errorf("trace two hours ago: %d failures with %v cores, want both with the earlier's 0.25", count, cores)
	}
}
