//go:build integration

package playback_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/testenv/servertest"
)

// preparing sets the films location to prepare its 4K and HDR versions as 1080p renditions.
func preparing(deploy *rig) {
	deploy.lines = append(deploy.lines, "location.films.prepare = 1080p")
}

// uhd is an HEVC film of 3840×2160, in HDR10 or standard range, with one stereo AAC track.
func uhd(t *testing.T, color string, seconds int, hdr bool) []byte {
	t.Helper()
	params, format := "keyint=48:log-level=error", "yuv420p"
	if hdr {
		params += ":colorprim=bt2020:colormatrix=bt2020nc:transfer=smpte2084:hdr10=1:master-display=G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1):max-cll=1000,400"
		format = "yuv420p10le"
	}
	return made(t, ".mp4",
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=%s:size=3840x2160:rate=24:duration=%d", color, seconds),
		"-f", "lavfi", "-i", fmt.Sprintf("sine=duration=%d", seconds),
		"-map", "0:v", "-map", "1:a", "-pix_fmt", format,
		"-c:v", "libx265", "-preset", "ultrafast", "-tag:v", "hvc1", "-x265-params", params, "-c:a", "aac")
}

// The 4K and HDR films of a location that prepares are made ahead as 1080p SDR renditions, and a Play that would have
// had them re-encoded plays the rendition from its stored segments: with no worker left at all, so no job is asked for
// and none needs room, every segment is served, as H.264 in standard range. The Play starts the rendition's keep
// again, and the playback is never ended for falling behind, though nothing is being made while it plays.
func TestPreparedRenditionsPlayWithNoWorkerFromTheirStoredSegments(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Quiet Harbour (2004).mp4": hdr1080(t, "navy", 9),
		"Tall Lantern (2004).mp4":  uhd(t, "teal", 9, false),
		"Far Meadow (2004).mp4":    uhd(t, "maroon", 9, true),
	}, withOptions(rigOptions{workerCores: 2, sweepEvery: 500 * time.Millisecond}), preparing)
	servertest.WaitUntil(t, "the films' renditions to be prepared", func() bool {
		return deploy.count("SELECT count(*) FROM prepared_renditions WHERE ready_at IS NOT NULL") == 3
	})
	deploy.worker.Terminate()
	if n := deploy.count("SELECT count(*) FROM transcode_jobs WHERE NOT prepare"); n != 0 {
		t.Fatalf("%d jobs other than the renditions' before any Play", n)
	}
	deploy.sql("UPDATE prepared_renditions SET kept_at = now() - interval '20 days'")

	for _, c := range []struct {
		title, range_ string
		device        map[string]any
	}{
		{"Quiet Harbour", "hdr", mp4Browser()},
		{"Tall Lantern", "sdr", mp4Browser()},
		{"Far Meadow", "hdr", cappedAt(1920, 1080, 40)},
	} {
		t.Run(c.title, func(t *testing.T) {
			playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID(c.title), "device": c.device})
			if deploy.count(`SELECT count(*) FROM playbacks p JOIN prepared_renditions r ON r.spec_hash = p.plan->'streams'->'p'->>'hash'
				WHERE p.id = $1::uuid AND (p.plan->'streams'->'p'->'spec'->>'Prepared')::boolean
					AND r.kept_at > now() - interval '1 minute'`, playing.ID) != 1 {
				t.Fatal("the Play did not select the film's prepared rendition, or did not start its keep again")
			}
			whole := deploy.whole(playing)
			if got := probed(t, whole, "v:0", "stream=codec_name,width,height"); got != "h264,1920,1080" {
				t.Errorf("the rendition's picture is %q, want h264,1920,1080", got)
			}
			if got := probed(t, whole, "v:0", "stream=color_transfer"); strings.Contains(got, "smpte2084") {
				t.Errorf("the rendition is still in PQ: %q", got)
			}
		})
	}
	if n := deploy.count("SELECT count(*) FROM transcode_jobs WHERE NOT prepare"); n != 0 {
		t.Errorf("playing the renditions asked for %d jobs", n)
	}

	// A day after, the prepare jobs' rows are gone, so nothing says how far the rendition is made; a report over a
	// span past the window must not take that for a conversion that fell behind.
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Quiet Harbour"), "device": mp4Browser()})
	deploy.sql("DELETE FROM transcode_jobs WHERE prepare")
	deploy.reportedLive(playing.ID, 0)
	deploy.sql(`UPDATE playbacks SET made_ms = 0, made_at = now() - interval '1 minute' WHERE id = $1::uuid`, playing.ID)
	if got := deploy.report(deploy.credential, playing.ID, 4_000); got.status != http.StatusNoContent || endsSoon(got) != "" {
		t.Errorf("a report on the rendition: %d %q %s, want it live", got.status, endsSoon(got), got.body)
	}
	if n := deploy.count("SELECT count(*) FROM playbacks WHERE id = $1::uuid AND ended_at IS NULL", playing.ID); n != 1 {
		t.Fatal("the playback of the rendition ended")
	}
	// Once the sweep has removed the rendition, what the viewer plays is made again while it waits, and is judged as
	// any re-encode: with no worker to make it, the playback ends.
	deploy.sql("DELETE FROM prepared_renditions WHERE spec_hash = (SELECT plan->'streams'->'p'->>'hash' FROM playbacks WHERE id = $1::uuid)", playing.ID)
	deploy.sql(`UPDATE playbacks SET made_ms = 0, made_at = now() - interval '1 minute' WHERE id = $1::uuid`, playing.ID)
	if got := deploy.report(deploy.credential, playing.ID, 8_000); got.status != http.StatusGone {
		t.Errorf("a report on a removed rendition that nothing makes: %d %s, want the playback ended", got.status, got.body)
	}
}
