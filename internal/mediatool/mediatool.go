// Package mediatool runs ffmpeg and ffprobe. It is the one place that starts
// them, so the two rules about stopping hold in one place: a tool is killed when
// its context ends, and a worker that is killed outright leaves no tool behind.
package mediatool

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Output says what a tool's text means.
type Output int

const (
	// WarningsAllowed: text with exit status 0 is not a failure (a probe's
	// warnings); the caller has it in the Result.
	WarningsAllowed Output = iota
	// AnyOutputIsFailure: a tool that writes anything but whitespace has failed,
	// whatever its exit status (a file cut short makes ffmpeg complain and exit 0).
	AnyOutputIsFailure
)

// Options are how Run starts a tool. The zero value runs it in the current
// directory with no stdin, allowing warnings.
type Options struct {
	Dir    string
	Stdin  io.Reader
	Output Output
	// WaitDelay is how long Run waits, after the context has ended, for a
	// process the tool started to let go of its output.
	WaitDelay time.Duration
	// Stall, when above zero, ends a tool that makes no progress for that long
	// with ErrStalled. Progress is the tool's own reading and writing, as the
	// kernel counts them for the process (Linux only: elsewhere no stall is
	// found), and whatever number Progress returns, for a read the tool makes
	// through a connection, which the kernel does not count as a read.
	Stall    time.Duration
	Progress func() int64
	// Background runs the tool at the lowest priority (nice 19), so that it takes only the cores the jobs beside it
	// leave: a worker's extraction holds no cores in any ledger. A transcode is never started this way.
	Background bool
	// AddressSpace, when above zero, caps the tool's address space in bytes once
	// it has started. Reading probes ask for it so a hostile file can't take the
	// machine's memory; other tools are never bounded, since a transcode needs
	// far more than a probe.
	AddressSpace int64
	// OfTranscode says the tool is a step of a transcode job (the audio grid, a probe of a segment), not an extraction
	// the worker makes beside its jobs, so that Extracting does not count it.
	OfTranscode bool
	// Uncounted says the run is one that takes hours (a whole film read for its packets), which only ever takes what the
	// jobs beside it leave, so that Extracting does not count it: counted, it would leave no moment in which a
	// transcode's speed could be measured for as long as the worker has films to read.
	Uncounted bool
	// Stdout, when set, is given the tool's standard output as it is written, to read output of any length: none of it
	// is kept in the Result, and the output bound does not apply to it. A write that fails ends the tool, and Run
	// returns that error.
	Stdout io.Writer
}

// extractions counts the runs of tools that are the worker's own work beside its transcodes (a subtitle, a chapter
// picture, a probe), and endedAt is when the last of them ended, in Unix nanoseconds.
var (
	extractions atomic.Int64
	endedAt     atomic.Int64
)

// Extracting says whether a tool that is not a transcode's ran at any moment of the last window: one that runs now, or
// one that ended within it. It is process-wide, because a transcode shares the machine with every tool this process runs.
func Extracting(window time.Duration) bool {
	return extractions.Load() > 0 || time.Since(time.Unix(0, endedAt.Load())) < window
}

// ErrStalled is the cause of a run ended because the tool made no progress for
// Options.Stall. The context was not the one that ended.
var ErrStalled = errors.New("the tool made no progress")

// ErrOutput keeps a tool's output limit distinct from a failure in the file.
var ErrOutput = errors.New("the tool wrote more than 8 MiB of output")

const (
	outputLimit    = 8 << 20
	errorTailLimit = 64 << 10
	// floodLimit is how much is drained past outputLimit, so that a tool close
	// to its end gets to say why. One that writes more is ended: its writing
	// would pass for progress for ever.
	floodLimit = 1 << 20
)

// Result is what the tool wrote. Combined is both, interleaved as they came.
// Stderr is only ever the end of the error output, and so is Combined once the
// output bound is passed: the final lines say why the tool stopped.
type Result struct {
	Stdout, Stderr, Combined []byte
}

// Error is a failed run. Its text is the cause's, so a caller that adds the
// tool's output to it writes what it always did. Err is nil when the tool exited
// 0 but wrote text under AnyOutputIsFailure without passing the output bound.
type Error struct {
	Err    error
	Output string // What the tool wrote, trimmed

	cut bool // The context had ended
}

func (e *Error) Error() string {
	if e.Err == nil {
		return "the tool wrote: " + e.Output
	}
	return e.Err.Error()
}

func (e *Error) Unwrap() error { return e.Err }

