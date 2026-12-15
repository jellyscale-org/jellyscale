package transcode

import "testing"

func TestMayClaimProtectsEarlierReservedRoomWithoutBlockingEarlierJobs(t *testing.T) {
	const budget = 1 << 40

	t.Run("later job cannot steal worker room reserved for an earlier Play", func(t *testing.T) {
		nodes := []capNode{
			{ID: "a", Cores: 4, Memory: budget, Scratch: budget},
			{ID: "b", Cores: 4, Memory: budget, Scratch: budget},
		}
		jobs := []capJob{
			{ID: 1, Spec: "heavy", Cost: 3.6, Reserved: true},
			{ID: 2, Worker: "a", Spec: "running", Cost: 2.0},
			{ID: 3, Spec: "medium", Cost: 2.0},
		}
		wa := &Worker{ID: "a", Cores: 4}
		wb := &Worker{ID: "b", Cores: 4}
		mineA := newLedger(nodes, jobs, func(j capJob) bool { return j.Worker == "a" })
		mineB := newLedger(nodes, jobs, func(j capJob) bool { return j.Worker == "b" })

		if wb.mayClaim(mineB, nodes, jobs, jobs[2]) {
			t.Error("worker b claimed job 3, stealing the 4-core room reserved for earlier job 1")
		}
		if !wa.mayClaim(mineA, nodes, jobs, jobs[2]) {
			t.Error("worker a refused job 3 even though it fits beside running job 2 without touching job 1's room")
		}
	})

	t.Run("later reserved jobs do not block claiming an earlier unreserved job", func(t *testing.T) {
		nodes := []capNode{
			{ID: "a", Cores: 4, Memory: budget, Scratch: budget},
			{ID: "b", Cores: 4, Memory: budget, Scratch: budget},
		}
		jobs := []capJob{
			{ID: 1, Spec: "heavy", Cost: 3.6},
			{ID: 2, Spec: "medium-1", Cost: 2.0, Reserved: true},
			{ID: 3, Spec: "medium-2", Cost: 2.0, Reserved: true},
		}
		wa := &Worker{ID: "a", Cores: 4}
		mineA := newLedger(nodes, jobs, func(j capJob) bool { return j.Worker == "a" })

		if !wa.mayClaim(mineA, nodes, jobs, jobs[0]) {
			t.Error("worker a refused earlier job 1 because of later reserved jobs 2 and 3")
		}
	})

	t.Run("earlier shared reservation protects its share on both workers", func(t *testing.T) {
		nodes := []capNode{
			{ID: "a", Cores: 2.72, Memory: budget, Scratch: budget},
			{ID: "b", Cores: 2.72, Memory: budget, Scratch: budget},
		}
		jobs := []capJob{
			{ID: 1, Spec: "hdr4k", Cost: 3.6, Reserved: true},
			{ID: 2, Spec: "sdr1080", Cost: 1.4},
			{ID: 3, Spec: "copy", Cost: 0.05, Copy: true},
		}
		wa := &Worker{ID: "a", Cores: 2.72}
		wb := &Worker{ID: "b", Cores: 2.72}
		mineA := newLedger(nodes, jobs, func(j capJob) bool { return j.Worker == "a" })
		mineB := newLedger(nodes, jobs, func(j capJob) bool { return j.Worker == "b" })

		if wa.mayClaim(mineA, nodes, jobs, jobs[1]) || wb.mayClaim(mineB, nodes, jobs, jobs[1]) {
			t.Error("a worker claimed job 2 (1.4 cores), stealing the shared 2.34-core reservation of job 1")
		}
		if !wa.mayClaim(mineA, nodes, jobs, jobs[2]) {
			t.Error("worker a refused copy job 3 (0.05 cores) that fits beside the 2.34-core shared reservation")
		}
	})

	t.Run("helper fits beside a reserved viewer job when the worker holds both", func(t *testing.T) {
		nodes := []capNode{
			{ID: "a", Cores: 4, Memory: budget, Scratch: budget},
			{ID: "b", Cores: 4, Memory: budget, Scratch: budget},
		}
		jobs := []capJob{
			{ID: 1, Worker: "a", Spec: "live", Cost: 1.4},
			{ID: 2, Spec: "live", Cost: 1.4, Helper: true},
			{ID: 3, Spec: "waiting", Cost: 1.4, Reserved: true},
		}
		wb := &Worker{ID: "b", Cores: 4}
		mineB := newLedger(nodes, jobs, func(j capJob) bool { return j.Worker == "b" })

		if !wb.mayClaim(mineB, nodes, jobs, jobs[1]) {
			t.Error("worker b refused helper job 2 even though it holds both the helper and reserved job 3")
		}
	})

	t.Run("helper yields to a reserved viewer job even when the helper has a lower ID", func(t *testing.T) {
		nodes := []capNode{
			{ID: "a", Cores: 2, Memory: budget, Scratch: budget},
			{ID: "b", Cores: 2, Memory: budget, Scratch: budget},
		}
		jobs := []capJob{
			{ID: 1, Worker: "a", Spec: "live", Cost: 1.4},
			{ID: 2, Spec: "live", Cost: 1.4, Helper: true},
			{ID: 3, Spec: "waiting", Cost: 1.4, Reserved: true},
		}
		wb := &Worker{ID: "b", Cores: 2}
		mineB := newLedger(nodes, jobs, func(j capJob) bool { return j.Worker == "b" })

		if wb.mayClaim(mineB, nodes, jobs, jobs[1]) {
			t.Error("worker b claimed helper job 2, stealing the room reserved for viewer job 3")
		}
	})
}
