//go:build integration

package main_test

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"

	"jellyscale/internal/collection"
	"jellyscale/internal/media"
	"jellyscale/internal/playback"
	"jellyscale/internal/spec"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

const (
	browserStatement = `{"delivery":["file","hls"],"file":{"containers":["mp4"],"choosesAudio":true,"subtitlesByContainer":{}},
		"video":[{"codec":"h264","profiles":["high"],"maxLevel":52,"maxWidth":1920,"maxHeight":1080,"maxFrameRate":60,"ranges":["sdr"]}],
		"audio":[{"codec":"aac","maxChannels":2}]}`
	tvStatement = `{"delivery":["file","hls"],"file":{"containers":["mp4"],"choosesAudio":true,"subtitlesByContainer":{}},
		"video":[{"codec":"h264","profiles":["high"],"maxLevel":52,"maxWidth":1920,"maxHeight":1080,"maxFrameRate":60,"ranges":["sdr"]}],
		"audio":[{"codec":"dts","maxChannels":8}]}`
)

type explainedPlays struct {
	Capacity string `json:"capacity"`
	Plays    []struct {
		Title    string               `json:"title"`
		Year     int                  `json:"year"`
		Playback string               `json:"playback"`
		Explain  playback.Explanation `json:"explain"`
	} `json:"plays"`
}