// FileFailure says whether a failed run is the file's doing: the tool ran to the
// end and said so, by an exit status above 0 or by writing text under
// AnyOutputIsFailure. A run that was cut short (the context, a signal such as
// the OOM killer's, no tool on PATH) or that ran out of disk says nothing about
// the file.
func FileFailure(err error) bool {
	var failed *Error
	if !errors.As(err, &failed) || failed.cut || errors.Is(failed.Err, ErrOutput) || strings.Contains(failed.Output, "No space left on device") {
		return false
	}
	if failed.Err == nil {
		return true
	}
	var exited *exec.ExitError
	return errors.As(failed.Err, &exited) && exited.ExitCode() > 0 // -1 when a signal killed it.
}

// mediaEnvironment lists the parent variables a media tool may see: runtime
// lookup, temporary files, locale, fontconfig and VAAPI driver selection. The
// worker's settings and secrets stay out of the child.
var mediaEnvironment = []string{
	"PATH",
	"HOME",
	"TMPDIR", "TMP", "TEMP",
	"LANG", "LANGUAGE", "LC_ALL", "LC_CTYPE", "LC_MESSAGES", "LC_NUMERIC", "LC_TIME",
	"FONTCONFIG_FILE", "FONTCONFIG_PATH", "FONTCONFIG_SYSROOT",
	"XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_RUNTIME_DIR",
	"LIBVA_DRIVER_NAME", "LIBVA_DRIVERS_PATH",
}

// childEnvironment is the minimal environment for a media tool, preserving
// whether each allowlisted variable is absent, empty or set.
func childEnvironment() []string {
	env := make([]string, 0, len(mediaEnvironment))
	for _, name := range mediaEnvironment {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}
	return env
}

// Command is the tool's command, killed when ctx ends and, where the system
// allows, when this process dies. Start it with Start, never with cmd.Start.
func Command(ctx context.Context, tool string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Env = childEnvironment()
	dieWithParent(cmd)
	return cmd
}

// The kernel's death signal (Pdeathsig) fires when the thread that forked the
// child exits, not the process. So every child is forked by one goroutine that
// holds its thread for as long as the process lives, and no other goroutine
// that locks its thread and ends can take a tool with it.
var (
	forkOnce sync.Once
	forks    = make(chan fork)
)

type fork struct {
	cmd   *exec.Cmd
	reply chan error
}

// Start starts a command made by Command.
func Start(cmd *exec.Cmd) error {
	forkOnce.Do(func() {
		go func() {
			runtime.LockOSThread()
			for f := range forks {
				f.reply <- f.cmd.Start()
			}
		}()
	})
	reply := make(chan error, 1)
	forks <- fork{cmd, reply}
	return <-reply
}

// Run runs the tool to its end.
func Run(ctx context.Context, tool string, args []string, o Options) (Result, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if !o.OfTranscode && !o.Uncounted {
		extractions.Add(1)
		defer func() {
			endedAt.Store(time.Now().UnixNano())
			extractions.Add(-1)
		}()
	}
	if _, err := exec.LookPath("nice"); o.Background && err == nil {
		tool, args = "nice", append([]string{"-n", "19", tool}, args...)
	}
	cmd := Command(ctx, tool, args...)
	cmd.Dir, cmd.Stdin, cmd.WaitDelay = o.Dir, o.Stdin, o.WaitDelay
	captured := &outputCapture{flooded: func() { cancel(ErrOutput) }}
	cmd.Stdout = outputWriter{capture: captured}
	var sunk sinkFailure
	if o.Stdout != nil {
		cmd.Stdout = &sink{to: o.Stdout, failed: &sunk, end: cancel}
	}
	cmd.Stderr = outputWriter{capture: captured, stderr: true}
	err := Start(cmd)
	if err == nil {
		if o.AddressSpace > 0 {
			if limitErr := limitAddressSpace(cmd.Process.Pid, o.AddressSpace); limitErr != nil {
				cmd.Process.Kill() //nolint:errcheck // Waited below; the limit is why this run fails.
				err = limitErr
			}
		}
		if o.Stall > 0 {
			watched := make(chan struct{})
			defer close(watched)
			held, _ := ctx.Value(holdKey{}).(func() bool)
			go watchStall(watched, cmd.Process.Pid, o, held, func() { cancel(ErrStalled) })
		}
		// Reap the tool, whether it was limited away or left to run.
		if waitErr := cmd.Wait(); err == nil {
			err = waitErr
		}
	}
	if err != nil && errors.Is(context.Cause(ctx), ErrStalled) {
		err = ErrStalled
	}
	// The write that failed is why the tool was ended, whatever it died of.
	if failed := sunk.get(); failed != nil {
		err = failed
	}
	res, outputExceeded := captured.finish()
	if outputExceeded {
		err = errors.Join(err, ErrOutput)
	}
	text := strings.TrimSpace(string(res.Combined))
	if err != nil || (o.Output == AnyOutputIsFailure && text != "") {
		return res, &Error{Err: err, Output: text, cut: ctx.Err() != nil}
	}
	return res, nil
}

