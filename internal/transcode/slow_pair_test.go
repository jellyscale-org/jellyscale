package transcode

import (
	"context"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5"

	playback "jellyscale/internal/spec"
)

// threeCoreNode is a worker that starts and holds 3 reference cores, with budgets
// that hold a 4K re-encode.
func threeCoreNode(id string) capNode {
	return capNode{ID: id, Cores: 3, Start: 3, Memory: 4 * playback.GiB, Scratch: 4 * playback.GiB}
}

// toneMapped4K is a viewer's 4K HDR re-encode, tone mapped: 3.2 cores, cut into chunks.
func toneMapped4K(spec string) capJob {
	return capJob{Cost: 3.2, Memory: fourKJob, Scratch: 200 * playback.MiB, Spec: spec}
}

// Two 3-core workers hold a 3.2-core job together at its price: neither holds it
// alone, but each has the 2.08 share free, so Play admits it shared on both.
func TestTwoThreeCoreWorkersAdmitAToneMapped4KJobShared(t *testing.T) {
	nodes := []capNode{threeCoreNode("a"), threeCoreNode("b")}
	a := judge(nodes, nil, toneMapped4K("film"))
	if a.Reason != "" || a.How != AdmittedShared {
		t.Fatalf("judged %q %q (%s), want admitted shared", a.Reason, a.How, a.Text)
	}
	if got := slices.Sorted(slices.Values(a.Workers)); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("workers %v, want both", got)
	}
}

// A retry right after the viewer's own shared play stopped is not refused for the
// room that play held: the asker's own job and every helper give way, even while
// their rows still run.
func TestARetryIsNotRefusedForItsOwnStoppedPlaysRoom(t *testing.T) {
	nodes := []capNode{threeCoreNode("a"), threeCoreNode("b")}
	running := []capJob{
		{ID: 1, Worker: "a", Cost: 3.2, Share: true, Own: true, Spec: "film", Memory: fourKJob},
		{ID: 2, Worker: "b", Cost: 3.2, Share: true, Helper: true, Spec: "film", Memory: fourKJob},
	}
	if a := judge(nodes, running, toneMapped4K("film")); a.Reason != "" || a.How != AdmittedShared {
		t.Errorf("judged %q %q (%s), want admitted shared", a.Reason, a.How, a.Text)
	}
}

// slowRow is the spec's record of its last playback's end, as readSlow scans it.
type slowRow struct {
	workers       []string
	cause         string
	machineActive bool
}

func (r slowRow) Scan(dest ...any) error {
	*dest[0].(*[]string), *dest[1].(*string), *dest[2].(*bool), *dest[3].(*bool) = r.workers, r.cause, false, r.machineActive
	return nil
}

func (r slowRow) QueryRow(context.Context, string, ...any) pgx.Row { return r }

// After the pair fell behind real time, the unchanged pair is refused
// NoWorkerHoldsIt (Play: machines-too-slow), whatever room it has; a third worker
// that could help is admitted at once.
func TestTheSlowPairIsRefusedUntilAnotherWorkerCanHelp(t *testing.T) {
	record := slowRow{workers: []string{"a", "b"}, cause: "machine"}
	var jobs Jobs
	pair := []capNode{threeCoreNode("a"), threeCoreNode("b")}
	refused := jobs.applySlow(context.Background(), record, "film", judge(pair, nil, toneMapped4K("film")), false)
	if refused.Reason != playback.NoWorkerHoldsIt {
		t.Errorf("the slow pair judged %q (%s), want %s", refused.Reason, refused.Text, playback.NoWorkerHoldsIt)
	}
	if !refused.SlowPair {
		t.Error("the refusal for the slow pair does not say it comes from the spec's record")
	}
	joined := append(pair, threeCoreNode("c"))
	if a := jobs.applySlow(context.Background(), record, "film", judge(joined, nil, toneMapped4K("film")), false); a.Reason != "" || a.SlowPair {
		t.Errorf("with a third worker judged %q (%s), slow pair %v, want admitted", a.Reason, a.Text, a.SlowPair)
	}
}

// A pair whose cores cannot hold the job is refused NoWorkerHoldsIt on the
// workers counted alone: the refusal is no record of an earlier slow pair, so
// the operator reads its cores as the whole reason.
func TestARefusalForTooFewCoresIsNotTheSlowPair(t *testing.T) {
	var jobs Jobs
	small := []capNode{{ID: "a", Cores: 1, Start: 1, Memory: 4 * playback.GiB, Scratch: 4 * playback.GiB}}
	judged := judge(small, nil, toneMapped4K("film"))
	refused := jobs.applySlow(context.Background(), slowRow{}, "film", judged, false)
	if refused.Reason != playback.NoWorkerHoldsIt || refused.SlowPair {
		t.Errorf("one core for a 3.2-core job judged %q (%s), slow pair %v, want %s from the cores alone",
			refused.Reason, refused.Text, refused.SlowPair, playback.NoWorkerHoldsIt)
	}
	if len(refused.Machines) != 1 || refused.Machines[0].Held != 1 || refused.Cost != 3.2 {
		t.Errorf("the refusal counts machines %+v at cost %v, want the one 1-core worker at 3.2", refused.Machines, refused.Cost)
	}
}
