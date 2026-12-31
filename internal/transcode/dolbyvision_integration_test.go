//go:build integration

package transcode

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/media"
	playback "jellyscale/internal/spec"
	"jellyscale/internal/testenv"
)

// A re-encode of a Dolby Vision film is plain H.264, so its init segment must
// not carry the source's Dolby Vision configuration. ffmpeg 6.1 copies it into
// the output when told -strict -2, and Chrome then never starts the video.
func TestReencodedDolbyVisionCarriesNoDolbyVisionBox(t *testing.T) {
	work := t.TempDir()
	source := filepath.Join(work, "p5.mp4")
	if err := testenv.MakeHDRFilm(source, testenv.HDRFilm{Base: "pq", DVProfile: 5, Seconds: 4}); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(source); !bytes.Contains(data, []byte("dvcC")) {
		t.Fatal("the source has no dvcC box, so this test proves nothing")
	}
	for _, audio := range []string{"", "aac"} {
		dir := t.TempDir()
		spec := playback.Spec{AudioIndex: 1, VideoBitrate: 1_000_000, Width: 640, Height: 360, AudioCopy: audio}
		cmd, err := Command(context.Background(), source, spec, 0, dir, "", nil, x264, gpuDecode{})
		if err != nil {
			t.Fatal(err)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg: %v\n%s", err, out)
		}
		init, err := os.ReadFile(filepath.Join(dir, "init.mp4"))
		if err != nil {
			t.Fatal(err)
		}
		for _, box := range []string{"dvcC", "dvvC"} {
			if bytes.Contains(init, []byte(box)) {
				t.Errorf("audio copy %q: the H.264 init segment carries a %s box", audio, box)
			}
		}
	}
}

func TestWorkerRefusesNoBaseLayerDolbyVisionVideoJob(t *testing.T) {
	for _, tc := range []struct {
		name   string
		recode string
		dv     *media.DolbyVision
	}{
		{name: "dv5 reencode", dv: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 0}},
		{name: "dv5 recode fallback", recode: "hevc", dv: &media.DolbyVision{Profile: 5, Level: 6, Compatibility: 0}},
		{name: "dv8.0 recode fallback", recode: "hevc", dv: &media.DolbyVision{Profile: 8, Level: 6, Compatibility: 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t, nil)
			r.copied(t, "film.mkv")
			var readingRaw string
			if err := r.pool.QueryRow(context.Background(), "SELECT tracks::text FROM readings WHERE id = (SELECT reading_id FROM media_sources WHERE id = $1::uuid)", r.spec.Source).Scan(&readingRaw); err != nil {
				t.Fatal(err)
			}
			var reading media.Reading
			if err := json.Unmarshal([]byte(readingRaw), &reading); err != nil {
				t.Fatal(err)
			}
			reading.Picture.DolbyVision = tc.dv
			raw, err := json.Marshal(reading)
			if err != nil {
				t.Fatal(err)
			}
			r.updateReadings(t, "tracks = $1::jsonb", string(raw))
			if tc.recode != "" {
				r.updateReadings(t, "dropped_keyframes = keyframes, keyframes = '{}'")
				r.spec = r.spec.Recoded(tc.recode, "")
			} else {
				r.spec.Copy = false
				r.spec.VideoBitrate = 1_000_000
			}
			r.hash = r.spec.Hash()
			r.worker(t, nil)
			_, err = r.fetch(t, r.jobs(t), psid(0), 0)
			if err == nil {
				t.Fatal("expected worker to refuse Dolby Vision picture with no base layer")
			}
			waitFor(t, "the refused job to fail", 30*time.Second, func() bool {
				return r.count(t, "SELECT count(*) FROM transcode_jobs WHERE state = 'failed'") == 1
			})
			if reason := mustScalar(t, r, "SELECT error FROM transcode_jobs"); !strings.Contains(reason, "no base layer") {
				t.Fatalf("unexpected failure reason %q", reason)
			}
			if fault := mustScalar(t, r, "SELECT COALESCE(fault, '') FROM transcode_jobs"); fault != "" {
				t.Fatalf("unexpected job fault %q (want empty)", fault)
			}
			if n := r.count(t, "SELECT count(*) FROM copy_failures"); n != 0 {
				t.Fatalf("expected 0 copy_failures rows, got %d", n)
			}
		})
	}
}
