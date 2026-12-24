package subtitles

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestDelayMovesCuesLater(t *testing.T) {
	if got, want := Delay("Dialogue: 0,0:00:02.00,0:00:30.00,Default,,0,0,0,,Line, with a clock 0:00:05.00", 7.5), "Dialogue: 0,0:00:09.50,0:00:37.50,Default,,0,0,0,,Line, with a clock 0:00:05.00"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := Delay("Dialogue: 0,0:00:00.00,0:00:01.00,Default,,0,0,0,,x", -0.5), "Dialogue: 0,0:00:00.00,0:00:00.50,Default,,0,0,0,,x"; got != want {
		t.Errorf("clamped: got %q, want %q", got, want)
	}
}

// Only an ffmpeg that ran to the end and found the data wrong makes a file
// permanently unreadable. One killed by a signal (the OOM killer's), or short
// of disk, says nothing about the file, so the same file is tried again later.
func TestOnlyAnErrorExitOnTheDataIsABadFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for name, c := range map[string]struct {
		script string
		bad    bool
	}{
		"killed by a signal": {"kill -9 $$", false},
		"disk full":          {"echo 'Error writing trailer: No space left on device' >&2; exit 1", false},
		"error status":       {"echo 'Invalid data found when processing input' >&2; exit 1", true},
		"complaint, exit 0":  {"echo 'truncated' >&2", true},
	} {
		if err := os.WriteFile(filepath.Join(dir, "ffmpeg"), []byte("#!/bin/sh\n"+c.script+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := Extract(context.Background(), "input.srt", 0)
		if err == nil || errors.Is(err, ErrBadFile) != c.bad {
			t.Errorf("%s: bad file %v, want %v (%v)", name, errors.Is(err, ErrBadFile), c.bad, err)
		}
	}
}
