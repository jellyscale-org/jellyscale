//go:build !integration

package transcode

import (
	"os"
	"testing"
)

// A host running the unit tier inside a pod may carry the Downward API variables.
// Tests that need a declaration set it themselves; no other test may read the host's.
func TestMain(m *testing.M) {
	os.Unsetenv(cpuRequestEnv)
	os.Unsetenv("JELLYSCALE_CPU_LIMIT")
	os.Exit(m.Run())
}
