//go:build integration

package playback_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync"
	"testing"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/people"
	playbacks "jellyscale/internal/playback"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
	"jellyscale/internal/transcode"
)

// apiReplica starts an in-process api replica of its own, its database reached
// through proxy when one is given, and returns its address: a report sent
// there is served by a different service and pool than one sent elsewhere,
// and what it logs is in its buffer before it answers, so a count taken after
// both answers is whole.
func (deploy *rig) apiReplica(proxy *testenv.DBProxy) string {
	deploy.t.Helper()
	t := deploy.t
	lines := deploy.lines
	if proxy != nil {
		host, port, err := net.SplitHostPort(proxy.Addr())
		if err != nil {
			t.Fatal(err)
		}
		lines = servertest.WithSetting(t, lines, "database.host", host)
		lines = servertest.WithSetting(t, lines, "database.port", port)
	}
	cfg, err := config.Read(servertest.ConfigFile(t, lines))
	if err != nil {
		t.Fatal(err)
	}
	pool := deploy.openPool(cfg)

	sealKey, err := base64.RawURLEncoding.DecodeString(deploy.envValue("JELLYSCALE_IDENTITY_SEAL_KEY"))
	if err != nil || len(sealKey) != 32 {
		t.Fatalf("invalid seal key in rig env: %v", err)
	}
	log := deploy.inProcessLogger()
	signIns, err := people.New(pool, people.Settings{
		Identity:      cfg.Identity,
		PublicAddress: cfg.PublicAddress,
		ClientSecret:  deploy.envValue("JELLYSCALE_IDENTITY_CLIENT_SECRET"),
		SealKey:       sealKey,
		Log:           log,
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := &playbacks.Service{
		Pool:         pool,
		Silence:      playbacks.Silence,
		AccountLimit: cfg.PlaybackAccountLimit,
		Making:       &transcode.Jobs{Pool: pool, SegmentsURI: cfg.Made, StoreFailing: playbacks.StoreFailing},
		StoreFailing: playbacks.StoreFailing,
		JoinWait:     deploy.opts.joinWait,
		JoinTicks:    deploy.opts.joinTicks,
		Log:          log,
	}
	server, err := contract.New(&contract.Dependencies{
		DB:            pool,
		People:        signIns,
		PublicAddress: cfg.PublicAddress,
		Playback:      svc,
		Log:           log,
	})
	if err != nil {
		t.Fatal(err)
	}
	server.Ready()

	httpServer, conns := contract.NewHTTPServer(server, contract.ServerLimits{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- httpServer.Serve(conns.Wrap(listener)) }()
	t.Cleanup(func() {
		_ = httpServer.Close()
		if err := <-served; !errors.Is(err, http.ErrServerClosed) {
			t.Errorf("in-process api replica stopped: %v", err)
		}
	})
	return "http://" + listener.Addr().String()
}

// reportTo reports the position to the api at base.
func reportTo(t *testing.T, base, credential, playbackID string, positionMs int64) answer {
	t.Helper()
	body, err := json.Marshal(map[string]any{"positionMs": positionMs, "paused": false})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, base+"/api/v1/playbacks/"+playbackID+"/reports", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+credential)
	return do(t, request)
}

// Two concurrent reports of one playback, served by two api replicas, warn
// falling behind once for the stall, never twice and never not at all: the
// first replica is held at its warning-mark statement, inside its report
// transaction and holding the playback's row, while the second replica's
// report arrives and waits behind it. Only then is the first let go, so the
// second provably reads the mark the first commits. Both reports judge the
// same stalled span, so both carry the ends-soon notice and neither ends the
// playback.
func TestTwoReplicasReportingAtOnceLogOneFallingBehindWarning(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Replica Tide (2004).mp4": sdr360(t, "navy", 120),
	}, withOptions(rigOptions{silence: playbacks.Silence, workerCores: 2, maxProcs: 4}))
	playing := deploy.playedConverted(map[string]any{"titleId": deploy.filmID("Replica Tide"), "device": mp4Browser()})
	// 13 s of film remains made ahead of the reported position, over a span
	// a minute old with nothing made across it: falling behind real time, with
	// the film ahead not spent, so the playback is not ended yet.
	position := deploy.stoppedWithAhead(playing, 25_000) + 12_000
	if got := deploy.recordsFor(fallingBehind, playing.ID); len(got) != 0 {
		t.Fatalf("setup warned falling behind %d times, want none yet: %v", len(got), got)
	}

	// The first replica's database is reached through a proxy holding its
	// warning-mark statement; the second replica reaches the database
	// directly, a service and pool of its own.
	proxy := testenv.NewDBProxy(deploy.t, testenv.DatabaseURL(deploy.t))
	firstReplica := deploy.apiReplica(proxy)
	secondReplica := deploy.apiReplica(nil)
	held := make(chan struct{})
	var heldOnce sync.Once
	release := proxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("behind_warned_at = now()")) },
		func() { heldOnce.Do(func() { close(held) }) })
	deploy.t.Cleanup(release)

	first := make(chan answer, 1)
	go func() { first <- reportTo(t, firstReplica, deploy.credential, playing.ID, position) }()
	var firstAnswer *answer
	servertest.WaitUntil(deploy.t, "the first report to reach its warning-mark statement", func() bool {
		select {
		case <-held:
			return true
		case got := <-first:
			firstAnswer = &got
			return true
		default:
			return false
		}
	})
	if firstAnswer != nil {
		t.Fatalf("the first report answered %d %s before reaching its warning-mark statement",
			firstAnswer.status, firstAnswer.body)
	}

	seconds := make(chan answer, 1)
	go func() { seconds <- reportTo(t, secondReplica, deploy.credential, playing.ID, position) }()
	var secondAnswer *answer
	servertest.WaitUntil(deploy.t, "the second report to wait behind the first or answer", func() bool {
		select {
		case got := <-seconds:
			secondAnswer = &got
			return true
		default:
		}
		return deploy.count(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = $1 AND wait_event_type = 'Lock' AND query LIKE '%playbacks%'`, deploy.db.Name) > 0
	})
	release()

	if firstAnswer == nil {
		got := <-first
		firstAnswer = &got
	}
	if secondAnswer == nil {
		got := <-seconds
		secondAnswer = &got
	}
	for what, got := range map[string]answer{"the first replica's report": *firstAnswer, "the second replica's report": *secondAnswer} {
		if got.status != http.StatusNoContent || endsSoon(got) != "conversion-stopped" {
			t.Errorf("%s: %d %q %s, want 204 with Jellyscale-Ends-Soon: conversion-stopped",
				what, got.status, endsSoon(got), got.body)
		}
	}
	if got := deploy.recordsFor(fallingBehind, playing.ID); len(got) != 1 {
		t.Errorf("%d falling-behind warnings for the stall, want exactly one: %v", len(got), got)
	}
	if got := deploy.count(`SELECT count(*) FROM playbacks WHERE id = $1 AND behind_warned_at IS NOT NULL AND ended_at IS NULL`, playing.ID); got != 1 {
		t.Errorf("%d marked, still-live playbacks, want the one playback marked and live", got)
	}
}
