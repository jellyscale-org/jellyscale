package transcode

import (
	"math"
	"os"
	"strconv"
	"strings"
)

// The Downward API writes the pod's CPU request into this, as the reference
// manifest does. A CPU limit is deliberately not read: the kubelet fills an
// absent limit with the node's allocatable CPU, which is not what the pod was
// given, and with divisor 1 it rounds a fractional request up to whole cores.
const cpuRequestEnv = "JELLYSCALE_CPU_REQUEST"

// maxDeclaredCores bounds a malformed declaration before it reaches a row or int(math.Ceil).
const maxDeclaredCores = 1 << 20

// declaredCPU is what Kubernetes guarantees the worker: its CPU request, in
// cores, never more than the CPUs the process may use. from is "request" or ""
// when nothing valid is declared, where the worker keeps its conservative start.
func declaredCPU(allotment float64) (cores float64, from string) {
	if cores, ok := parseCPU(os.Getenv(cpuRequestEnv)); ok {
		return min(cores, allotment), "request"
	}
	return 0, ""
}

// parseCPU reads a Downward API value written with divisor 1m: "1500" is 1.5
// cores. The quantity form "1500m" is accepted for an operator writing it by hand.
func parseCPU(value string) (float64, bool) {
	millicores, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(value), "m"), 64)
	if err != nil {
		return 0, false
	}
	cores := millicores / 1000
	// Kubernetes cannot express CPU finer than 1m, so anything smaller is an underflow.
	if math.IsNaN(cores) || math.IsInf(cores, 0) || cores < 0.001 || cores > maxDeclaredCores {
		return 0, false
	}
	return cores, true
}
