package transcode

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// osKernel reads cgroup v2's cpu.max and each thread's scheduler accounting (/proc/<pid>/task/<tid>/schedstat: time on a
// CPU and time on a run queue, in nanoseconds). The run-queue time already includes the time a cgroup throttles a thread
// (docs/transcoding.md, the capacity measurement), so cpu.stat's throttled time is not added to it.
type osKernel struct {
	// cgroupFile and cgroupDir are where the process's cgroup is named and mounted: /proc/self/cgroup and /sys/fs/cgroup
	// when empty.
	cgroupFile, cgroupDir string

	mu      sync.Mutex
	history map[string][]schedReading
	busiest map[int]float64 // Of the last Demand, by process.
}

const cgroupRoot = "/sys/fs/cgroup"

// schedWindow is how far back a thread's demand is measured: the window the job speeds are read over.
const schedWindow = 10 * time.Second

type schedReading struct {
	at    time.Time
	nanos int64
}

func (k *osKernel) Readable() error {
	_, err := schedNanos("/proc/self/task/" + strconv.Itoa(os.Getpid()) + "/schedstat")
	return err
}

func (k *osKernel) Allotment() float64 {
	cpus, _ := k.quota()
	return cpus
}

// quota is the CPUs the worker may use and whether a CPU quota is what bounds it.
func (k *osKernel) quota() (cpus float64, limited bool) {
	file, root := k.cgroupFile, k.cgroupDir
	if file == "" {
		file, root = "/proc/self/cgroup", cgroupRoot
	}
	limit, found := cgroupLimit(file, root)
	return allotmentOf(float64(runtime.GOMAXPROCS(0)), limit, found)
}

// allotmentOf is the CPUs a worker may use and whether a CPU quota is what bounds it: a cpu.max above the processors
// bounds nothing, so that worker counts as one without a quota (half start, and its jobs' threads may lower it).
func allotmentOf(processors, limit float64, found bool) (cpus float64, limited bool) {
	if found && limit <= processors {
		return limit, true
	}
	return processors, false
}

// cgroupLimit is the smallest cpu.max in the cgroup that file names, under root, and its ancestors, in CPUs.
func cgroupLimit(file, root string) (limit float64, found bool) {
	own, err := os.ReadFile(file)
	if err != nil {
		return 0, false
	}
	_, path, ok := strings.Cut(strings.TrimSpace(string(own)), "::")
	if !ok {
		return 0, false
	}
	for dir := filepath.Join(root, path); strings.HasPrefix(dir, root); dir = filepath.Dir(dir) {
		if cpus, ok := readCPUMax(filepath.Join(dir, "cpu.max")); ok && (!found || cpus < limit) {
			limit, found = cpus, true
		}
		if dir == root {
			break
		}
	}
	return limit, found
}

// readCPUMax reads "<quota> <period>", or "max <period>" for no limit.
func readCPUMax(file string) (float64, bool) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return 0, false
	}
	quota, period, ok := strings.Cut(strings.TrimSpace(string(raw)), " ")
	if !ok || quota == "max" {
		return 0, false
	}
	quotaMicros, quotaErr := strconv.ParseFloat(quota, 64)
	periodMicros, periodErr := strconv.ParseFloat(period, 64)
	if quotaErr != nil || periodErr != nil || periodMicros <= 0 {
		return 0, false
	}
	return quotaMicros / periodMicros, true
}

// schedNanos is the time on a CPU plus the time on a run queue that a schedstat file reports.
func schedNanos(file string) (int64, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 {
		return 0, fmt.Errorf("%s: no scheduler accounting", file)
	}
	running, runErr := strconv.ParseInt(fields[0], 10, 64)
	waiting, waitErr := strconv.ParseInt(fields[1], 10, 64)
	return running + waiting, errors.Join(runErr, waitErr)
}

func (k *osKernel) Demand(pids []int) (float64, error) {
	now := time.Now()
	k.mu.Lock()
	defer k.mu.Unlock()
	seen := map[string][]schedReading{}
	threads := map[int][][]schedReading{}
	var readErr error
	for _, pid := range pids {
		tasks, err := filepath.Glob("/proc/" + strconv.Itoa(pid) + "/task/*/schedstat")
		if err != nil {
			readErr = err
		}
		for _, file := range tasks {
			nanos, err := schedNanos(file)
			if err != nil {
				continue // The thread ended between the listing and the read.
			}
			seen[file] = trimReadings(append(k.history[file], schedReading{now, nanos}), now)
			threads[pid] = append(threads[pid], seen[file])
		}
	}
	k.history = seen
	demand := 0.0
	k.busiest = map[int]float64{}
	for pid, readings := range threads {
		sum, busiest, ok := runnable(readings)
		demand += sum
		if ok {
			k.busiest[pid] = busiest
		}
	}
	return demand, readErr
}

// runnable is what a process's threads, each a run of schedstat readings, were runnable over their window: the CPUs they
// wanted in all, and the share of the window of the busiest one. ok is false while no thread has two readings.
func runnable(threads [][]schedReading) (sum, busiest float64, ok bool) {
	for _, readings := range threads {
		first, last := readings[0], readings[len(readings)-1]
		if span := last.at.Sub(first.at).Seconds(); span > 0 {
			share := float64(last.nanos-first.nanos) / 1e9 / span
			sum, busiest, ok = sum+share, max(busiest, share), true
		}
	}
	return sum, busiest, ok
}

func (k *osKernel) Limited() bool {
	_, limited := k.quota()
	return limited
}

func (k *osKernel) Busiest(pid int) (float64, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	share, ok := k.busiest[pid]
	return share, ok
}

// trimReadings keeps the newest reading that is at least a window old, and every one after it.
func trimReadings(readings []schedReading, now time.Time) []schedReading {
	for len(readings) > 1 && now.Sub(readings[1].at) >= schedWindow {
		readings = readings[1:]
	}
	return readings
}

func (k *osKernel) Memory() int64 {
	limit, _ := cgroupMemory()
	return limit
}

// cgroupMemory is the smallest memory.max in the process's cgroup and its ancestors, in bytes.
func cgroupMemory() (limit int64, found bool) {
	own, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return 0, false
	}
	_, path, ok := strings.Cut(strings.TrimSpace(string(own)), "::")
	if !ok {
		return 0, false
	}
	for dir := filepath.Join(cgroupRoot, path); strings.HasPrefix(dir, cgroupRoot); dir = filepath.Dir(dir) {
		raw, err := os.ReadFile(filepath.Join(dir, "memory.max"))
		if bytes, parseErr := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64); err == nil && parseErr == nil && (!found || bytes < limit) {
			limit, found = bytes, true // "max" is no limit, and does not parse.
		}
		if dir == cgroupRoot {
			break
		}
	}
	return limit, found
}

func (k *osKernel) FreeSpace(dir string) int64 {
	var fs syscall.Statfs_t
	if syscall.Statfs(dir, &fs) != nil {
		return 0
	}
	return int64(fs.Bavail) * fs.Bsize
}
