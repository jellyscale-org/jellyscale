package transcode

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A read with little stream analysis may leave out a packet's time that the longer read works out, and the
// frame it would then answer with can still be close enough to look right.
func TestSeekProbeReadsAgainWhenAPacketHasNoTime(t *testing.T) {
	bin := t.TempDir()
	// The short read is the one told to analyze little.
	script := `#!/bin/sh
case "$*" in
*-probesize*) printf 'N/A\n5.200000\n' ;;
*) printf '5.000000\n5.200000\n' ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ffprobe"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	frame, err := firstFrameAt(context.Background(), "film.mkv", 5)
	if err != nil || frame != 5 {
		t.Fatalf("firstFrameAt = %v, %v, want the frame at 5 that the longer read finds", frame, err)
	}
}
