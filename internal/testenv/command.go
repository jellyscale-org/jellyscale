package testenv

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"testing"
	"time"
)

// fixtureBound only ends a hang. A fixture command takes seconds, even on a
// slow runner; one that runs this long is stuck, and would otherwise hold its
// test until go test's own limit, with nothing to say which command it was.
const fixtureBound = 2 * time.Minute

// Command is exec.Command for a command a test makes or checks its fixture
// with. One still running after two minutes is killed and fails the test,
// naming the command and its arguments. It is not run again.
func Command(t *testing.T, name string, args ...string) *exec.Cmd {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), fixtureBound)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Cancel = func() error {
		// The cleanup's cancel also ends the context: only the bound is a hang.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Errorf("%s hung: killed after %v", cmd, fixtureBound)
		}
		return cmd.Process.Kill()
	}
	// A child the command left holding its output would keep Wait from returning.
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

// runFixture runs a fixture command for a caller with no test to fail, and
// says which command hung when it ran past the bound.
func runFixture(name string, args ...string) error {
	ctx, cancel := context.WithTimeout(context.Background(), fixtureBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 10 * time.Second
	output, err := cmd.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("%s hung: killed after %v", cmd, fixtureBound)
	}
	if err != nil {
		return fmt.Errorf("%s: %w: %s", name, err, output)
	}
	return nil
}
