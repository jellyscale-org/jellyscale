package transcode

import (
	"os"
	"strconv"
	"strings"
)

// The Downward API writes the pod's declared CPU into these, as the reference
// manifest does. cpu.weight is a proportional share of a contended node, not an
// allotment, so it is never read as a capacity figure.
const (
	cpuLimitEnv   = "JELLYSCALE_CPU_LIMIT"
	cpuRequestEnv = "JELLYSCALE_CPU_REQUEST"
)

// declaredCPU is what Kubernetes gave the worker: its CPU limit when set, else
// its CPU request, in cores. from says which declared it; 0 and "" when neither
// is set, where the worker keeps the conservative start from its processors.
func declaredCPU() (cores float64, from string) {
	for _, env := range []struct{ name, from string }{{cpuLimitEnv, "limit"}, {cpuRequestEnv, "request"}} {
		if cores, ok := parseCPU(os.Getenv(env.name)); ok {
			return cores, env.from
		}
	}
	return 0, ""
}

// parseCPU reads a Downward API CPU value: whole or fractional cores, or milliCPU
// ("500m"). A divisor of 1 makes requests under a core read as 1, so whole cores
// are what the manifest declares.
func parseCPU(value string) (float64, bool) {
	value = strings.TrimSpace(value)
	milli := strings.HasSuffix(value, "m")
	cores, err := strconv.ParseFloat(strings.TrimSuffix(value, "m"), 64)
	if err != nil || cores <= 0 {
		return 0, false
	}
	if milli {
		cores /= 1000
	}
	return cores, true
}