// The operator asks why a Play chose how a film reached a device, and how
// another device would be treated. Neither answer names a viewer, a file or a
// link.
func TestOperatorExplainsAPlayAndSimulatesAnotherDevice(t *testing.T) {
	database := servertest.NewDatabase(t)
	pool := operatorPool(t, database)
	ctx := context.Background()

	const lengthMs, ticksPerMs = 600_000, 10_000
	item, copyID, readingID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	reading, err := json.Marshal(media.Reading{
		Picture: &media.Picture{Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080, BitDepth: 8, FrameRate: 24, LengthMs: lengthMs},
		Tracks:  []media.Track{{Index: 1, Kind: "audio", Codec: "dts", Profile: "DTS-HD MA", Channels: 8, SampleRate: 48000, Language: "eng", Default: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var keyframes []int64
	for tick := int64(0); tick < lengthMs*ticksPerMs; tick += 2000 * ticksPerMs {
		keyframes = append(keyframes, tick)
	}
	insertTitle(t, pool, item, "Explain Tide", 1)
	if _, err := pool.Exec(ctx, `WITH read AS (INSERT INTO readings (id, kind, content_identity, fingerprint, media_source_id, token, track_list_id, state,
				keyframe_state, container, length_ms, start_ms, tracks, chapters, keyframes, video_end, reader, peak_bps, video_peak_bps, init_bytes, peak_exact)
			VALUES ($3, 'video', 'identity', 'f', $2, 'etag', $4, 'read', 'read', 'mp4', $5, 0, $6, '[]', $7, $8, 1, 8000000, 7000000, 1000, true))
		INSERT INTO media_sources (id, item_id, location, store_key, object_etag, size, content_identity, read_key, state, reading_id, checked_token, seen_token)
		VALUES ($2, $1, 'private-location', 'private-folder/Private Title.mp4', 'etag', 600000000, 'identity', '', 'present', $3, 'etag', 'etag')`,
		item, copyID, readingID, uuid.NewString(), lengthMs, reading, keyframes, int64(lengthMs*ticksPerMs)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO transcode_nodes (id, roles, store, slots, cores, locked, output_version, memory_budget, scratch_budget)
		VALUES ('worker-1', 'worker', '', 8, 64, false, $1, 1099511627776, 1099511627776)`, spec.OutputVersion); err != nil {
		t.Fatal(err)
	}
	account, profile, device := uuid.NewString(), uuid.NewString(), uuid.NewString()
	insertAccount(t, pool, account, "Private Person")
	insertProfile(t, pool, profile, account, "Private Person")
	insertDevice(t, pool, device, account, profile, "android-mobile", "Private Phone")

	versions, err := collection.Versions(ctx, pool, item)
	if err != nil || len(versions) != 1 {
		t.Fatalf("the seeded film has versions %v (%v)", versions, err)
	}
	var browser playback.Device
	if err := json.Unmarshal([]byte(browserStatement), &browser); err != nil {
		t.Fatal(err)
	}
	service := &playback.Service{Pool: pool, Silence: playback.Silence, Log: slog.New(slog.DiscardHandler), Making: &transcode.Jobs{Pool: pool}}
	started, err := service.Start(ctx, playback.Who{AccountID: account, ProfileID: profile, DeviceID: device},
		playback.Request{TitleID: item, Versions: versions, Device: browser})
	if err != nil {
		t.Fatal(err)
	}

	// Stand-ins for the media tools, first on the path, leave a mark if one runs.
	tools, ran := t.TempDir(), filepath.Join(t.TempDir(), "ran")
	for _, tool := range []string{"ffmpeg", "ffprobe"} {
		if err := os.WriteFile(filepath.Join(tools, tool), []byte("#!/bin/sh\ntouch '"+ran+"'\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	env := servertest.Env(database.Password, "PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"))
	config := servertest.ConfigFile(t, servertest.Settings(t, database, "127.0.0.1:0"))
	said := strings.Builder{}
	run := func(args ...string) explainedPlays {
		t.Helper()
		code, out := runCommand(t, env, args...)
		said.WriteString(out)
		var answer explainedPlays
		if code != 0 {
			t.Fatalf("%v exited %d:\n%s", args, code, out)
		}
		if err := json.Unmarshal([]byte(out), &answer); err != nil {
			t.Fatalf("%v answered what is not JSON (%v):\n%s", args, err, out)
		}
		return answer
	}
	statement := func(name, content string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}

	kept := run("playback", "explain", "--config", config, "--title", "explain tide")
	if len(kept.Plays) != 1 || kept.Plays[0].Title != "Explain Tide" || kept.Plays[0].Year != 2004 || kept.Plays[0].Playback != started.ID ||
		kept.Plays[0].Explain.Delivery == nil || kept.Plays[0].Explain.Delivery.Way != "audio-conversion" {
		t.Errorf("the kept Plays are %+v; want the audio conversion of playback %s", kept.Plays, started.ID)
	}
	for device, way := range map[string]string{browserStatement: "audio-conversion", tvStatement: "file"} {
		dry := run("playback", "simulate", "--config", config, "--title", "explain tide", "--device", statement("device.json", device))
		if !strings.HasPrefix(dry.Capacity, "snapshot at ") {
			t.Errorf("the dry run labels its capacity %q; want a snapshot", dry.Capacity)
		}
		if len(dry.Plays) != 1 || dry.Plays[0].Explain.Delivery == nil || dry.Plays[0].Explain.Delivery.Way != way {
			t.Errorf("the dry run answers %+v; want the film sent as %s", dry.Plays, way)
		}
	}
	for _, private := range []string{"private-location", "private-folder", "Private", "private-person", "example.test",
		started.Secret, account, profile, device} {
		if strings.Contains(said.String(), private) {
			t.Errorf("an operator's answer holds %q:\n%s", private, said.String())
		}
	}
	var plays int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM playbacks").Scan(&plays); err != nil || plays != 1 {
		t.Errorf("after the dry runs there are %d playbacks (%v); want the one that was played", plays, err)
	}

	if _, err := os.Stat(ran); !errors.Is(err, fs.ErrNotExist) {
		t.Error("an operator's question ran a media tool")
	}

	// A statement the server would not wholly understand is refused, not
	// answered as though the unknown part had been weighed.
	misspelled := statement("misspelled.json", strings.Replace(browserStatement, `"audio"`, `"audios"`, 1))
	code, out := runCommand(t, env, "playback", "simulate", "--config", config, "--title", "explain tide", "--device", misspelled)
	if code != 1 || !strings.Contains(out, "audios") {
		t.Errorf("a misspelled device statement exited %d and said:\n%s", code, out)
	}
}
