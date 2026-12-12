//go:build integration

package transcode

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
)

// A selected text track whose WebVTT object is gone (swept, or stored before the
// pass wrote one) while its bundle stays is sent from the bundle: the viewer gets
// the same text, without a refusal and without another read of the film, even
// while the pass that stored it is fresh enough not to be run again.
func TestAWebVTTMissingBesideItsBundleIsSentFromTheBundle(t *testing.T) {
	testenv.FFmpeg(t)
	r := newRig(t, nil)
	source, assets := r.track(t)
	runs := countExtractions(t, "")
	r.worker(t, nil)
	jobs := r.jobs(t)
	jobs.Segments, jobs.SegmentsURI = assets, r.sources.Made

	read := func() string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		body, err := jobs.OpenWebVTT(ctx, ctx, r.spec.Item, source.ID, source.ETag, 2)
		if err != nil {
			t.Fatalf("the selected track: %v", err)
		}
		defer body.Close()
		text, err := io.ReadAll(body)
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	first := read()
	if !strings.HasPrefix(first, "WEBVTT") || !strings.Contains(first, "HIGH") {
		t.Fatalf("the extracted track is not the film's WebVTT: %q", first)
	}
	if err := assets.Delete(context.Background(), subtitles.WebVTTKey(source, 2)); err != nil {
		t.Fatal(err)
	}
	if again := read(); again != first {
		t.Errorf("with its WebVTT object gone the track reads %q, want the text first sent, %q", again, first)
	}
	if n := runs(); n != 1 {
		t.Errorf("the film was read %d times for its text tracks, want once", n)
	}
}