// sink gives a tool's standard output to Options.Stdout, and ends the tool at the first write that fails: left to
// run, it would block on a pipe nobody reads, and would be killed only when its own bound ended it.
type sink struct {
	to     io.Writer
	failed *sinkFailure
	end    context.CancelCauseFunc
}

func (s *sink) Write(data []byte) (int, error) {
	n, err := s.to.Write(data)
	if err != nil {
		s.failed.set(err)
		s.end(err)
	}
	return n, err
}

// sinkFailure is the first error a sink gave, which the goroutine copying the tool's output sets and Run reads.
type sinkFailure struct {
	mu  sync.Mutex
	err error
}

func (f *sinkFailure) set(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err == nil {
		f.err = err
	}
}

func (f *sinkFailure) get() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.err
}

// outputCapture drains a flooded tool without holding its discarded output, so
// the run can reach the final error lines.
type outputCapture struct {
	mu             sync.Mutex
	stdout, stderr []byte
	combined       []byte
	total          int
	outputExceeded bool
	drained        int    // Bytes written since the bound was passed.
	flooded        func() // Ends the run.
}

func (capture *outputCapture) write(stderr bool, data []byte) {
	capture.mu.Lock()
	defer capture.mu.Unlock()

	if !capture.outputExceeded && len(data) > outputLimit-capture.total {
		capture.outputExceeded = true
	}
	if !capture.outputExceeded {
		capture.total += len(data)
	} else if capture.drained += len(data); capture.drained > floodLimit {
		capture.flooded()
	}
	if stderr {
		capture.stderr = keepTail(capture.stderr, data, errorTailLimit)
	} else {
		capture.stdout = keepPrefix(capture.stdout, data, outputLimit)
	}
	if capture.outputExceeded {
		capture.combined = keepTail(capture.combined, data, errorTailLimit)
		return
	}
	capture.combined = keepPrefix(capture.combined, data, outputLimit)
}

func (capture *outputCapture) finish() (Result, bool) {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	return Result{Stdout: capture.stdout, Stderr: capture.stderr, Combined: capture.combined}, capture.outputExceeded
}

type outputWriter struct {
	capture *outputCapture
	stderr  bool
}

func (writer outputWriter) Write(data []byte) (int, error) {
	writer.capture.write(writer.stderr, data)
	return len(data), nil
}

func keepPrefix(kept, data []byte, limit int) []byte {
	remaining := limit - len(kept)
	if remaining <= 0 {
		return kept
	}
	return append(kept, data[:min(len(data), remaining)]...)
}

func keepTail(kept, data []byte, limit int) []byte {
	if len(data) >= limit {
		return append(kept[:0], data[len(data)-limit:]...)
	}
	excess := len(kept) + len(data) - limit
	if excess <= 0 {
		return append(kept, data...)
	}
	copy(kept, kept[excess:])
	kept = kept[:len(kept)-excess]
	return append(kept, data...)
}

// watchStall calls stalled once the process has made no progress for o.Stall,
// until done is closed.
func watchStall(done <-chan struct{}, pid int, o Options, held func() bool, stalled func()) {
	tick := time.NewTicker(max(o.Stall/10, 10*time.Millisecond))
	defer tick.Stop()
	last, since := int64(-1), time.Now()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
		}
		now := processIO(pid)
		if o.Progress != nil {
			now += o.Progress()
		}
		if now != last || held != nil && held() {
			last, since = now, time.Now()
		} else if time.Since(since) >= o.Stall {
			stalled()
			return
		}
	}
}

// processIO is the bytes the process has read and written, by the kernel's
// count; a number that changes every call where there is no count, so that no
// process is thought stalled for it.
func processIO(pid int) int64 {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/io")
	if err != nil {
		return time.Now().UnixNano()
	}
	var total int64
	for _, line := range strings.Split(string(data), "\n") {
		if name, value, ok := strings.Cut(line, ": "); ok && (name == "rchar" || name == "wchar") {
			n, _ := strconv.ParseInt(value, 10, 64)
			total += n
		}
	}
	return total
}
