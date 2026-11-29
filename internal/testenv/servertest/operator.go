package servertest

import (
	"context"
	"errors"
	"os/exec"
	"testing"
)

// Run runs an operator's command, such as `jellyscale account list`, with env,
// and returns what it wrote and its exit status. A command that does not end
// within the hang bound fails the check.
func Run(t *testing.T, env []string, args ...string) (string, int) {
	t.Helper()
	bin, err := serverBinary()
	if err != nil {
		t.Fatalf("the server does not build: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), hangBound)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("the command %v did not end within %v; its output:\n%s", args, hangBound, out)
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return string(out), exit.ExitCode()
	}
	if err != nil {
		t.Fatalf("run %v: %v", args, err)
	}
	return string(out), 0
}
