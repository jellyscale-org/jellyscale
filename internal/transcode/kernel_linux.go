package transcode

import (
	"context"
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

	"golang.org/x/sys/unix"
)

// osKernel reads cgroup v2's cpu.max, the process's CPU affinity against the machine's online CPUs, and each thread's
// scheduler accounting (/proc/<pid>/task/<tid>/schedstat: time on a CPU and time on a run queue, in nanoseconds). The run-queue time already includes the time a cgroup throttles a thread
// (docs/transcoding.md, the capacity measurement), so cpu.stat's throttled time is not added to it.
type osKernel struct {
	// cgroupFile and cgroupDir are where the process's cgroup is named and mounted: /proc/self/cgroup and /sys/fs/cgroup
	// when empty. onlineFile lists the machine's CPUs, /sys/devices/system/cpu/online when empty: sysfs shows the host's
	// CPUs inside a container too. processors is the CPUs Go may run on, GOMAXPROCS when 0; affinity is the CPUs the
	// process may run on, runtime.NumCPU when 0.
	cgroupFile, cgroupDir, onlineFile string
	processors                        float64
	affinity                          int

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
	cpus, _ := k.allotment()
	return cpus
}

// allotment is the CPUs the worker may use and what bounds them: a CPU quota, a CPU set smaller than the machine, or
// neither ("").
func (k *osKernel) allotment() (cpus float64, bound string) {
	file, root, online, processors, affinity := k.cgroupFile, k.cgroupDir, k.onlineFile, k.processors, k.affinity
	if file == "" {
		file, root = "/proc/self/cgroup", cgroupRoot
	}
	if online == "" {
		online = "/sys/devices/system/cpu/online"
	}
	if processors == 0 {
		processors = float64(runtime.GOMAXPROCS(0))
	}
	if affinity == 0 {
		// Go reads it from sched_getaffinity at start, which a cgroup's cpuset (v1 or v2), the static CPU manager and
		// taskset all narrow.
		affinity = runtime.NumCPU()
	}
	limit, found := cgroupLimit(file, root)
	return allotmentOf(processors, limit, found, affinity, cpuCount(online))
}

// allotmentOf is the CPUs a worker may use and what bounds them. A CPU set (the process's affinity) smaller than the
// machine bounds it, as Kubernetes' static CPU manager gives a pod whole CPUs and may set no cpu.max. A cpu.max at or
// below that, or the processors, bounds it instead; the smaller wins, the quota on a tie. A cpu.max above the processors bounds nothing, so that worker
// counts as one without a bound (half start, and its jobs' threads may lower it).
func allotmentOf(processors, limit float64, found bool, affinity, machine int) (cpus float64, bound string) {
	cpus, bound = processors, boundNone
	if affinity > 0 && affinity < machine {
		cpus, bound = min(float64(affinity), processors), boundCPUSet
	}
	if found && limit <= cpus {
		cpus, bound = limit, boundQuota
	}
	return cpus, bound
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

// cpuCount is how many CPUs a kernel CPU list ("0,4-5,9-11") in file names; 0 when it cannot be read.
func cpuCount(file string) int { return len(cpuList(file)) }

// cpuList is the CPUs a kernel CPU list in file names; none when it cannot be read.
func cpuList(file string) []int {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	var cpus []int
	for _, span := range strings.Split(strings.TrimSpace(string(raw)), ",") {
		first, last, isRange := strings.Cut(span, "-")
		if !isRange {
			last = first
		}
		low, lowErr := strconv.Atoi(first)
		high, highErr := strconv.Atoi(last)
		if lowErr != nil || highErr != nil || high < low {
			return nil
		}
		for cpu := low; cpu <= high; cpu++ {
			cpus = append(cpus, cpu)
		}
	}
	return cpus
}

// CPUPressure reads cgroup v2's cpu.pressure "some avg10" (a percentage, 0 to 100) of the process's cgroup.
// Where the kernel has no PSI, or the file cannot be read, ok is false and jobs' speeds are the guard instead.
func (k *osKernel) CPUPressure() (float64, bool) {
	file, root := k.cgroupFile, k.cgroupDir
	if file == "" {
		file, root = "/proc/self/cgroup", cgroupRoot
	}
	own, err := os.ReadFile(file)
	if err != nil {
		return 0, false
	}
	_, path, ok := strings.Cut(strings.TrimSpace(string(own)), "::")
	if !ok {
		return 0, false
	}
	raw, err := os.ReadFile(filepath.Join(root, path, "cpu.pressure"))
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "some" || !strings.HasPrefix(fields[1], "avg10=") {
			continue
		}
		avg10, err := strconv.ParseFloat(strings.TrimPrefix(fields[1], "avg10="), 64)
		return avg10, err == nil
	}
	return 0, false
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

func (k *osKernel) Bound() string {
	_, bound := k.allotment()
	return bound
}

func (k *osKernel) Busiest(pid int) (float64, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	share, ok := k.busiest[pid]
	return share, ok
}

// CPU reads the process's own and its ended threads' time on a CPU from /proc/<pid>/stat (utime and stime, fields 14 and
// 15, in clock ticks of 1/100 s on Linux).
func (k *osKernel) CPU(pid int) (float64, bool) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, false
	}
	// The command name, field 2, may hold spaces; the fields after it follow its closing parenthesis.
	at := strings.LastIndexByte(string(raw), ')')
	if at < 0 {
		return 0, false
	}
	fields := strings.Fields(string(raw[at+1:]))
	if len(fields) < 13 {
		return 0, false
	}
	user, userErr := strconv.ParseInt(fields[11], 10, 64)
	system, systemErr := strconv.ParseInt(fields[12], 10, 64)
	if userErr != nil || systemErr != nil {
		return 0, false
	}
	return float64(user+system) / 100, true
}

// Probe runs on the first CPU the process may use and its SMT sibling, one process pinned to each, so the pair is
// saturated as a reference core is; on a CPU whose sibling it may not use, or that has none, on that CPU alone.
func (k *osKernel) Probe(ctx context.Context) (float64, string, error) {
	var allowed unix.CPUSet
	if err := unix.SchedGetaffinity(0, &allowed); err != nil {
		return 0, "", fmt.Errorf("reading the CPUs this process may use: %w", err)
	}
	first := -1
	for cpu := range 1024 {
		if allowed.IsSet(cpu) {
			first = cpu
			break
		}
	}
	if first < 0 {
		return 0, "", errors.New("this process may use no CPU")
	}
	pins := []int{first}
	for _, sibling := range cpuList(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/topology/thread_siblings_list", first)) {
		if sibling != first && allowed.IsSet(sibling) {
			pins = append(pins, sibling)
			break
		}
	}
	return probeCPU(ctx, pins, func(pid, cpu int) error {
		var one unix.CPUSet
		one.Set(cpu)
		return unix.SchedSetaffinity(pid, &one)
	})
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
