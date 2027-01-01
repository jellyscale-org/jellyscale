package transcode

import (
	"os"

	playback "jellyscale/internal/spec"
)

// slotReserve is the memory a worker keeps for the jobs with slots of their own, outside the ledger: four subtitle
// extractions, two image-track extractions and the one chapter picture, each at the light class, which for a picture
// of a 4K film is three.
const slotReserve = 9 * playback.LightMemory

// budgets are the memory and scratch space, in bytes, the worker's transcodes may hold. They are static: read once and
// logged. Memory is MemoryBudget, else the worker's cgroup memory limit, less slotReserve either way; with neither it is
// 0, never the machine's whole memory, which the worker shares with what else runs there. Scratch is ScratchBudget,
// else the space free in its scratch folder. A budget of 0 holds nothing, and the worker says so as an error.
func (w *Worker) budgets() (memory, scratch int64) {
	w.budgetOnce.Do(func() {
		limit := w.MemoryBudget
		if limit <= 0 {
			limit = w.kernel().Memory()
		}
		w.memory, w.scratch = max(limit-slotReserve, 0), w.ScratchBudget
		if w.scratch <= 0 {
			w.scratch = w.kernel().FreeSpace(orTemp(w.Scratch))
		}
		w.logger().Info("transcode budgets", "memory_mib", w.memory/playback.MiB, "scratch_mib", w.scratch/playback.MiB)
		if w.memory <= 0 || w.scratch <= 0 {
			w.logger().Error("a transcode budget is 0, so this worker takes no transcode: set worker.memory, or a container memory limit, above the reserve, and give it a scratch folder with free space (or set worker.scratch)",
				"memory_mib", w.memory/playback.MiB, "scratch_mib", w.scratch/playback.MiB, "reserve_mib", slotReserve/playback.MiB)
		}
	})
	return w.memory, w.scratch
}

func orTemp(dir string) string {
	if dir == "" {
		return os.TempDir()
	}
	return dir
}
