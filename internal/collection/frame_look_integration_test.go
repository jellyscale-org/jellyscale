//go:build integration

package collection

// A PQ film whose first picture lies farther in than the packets the reader looks
// at, read by the real reader and the real ffprobe.

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"jellyscale/internal/testenv"
)

// pqFilmCutMidGroup is a PQ recording whose keyframes lie 1,500 frames apart and
// whose first group of pictures is cut short: the first picture a decoder can
// make is the keyframe about 1,490 packets in. A build that looks farther than
// that has to move the keyframe out of its reach.
func pqFilmCutMidGroup(t *testing.T, codec string) []byte {
	t.Helper()
	testenv.FFmpeg(t)
	encoders := map[string][]string{
		"hevc": {"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "keyint=1500:min-keyint=1500:scenecut=0:open-gop=0:log-level=error"},
		"av1":  {"-c:v", "libsvtav1", "-preset", "12", "-g", "1500", "-svtav1-params", "scd=0"},
	}
	hdr := []string{"-vf", "setparams=color_primaries=bt2020:color_trc=smpte2084:colorspace=bt2020nc", "-pix_fmt", "yuv420p10le"}
	folder := t.TempDir()
	whole, cut := filepath.Join(folder, "whole.mkv"), filepath.Join(folder, "cut.mkv")
	args := append([]string{"-f", "lavfi", "-i", "testsrc2=size=128x72:rate=24:duration=75"}, encoders[codec]...)
	for _, made := range [][]string{append(append(args, hdr...), whole), {"-i", whole, "-c", "copy", "-bsf:v", `noise=drop=lt(n\,10)`, cut}} {
		if out, err := testenv.Command(t, "ffmpeg", append([]string{"-nostdin", "-v", "error"}, made...)...).CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg: %v: %s", err, out)
		}
	}
	// The fixture has to be what this says it is, or the checks prove nothing.
	flags, err := testenv.Command(t, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=flags", "-of", "csv=p=0", cut).Output()
	if err != nil {
		t.Fatal(err)
	}
	for number, line := range bytes.Split(bytes.TrimSpace(flags), []byte("\n")) {
		if bytes.HasPrefix(line, []byte("K")) && number < 1000 {
			t.Fatalf("the first keyframe of the fixture is packet %d; want one beyond any look the reader could take", number)
		}
	}
	body, err := os.ReadFile(cut)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

// decodesBeforeItsKeyframe says whether this ffmpeg's decoder makes a picture
// from the packets before the keyframe, as ffmpeg 6.1's HEVC decoder does: then
// any look finds one, and there is no limit to hit. A thousand packets is
// farther than any look the reader could take.
func decodesBeforeItsKeyframe(t *testing.T, film []byte) bool {
	t.Helper()
	file := filepath.Join(t.TempDir(), "film.mkv")
	if err := os.WriteFile(file, film, 0o644); err != nil {
		t.Fatal(err)
	}
	frames, err := testenv.Command(t, "ffprobe", "-v", "quiet", "-select_streams", "v:0", "-read_intervals", "%+#1000",
		"-show_frames", "-show_entries", "frame=key_frame", "-of", "csv=p=0", file).Output()
	if err != nil {
		t.Fatal(err)
	}
	return len(bytes.TrimSpace(frames)) > 0
}

// failureLines is what the operator's report says of the files that could not be
// read.
func failureLines(t *testing.T, reader *Reader) string {
	t.Helper()
	var said strings.Builder
	tx, err := reader.Pool.Begin(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if err := printReadingFailures(context.Background(), tx, &said); err != nil {
		t.Fatal(err)
	}
	return said.String()
}

// The reader's look for the first picture is one of its own limits. A film it
// stops on there is told to the operator as that limit, never as damaged and
// never as a failure that is tried again, and is read again only when the limit
// is raised or the reader changes.
func TestAPQFilmWhoseFirstPictureLiesBeyondTheLookIsReportedAsOurLimitAndNotReadAgainWithoutEnd(t *testing.T) {
	for _, codec := range []string{"hevc", "av1"} {
		t.Run(codec, func(t *testing.T) {
			pool := tracedPool(t, nil)
			film := pqFilmCutMidGroup(t, codec)
			reader, copies := listedFilm(t, pool, film, "film.mkv")
			ctx := context.Background()
			before := raisedLimits
			t.Cleanup(func() { raisedLimits = before })

			job, err := reader.claimFirstRead(ctx)
			if err != nil || job == nil {
				t.Fatalf("claiming the first read: %v, %v", job, err)
			}
			reader.check(ctx, *job)

			if decodesBeforeItsKeyframe(t, film) {
				if !holds(t, pool, "EXISTS (SELECT 1 FROM checked_sources WHERE id = $1::uuid AND reading_state = 'read')", copies[0]) {
					t.Error("this decoder makes pictures before the keyframe, and the film was not read")
				}
				return
			}

			var state, reason, limit string
			var retried bool
			err = pool.QueryRow(ctx, `SELECT state, COALESCE(reason, ''), COALESCE(failed_limit, ''), retry_at IS NOT NULL
				FROM readings WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)`, copies[0]).Scan(&state, &reason, &limit, &retried)
			if err != nil {
				t.Fatalf("the check stored no reading: %v", err)
			}
			if state != "failed" || reason != "over-limit" {
				t.Fatalf("the film is %q (%q); want failed as over-limit", state, reason)
			}
			// Time and memory are tried again on their own; the look is not either of them.
			if limit == "" || limit == "time" || limit == "memory" || retried {
				t.Errorf("the film's limit is %q and a retry is set (%v); want the look's own, not tried again", limit, retried)
			}
			said := failureLines(t, reader)
			for _, want := range []string{"passes jellyscale's limit on " + limit, "this does not mean the file is damaged", "It is read again when the limit is raised."} {
				if !strings.Contains(said, want) {
					t.Errorf("the report does not say %q:\n%s", want, said)
				}
			}
			if strings.Contains(said, "It is tried again.") || strings.Contains(said, "reading it failed") {
				t.Errorf("the report says a film stopped at our limit is tried again or failed:\n%s", said)
			}

			// Nothing here changes the film, the limit or the reader. However long it waits, it is not taken.
			madeDue(t, pool)
			if again := takeEverythingDue(t, reader); again != 0 {
				t.Fatalf("the reader took the film again (%d times) with nothing changed", again)
			}

			// Only a raised limit has it read again, once.
			raisedLimits = map[string]int64{limit: limitsRevision() + 1}
			if again := takeEverythingDue(t, reader); again != 1 {
				t.Errorf("with the limit %q raised, the film was read %d times; want once", limit, again)
			}
			if again := takeEverythingDue(t, reader); again != 0 {
				t.Errorf("after that, the film was read %d more times with nothing changed", again)
			}

			// And a newer reader.
			run(t, pool, "UPDATE readings SET reader = 0, claimed_reader = 0 WHERE state = 'failed'")
			if again := takeEverythingDue(t, reader); again != 1 {
				t.Errorf("with a newer reader, the film was read %d times; want once", again)
			}
			if again := takeEverythingDue(t, reader); again != 0 {
				t.Errorf("after that, the film was read %d more times with nothing changed", again)
			}
		})
	}
}
