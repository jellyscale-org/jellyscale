package mediatool_test

import (
	"bytes"
	"testing"

	"jellyscale/internal/mediatool"
)

const (
	keptOutput = 8 << 20
	keptErrors = 64 << 10
)

// A tool that floods its output can't take the worker's memory, and what it
// wrote is not taken for a whole answer.
func TestARunWhoseOutputPassesEightMiBFailsAndIsNotTheFilesFailure(t *testing.T) {
	for _, each := range []struct{ name, script string }{
		{"output, exit 0", `head -c 9000000 /dev/zero`},
		{"errors, exit 0", `head -c 9000000 /dev/zero >&2`},
		{"output, exit 1", `head -c 9000000 /dev/zero; exit 1`},
	} {
		t.Run(each.name, func(t *testing.T) {
			result, err := run(t, mediatool.WarningsAllowed, each.script)
			if err == nil {
				t.Fatal("a run past the output bound succeeded")
			}
			if mediatool.FileFailure(err) {
				t.Error("passing our bound was blamed on the file")
			}
			if held := max(len(result.Stdout), len(result.Stderr), len(result.Combined)); held > keptOutput {
				t.Errorf("%d bytes of output were kept; want at most %d", held, keptOutput)
			}
		})
	}
}

// The end of the error output says why a tool failed.
func TestAFloodedRunKeepsTheLastOfItsErrorOutput(t *testing.T) {
	result, err := run(t, mediatool.WarningsAllowed, `head -c 9000000 /dev/zero >&2; echo "the last cause" >&2; exit 1`)
	if err == nil {
		t.Fatal("the run succeeded")
	}
	if !bytes.HasSuffix(bytes.TrimSpace(result.Stderr), []byte("the last cause")) || len(result.Stderr) > keptErrors {
		t.Errorf("kept %d bytes of errors, ending %q; want at most %d ending with the last cause",
			len(result.Stderr), result.Stderr[max(len(result.Stderr)-40, 0):], keptErrors)
	}
}

func TestOutputUnderTheBoundIsKeptWhole(t *testing.T) {
	result, err := run(t, mediatool.WarningsAllowed, `head -c 7000000 /dev/zero`)
	if err != nil || len(result.Stdout) != 7_000_000 {
		t.Errorf("a run under the bound: %v, %d bytes kept; want all 7000000", err, len(result.Stdout))
	}
}
