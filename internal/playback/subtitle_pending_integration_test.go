//go:build integration

package playback_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"jellyscale/internal/library"
	"jellyscale/internal/subtitles"
	"jellyscale/internal/testenv"
	"jellyscale/internal/transcode"
)

func TestSelectedSubtitlePendingDoesNotWarnOrCountRefusals(t *testing.T) {
	hdr := labelled(t, testenv.HDRFilm{Base: "pq"})
	films := map[string][]byte{"Quiet Harbor (2004).mp4": hdr}
	for name, data := range subtitleFilesBeside("Quiet Harbor (2004)") {
		films[name] = data
	}
	deploy := started(t, films, withOptions(rigOptions{
		segmentHold: 150 * time.Millisecond,
		countWindow: 50 * time.Millisecond,
	}))
	cfg := deploy.readConfig()
	pool := deploy.openPool(cfg)
	stores, _ := deploy.openStores(cfg)
	assets := stores[cfg.Made]

	titleID := deploy.filmID("Quiet Harbor")
	picked := deploy.subtitleFileIn(titleID, "eng")
	source, found, err := (&library.Sources{Pool: pool, Made: cfg.Made}).Source(context.Background(), titleID, "")
	if err != nil || !found {
		t.Fatalf("source: found=%v err=%v", found, err)
	}
	subIndex := -1
	for _, s := range source.Streams {
		if s.IsExternal && s.IsTextSubtitleStream && s.Language == "eng" {
			subIndex = s.Index
			break
		}
	}
	if subIndex < 0 {
		t.Fatalf("no external English text subtitle stream in %+v", source.Streams)
	}
	jobKey := subtitles.Key(source, subIndex)
	const workerID = "synthetic-subtitle-worker"
	if _, err := pool.Exec(context.Background(), `INSERT INTO transcode_nodes (id, roles, seen_at, draining, slots)
		VALUES ($1, 'worker', now(), false, 1)
		ON CONFLICT (id) DO UPDATE SET roles = 'worker', seen_at = now(), draining = false`, workerID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM transcode_nodes WHERE id = $1`, workerID)
	})
	if _, err := pool.Exec(context.Background(), `INSERT INTO subtitle_jobs (key, kind, item_id, source_id, idx, state, worker, lease_expires_at)
		VALUES ($1, 'track', $2, $3, $5, 'running', $4, now() + interval '1 minute')
		ON CONFLICT (key) DO UPDATE SET state = 'running', worker = $4, error = NULL, permanent = false, ended_at = NULL, lease_expires_at = now() + interval '1 minute'`,
		jobKey, titleID, source.ID, workerID, subIndex); err != nil {
		t.Fatal(err)
	}

	var got struct {
		converted
	}
	deploy.decode(deploy.play(deploy.credential, map[string]any{
		"titleId":         titleID,
		"subtitleTrackId": picked,
		"device":          hevcPlayer([]string{"file", "hls"}, []string{"hdr10"}, []int{}),
	}), http.StatusCreated, &got)
	subPath := got.in("subtitles/selected.vtt")

	// Two consecutive polls during an active extraction return 503 + Retry-After: 1.
	for attempt := range 2 {
		resp := fetch(t, deploy.base, subPath, nil)
		if resp.status != http.StatusServiceUnavailable || resp.header.Get("Retry-After") != "1" {
			t.Fatalf("attempt %d: status=%d Retry-After=%q body=%s, want 503 Retry-After: 1",
				attempt+1, resp.status, resp.header.Get("Retry-After"), resp.body)
		}
	}

	// Verify client cancellation while active returns promptly without warning.
	hub := &transcode.Hub{Pool: pool, Log: deploy.inProcessLogger()}
	hubCtx, stopHub := context.WithCancel(context.Background())
	hubDone := make(chan struct{})
	go func() {
		defer close(hubDone)
		hub.Run(hubCtx)
	}()
	t.Cleanup(func() {
		stopHub()
		<-hubDone
	})
	wake, unsubscribe := hub.Subscribe("subtitle")
	defer unsubscribe()
	ready := make(chan struct{})
	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			transcode.Notify(hubCtx, pool, "subtitle")
			select {
			case <-wake:
				close(ready)
				return
			case <-hubCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("hub did not begin receiving subtitle notifications")
	}

	reqCtx, cancelReq := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, deploy.base+subPath, nil)
	if err != nil {
		t.Fatal(err)
	}
	reqDone := make(chan error, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		reqDone <- err
	}()
	select {
	case <-wake:
	case <-time.After(2 * time.Second):
		t.Fatal("subtitle request did not enter wait")
	}
	cancelReq()
	if err := <-reqDone; err == nil {
		t.Fatal("expected canceled subtitle request to fail with client cancellation")
	}

	// Complete the extraction and verify clean 200 text/vtt response.
	const vtt = "WEBVTT\n\n00:00.000 --> 00:01.000\nslow cue\n"
	if err := assets.Put(context.Background(), subtitles.WebVTTKey(source, subIndex), strings.NewReader(vtt)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `UPDATE subtitle_jobs SET state = 'done', ended_at = now() WHERE key = $1`, jobKey); err != nil {
		t.Fatal(err)
	}
	transcode.Notify(context.Background(), pool, "subtitle")
	okResp := fetch(t, deploy.base, subPath, nil)
	if okResp.status != http.StatusOK || !strings.Contains(string(okResp.body), "slow cue") {
		t.Fatalf("after done: status=%d body=%s, want 200 with slow cue", okResp.status, okResp.body)
	}

	// Trigger a permanent failure on a fresh key state (delete stored files first)
	// and verify 422 track-unavailable, which also flushes the refusal count window.
	if err := assets.Delete(context.Background(), subtitles.WebVTTKey(source, subIndex)); err != nil {
		t.Fatal(err)
	}
	_ = assets.Delete(context.Background(), subtitles.Key(source, subIndex))
	if _, err := pool.Exec(context.Background(), `UPDATE subtitle_jobs SET state = 'failed', permanent = true, error = 'corrupt track', ended_at = now() WHERE key = $1`, jobKey); err != nil {
		t.Fatal(err)
	}
	permResp := fetch(t, deploy.base, subPath, nil)
	if permResp.status != http.StatusUnprocessableEntity {
		t.Fatalf("permanent failure status=%d body=%s, want 422", permResp.status, permResp.body)
	}

	logsNow := func() string {
		var b strings.Builder
		for _, buf := range deploy.inProcessLogs {
			b.WriteString(buf.String())
		}
		return b.String()
	}
	waitForLog := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for !strings.Contains(logsNow(), want) {
			if time.Now().After(deadline) {
				t.Fatalf("expected %q in logs:\n%s", want, logsNow())
			}
			<-ticker.C
		}
	}
	waitForLog("with reason track-unavailable in the last minute.")
	out := logsNow()
	if strings.Contains(out, "a selected subtitle could not be read") {
		t.Fatalf("unexpected subtitle warning during pending/canceled/permanent flow:\n%s", out)
	}
	if strings.Contains(out, "with reason unavailable in the last minute.") {
		t.Fatalf("unexpected unavailable refusal count during pending/canceled flow:\n%s", out)
	}

	// Now verify a genuine transient failure DOES warn and DOES count unavailable.
	if _, err := pool.Exec(context.Background(), `UPDATE subtitle_jobs SET state = 'failed', permanent = false, error = 'store blip', ended_at = now() WHERE key = $1`, jobKey); err != nil {
		t.Fatal(err)
	}
	failResp := fetch(t, deploy.base, subPath, nil)
	if failResp.status != http.StatusServiceUnavailable || failResp.header.Get("Retry-After") != "1" {
		t.Fatalf("transient failure status=%d Retry-After=%q body=%s, want 503 Retry-After: 1",
			failResp.status, failResp.header.Get("Retry-After"), failResp.body)
	}
	waitForLog("Refused 1 with reason unavailable in the last minute.")
	if !strings.Contains(logsNow(), "a selected subtitle could not be read") {
		t.Fatalf("expected warning log for transient failure:\n%s", logsNow())
	}
}
