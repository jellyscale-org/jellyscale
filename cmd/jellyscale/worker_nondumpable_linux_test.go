//go:build linux

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"jellyscale/internal/mediatool"
)

const (
	workerNonDumpableHelperEnv = "JELLYSCALE_TEST_WORKER_NONDUMABLE"
	workerNonDumpableOutEnv    = "JELLYSCALE_TEST_WORKER_NONDUMABLE_OUT"
	workerSecretSentinelEnv    = "JELLYSCALE_WORKER_SECRET_SENTINEL"
	workerSecretSentinelValue  = "sentinel-worker-secret"
)

// TestMain runs the non-dumpable acceptance helpers in isolated processes, so
// the test runner itself never calls PR_SET_DUMPABLE.
func TestMain(m *testing.M) {
	mode := os.Getenv(workerNonDumpableHelperEnv)
	if mode == "" {
		os.Exit(m.Run())
	}
	if err := runNonDumpableHelper(mode); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

// TestAMediaChildCannotReadTheNonDumpableWorkersEnvironment proves both sides
// of procfs access in isolated helpers: a dumpable helper's child reads the
// sentinel from /proc/<pid>/environ (so the control would fail on procfs that
// hides same-user reads), and a helper started through makeWorkerNonDumpable
// cannot.
func TestAMediaChildCannotReadTheNonDumpableWorkersEnvironment(t *testing.T) {
	t.Run("baseline helper can read its parent environ", func(t *testing.T) {
		runHelperProcess(t, "baseline")
	})
	t.Run("non-dumpable worker cannot be read by its media child", func(t *testing.T) {
		runHelperProcess(t, "worker")
	})
}

// TestANonDumpableWorkerStillReadsItsChildsIOAndDetectsStalls keeps the
// worker's stall detection working after PR_SET_DUMPABLE: the parent can read
// /proc/<child pid>/io and a silent child still ends with ErrStalled.
func TestANonDumpableWorkerStillReadsItsChildsIOAndDetectsStalls(t *testing.T) {
	runHelperProcess(t, "stall")
}

func runHelperProcess(t *testing.T, mode string) {
	t.Helper()
	out := filepath.Join(t.TempDir(), "environ")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0])
	// Only the sentinel and test settings, never the test runner's real
	// environment, enter the helper's /proc/<pid>/environ.
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.TempDir(),
		"TMPDIR=" + os.TempDir(),
		workerSecretSentinelEnv + "=" + workerSecretSentinelValue,
		workerNonDumpableHelperEnv + "=" + mode,
		workerNonDumpableOutEnv + "=" + out,
	}
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s helper failed: %v\n%s", mode, err, output)
	}
}

func runNonDumpableHelper(mode string) error {
	out := os.Getenv(workerNonDumpableOutEnv)
	switch mode {
	case "baseline":
		return checkMediaChildReadParentEnviron(false, out)
	case "worker":
		if err := becomeNonDumpableWorker(); err != nil {
			return err
		}
		return checkMediaChildReadParentEnviron(true, out)
	case "stall":
		if err := becomeNonDumpableWorker(); err != nil {
			return err
		}
		return checkChildIOAndStallDetection()
	default:
		return fmt.Errorf("unknown helper mode %q", mode)
	}
}

func becomeNonDumpableWorker() error {
	if err := makeWorkerNonDumpable(); err != nil {
		return fmt.Errorf("makeWorkerNonDumpable: %w", err)
	}
	dumpable, err := unix.PrctlRetInt(unix.PR_GET_DUMPABLE, 0, 0, 0, 0)
	if err != nil {
		return fmt.Errorf("PR_GET_DUMPABLE: %w", err)
	}
	if dumpable != 0 {
		return fmt.Errorf("worker dumpable attribute is %d, want 0", dumpable)
	}
	return nil
}

// checkMediaChildReadParentEnviron runs the media child through
// mediatool.Command; wantDenied is true for the non-dumpable worker.
func checkMediaChildReadParentEnviron(wantDenied bool, out string) error {
	script := `if cat "/proc/$1/environ" > "$2"; then exit 0; else exit 1; fi`
	cmd := mediatool.Command(context.Background(), "sh", "-c", script, "sh", strconv.Itoa(os.Getpid()), out)
	if err := mediatool.Start(cmd); err != nil {
		return fmt.Errorf("start media child: %w", err)
	}
	waitErr := cmd.Wait()
	if wantDenied {
		if waitErr == nil {
			return errors.New("the media child read the non-dumpable worker's /proc/<pid>/environ")
		}
		data, _ := os.ReadFile(out)
		if bytes.Contains(data, []byte(workerSecretSentinelEnv+"=")) {
			return errors.New("the media child's output holds the worker's environment")
		}
		return nil
	}
	if waitErr != nil {
		return fmt.Errorf("the baseline media child could not read the parent environ (%v); procfs does not expose it to this test", waitErr)
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return fmt.Errorf("read media child's copy: %w", err)
	}
	if !bytes.Contains(data, []byte(workerSecretSentinelEnv+"="+workerSecretSentinelValue)) {
		return errors.New("the baseline media child read the parent environ but found no sentinel")
	}
	return nil
}

func checkChildIOAndStallDetection() error {
	cmd := mediatool.Command(context.Background(), "sleep", "5")
	if err := mediatool.Start(cmd); err != nil {
		return fmt.Errorf("start io child: %w", err)
	}
	if err := checkProcReads(cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	if err := cmd.Process.Kill(); err != nil {
		return fmt.Errorf("kill io child: %w", err)
	}
	_ = cmd.Wait()
	_, err := mediatool.Run(context.Background(), "sleep", []string{"3"}, mediatool.Options{Stall: 300 * time.Millisecond})
	if !errors.Is(err, mediatool.ErrStalled) {
		return fmt.Errorf("a non-dumpable worker's stalled child: %v, want ErrStalled", err)
	}
	return nil
}

// checkProcReads exercises the procfs files the worker and its kernel read for
// stall detection, job CPU and capacity on itself and on its child.
func checkProcReads(childPID int) error {
	child := strconv.Itoa(childPID)
	own := strconv.Itoa(os.Getpid())
	io, err := os.ReadFile("/proc/" + child + "/io")
	if err != nil {
		return fmt.Errorf("a non-dumpable worker could not read its child's /proc/<pid>/io: %w", err)
	}
	if !strings.Contains(string(io), "rchar:") || !strings.Contains(string(io), "wchar:") {
		return errors.New("the child's /proc/<pid>/io lacks rchar or wchar")
	}
	for _, path := range []string{
		"/proc/" + child + "/stat",
		"/proc/self/cgroup",
		"/proc/self/task/" + own + "/schedstat",
	} {
		if _, err := os.ReadFile(path); err != nil {
			return fmt.Errorf("a non-dumpable worker could not read %s: %w", path, err)
		}
	}
	tasks, err := filepath.Glob("/proc/" + child + "/task/*/schedstat")
	if err != nil || len(tasks) == 0 {
		return fmt.Errorf("a non-dumpable worker found no child schedstat files: %v", err)
	}
	for _, task := range tasks {
		if _, err := os.ReadFile(task); err != nil {
			return fmt.Errorf("a non-dumpable worker could not read %s: %w", task, err)
		}
	}
	return nil
}
