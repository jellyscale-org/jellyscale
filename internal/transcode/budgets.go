package transcode

import (
	"os"

	playback "jellyscale/internal/spec"
)

// slotReserve is the memory a worker keeps for the jobs with slots of their own, outside the ledger: four subtitle
// extractions, two image-track extractions and two chapter-picture jobs, each at the light class.
const slotReserve = 8 * playback.LightMemory

// budgets are the memory and scratch space, in bytes, the worker's transcodes may hold. They are static: read once and
// logged, from MemoryBudget and ScratchBudget where set, else from the memory the worker may use less slotReserve, and
// the space free in its scratch folder. A budget of 0 holds nothing, and the worker says so as an error.
func (w *Worker) budgets() (memory, scratch int64) {
	w.budgetOnce.Do(func() {
		w.memory, w.scratch = w.MemoryBudget, w.ScratchBudget
		if w.memory <= 0 {
			w.memory = max(w.kernel().Memory()-slotReserve, 0)
		}
		if w.scratch <= 0 {
			w.scratch = w.kernel().FreeSpace(orTemp(w.Scratch))
		}
		w.Log.Info("transcode budgets", "memory_mib", w.memory/playback.MiB, "scratch_mib", w.scratch/playback.MiB)
		if w.memory <= 0 || w.scratch <= 0 {
			w.Log.Error("a transcode budget is 0, so this worker takes no transcode: give it a memory limit above the reserve and a writable scratch folder with free space",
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
