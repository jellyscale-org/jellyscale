//go:build integration

package playback_test

import (
	"bytes"
	"net/http"
	"strconv"
	"sync"
	"testing"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// accountLimitedTo is lines with playback.accountLimit set to limit, or without
// the key when limit is 0, as an operator's file has it.
func accountLimitedTo(lines []string, limit int) []string {
	lines = withoutPrefix(lines, "playback.accountLimit")
	if limit == 0 {
		return lines
	}
	return append(lines, "playback.accountLimit = "+strconv.Itoa(limit))
}

// withAccountLimit starts the rig's api with the operator's account limit set.
func withAccountLimit(limit int) rigOption {
	return func(deploy *rig) { deploy.lines = accountLimitedTo(deploy.lines, limit) }
}

// apiLimitedTo starts another api role with the account limit set to limit (0
// for none) and sends the front's api requests to it from then on, as an
// operator's change of the setting does. The playbacks running are in the
// database and stay.
func (deploy *rig) apiLimitedTo(limit int) {
	deploy.t.Helper()
	api, address := servertest.Serve(deploy.t, deploy.env, servertest.ConfigFile(deploy.t, accountLimitedTo(deploy.lines, limit)))
	deploy.outputs = append(deploy.outputs, api.Out())
	deploy.front.route(deploy.t, address, deploy.streams[0])
}

// wantAccountLimitRefused fails unless got is the refusal of a Play at the account limit.
func wantAccountLimitRefused(t *testing.T, what string, got answer) {
	t.Helper()
	wantRefused(t, what, got, http.StatusConflict, "account-stream-limit", "retry")
}

// liveCount is the playbacks that have not ended, of every account.
func (deploy *rig) liveCount() int {
	deploy.t.Helper()
	return deploy.count(`SELECT count(*) FROM playbacks WHERE ended_at IS NULL`)
}

// running is a playback an app keeps reporting.
type running struct {
	what       string
	credential string
	id         string
}

// wantRunning fails unless every playback still takes its app's report.
func (deploy *rig) wantRunning(playbacks ...running) {
	deploy.t.Helper()
	for _, each := range playbacks {
		if got := deploy.report(each.credential, each.id, 500); got.status != http.StatusNoContent {
			deploy.t.Errorf("%s: a report answered %d %s, want 204", each.what, got.status, got.body)
		}
	}
}

// At the operator's account limit a new Play is refused with its published
// reason and action, and nothing that runs is ended. Every live playback of
// the account counts: a paused one, one of another profile and one of another
// device. The limit is the account's own, and a playback that ends makes room
// for exactly one more.
func TestAPlayAtTheAccountLimitIsRefusedAndNoRunningPlaybackEnds(t *testing.T) {
	deploy := started(t, map[string][]byte{"Limit Tide (2004).mkv": clip(t, ".mkv", "red", 180)}, withAccountLimit(3))
	play := map[string]any{"titleId": deploy.filmID("Limit Tide"), "device": phone()}
	first, second, third := deploy.credential, deploy.signIn(), deploy.signIn()
	_, guest := profilePair(t, deploy, first)
	if got := selectProfileTo(t, deploy.base, second, guest); got.status != http.StatusNoContent {
		t.Fatalf("selecting the second profile: %d %s, want 204", got.status, got.body)
	}

	paused := deploy.played(first, play)
	deploy.pause(first, paused.ID, 0)
	playing := []running{
		{"the paused playback", first, paused.ID},
		{"the other profile's playback", second, deploy.played(second, play).ID},
		{"the other device's playback", third, deploy.played(third, play).ID},
	}

	for _, each := range playing {
		wantAccountLimitRefused(t, "a Play from the device of "+each.what, deploy.play(each.credential, play))
	}
	deploy.wantRunning(playing...)
	if got := deploy.liveCount(); got != 3 {
		t.Errorf("%d live playbacks after the refused Plays, want the 3 that were running", got)
	}
	if got := deploy.count(`SELECT count(*) FROM playbacks WHERE ended_because IS NOT NULL`); got != 0 {
		t.Errorf("%d playbacks ended for the refused Plays, want none", got)
	}
	line := deploy.wantLogged("a Play was refused", map[string]any{"reason": "account-stream-limit"})
	deploy.wantFix(line)
	servertest.WaitUntil(t, "the refused Plays to be recorded for the operator", func() bool {
		return deploy.count(`SELECT count(*) FROM playback_failures
			WHERE kind = 'refused' AND reason = 'account-stream-limit' AND title_id = $1::uuid`, play["titleId"]) == len(playing)
	})

	deploy.played(deploy.signInSecondPerson(), play)

	if got := deploy.end(second, playing[1].id); got.status != http.StatusNoContent {
		t.Fatalf("ending the other profile's playback: %d %s, want 204", got.status, got.body)
	}
	deploy.played(first, play)
	wantAccountLimitRefused(t, "a Play once the room was taken", deploy.play(first, play))
}

// A playback counts while it is live by the one definition, and only on a
// device that is signed in: one that fell silent no longer counts, and the
// device of a playback that signs out is no more the account's to count.
func TestOnlyLivePlaybacksOfSignedInDevicesCountTowardsTheAccountLimit(t *testing.T) {
	deploy := started(t, map[string][]byte{"Limit Tide (2004).mkv": clip(t, ".mkv", "red", 180)}, withAccountLimit(2))
	play := map[string]any{"titleId": deploy.filmID("Limit Tide"), "device": phone()}
	first, second := deploy.credential, deploy.signIn()
	silent := deploy.played(first, play)
	deploy.played(second, play)
	wantAccountLimitRefused(t, "a Play at the limit", deploy.play(first, play))

	deploy.sql(`UPDATE playbacks SET reported_at = now() - interval '3 minutes' WHERE id = $1::uuid`, silent.ID)
	deploy.played(first, play)
	wantAccountLimitRefused(t, "a Play at the limit after a playback fell silent", deploy.play(first, play))

	deploy.signOut(second)
	deploy.played(first, play)
	wantAccountLimitRefused(t, "a Play at the limit after a device signed out", deploy.play(first, play))
}

// The per-device cap and its replacement are as they were. Under the account
// limit a ninth Play on a device still ends the device's least recently
// reported playback; at the limit the Play is refused and replaces none.
func TestTheDeviceCapAndItsReplacementAreUnchangedBesideTheAccountLimit(t *testing.T) {
	deploy := started(t, map[string][]byte{"Limit Tide (2004).mkv": clip(t, ".mkv", "red", 180)}, withAccountLimit(10))
	play := map[string]any{"titleId": deploy.filmID("Limit Tide"), "device": phone()}
	first, second := deploy.credential, deploy.signIn()
	var onDevice []playback
	for range 8 {
		onDevice = append(onDevice, deploy.played(first, play))
	}
	deploy.played(second, play)

	// Nine live playbacks, under the limit of ten: the ninth Play on the device replaces its oldest, as ever.
	ninth := deploy.played(first, play)
	wantRefused(t, "the oldest of nine on the device", deploy.report(first, onDevice[0].ID, 0), http.StatusGone, "playback-ended", "play-again")
	if got := deploy.count(`SELECT count(*) FROM playbacks WHERE ended_because = 'replaced'`); got != 1 {
		t.Errorf("%d playbacks replaced under the limit, want the device's oldest", got)
	}

	// Ten live: at the limit the same Play is refused, and the device's eight stay.
	deploy.played(second, play)
	wantAccountLimitRefused(t, "a Play that would replace one of the device's eight", deploy.play(first, play))
	if got := deploy.count(`SELECT count(*) FROM playbacks WHERE ended_because = 'replaced'`); got != 1 {
		t.Errorf("%d playbacks replaced after the refused Play, want the one from before", got)
	}
	remaining := []running{{"the ninth Play on the device", first, ninth.ID}}
	for _, each := range onDevice[1:] {
		remaining = append(remaining, running{"a playback the refused Play left", first, each.ID})
	}
	deploy.wantRunning(remaining...)
}

// A change of the account limit reaches the Plays asked after the api restarts
// and ends nothing that runs: lowered below what is playing, it refuses the
// next Play and lets every playback go on; raised or removed, it admits.
func TestAChangedAccountLimitAppliesToNewPlaysOnly(t *testing.T) {
	deploy := started(t, map[string][]byte{"Limit Tide (2004).mkv": clip(t, ".mkv", "red", 180)}, withAccountLimit(3))
	play := map[string]any{"titleId": deploy.filmID("Limit Tide"), "device": phone()}
	first, second, third := deploy.credential, deploy.signIn(), deploy.signIn()
	playing := []running{
		{"the first device's playback", first, deploy.played(first, play).ID},
		{"the second device's playback", second, deploy.played(second, play).ID},
		{"the third device's playback", third, deploy.played(third, play).ID},
	}

	deploy.apiLimitedTo(1)
	wantAccountLimitRefused(t, "a Play under the lowered limit", deploy.play(first, play))
	deploy.wantRunning(playing...)
	if got := deploy.liveCount(); got != 3 {
		t.Errorf("%d live playbacks after the limit was lowered under them, want the 3 that were running", got)
	}

	deploy.apiLimitedTo(0)
	deploy.played(first, play)
	deploy.apiLimitedTo(5)
	deploy.played(first, play)
	wantAccountLimitRefused(t, "a Play at the raised limit", deploy.play(first, play))
	deploy.wantRunning(playing...)
}

// Plays of one account on its devices, served by two api replicas at once,
// cannot pass the limit: the first is held at its insert, having counted the
// account's playbacks, and the second must wait for the account rather than
// count the same ones. Only when the second waits (or has already answered,
// which a missing lock would let it) is the first let go. A second Play that
// converts holds the cluster's placement lock while it waits, so the account's
// lock is also taken after it, in the transaction that reserves the conversion.
func TestConcurrentPlaysOfOneAccountCannotPassTheAccountLimit(t *testing.T) {
	t.Run("both played as they are", func(t *testing.T) { racingPlays(t, phone(), false) })
	t.Run("the second converted", func(t *testing.T) { racingPlays(t, mp4Browser(), true) })
}

// racingPlays holds a Play of the first device at its insert, asks the second
// device's Play of the same film through another replica, and lets the first go
// once the second waits for the account.
func racingPlays(t *testing.T, otherDevice map[string]any, converts bool) {
	deploy := started(t, map[string][]byte{"Soft Tide (2004).mkv": stereo(t, ".mkv", "olive", 6)}, withAccountLimit(1))
	titleID := deploy.filmID("Soft Tide")
	first, second := deploy.credential, deploy.signIn()

	proxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	heldReplica := deploy.apiReplica(proxy)
	otherReplica := deploy.apiReplica(nil)
	inserting := make(chan struct{})
	var once sync.Once
	release := proxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("INSERT INTO playbacks")) },
		func() { once.Do(func() { close(inserting) }) })
	t.Cleanup(release)

	heldAnswer := make(chan answer, 1)
	go func() {
		heldAnswer <- playAt(t, heldReplica, first, map[string]any{"titleId": titleID, "device": phone()})
	}()
	servertest.WaitUntil(t, "the first Play to reach its insert", func() bool {
		select {
		case <-inserting:
			return true
		default:
			return false
		}
	})

	other := map[string]any{"titleId": titleID, "device": otherDevice}
	otherAnswer := make(chan answer, 1)
	go func() { otherAnswer <- playAt(t, otherReplica, second, other) }()
	var refused *answer
	servertest.WaitUntil(t, "the second Play to wait for the account's lock or to answer", func() bool {
		select {
		case got := <-otherAnswer:
			refused = &got
			return true
		default:
		}
		return deploy.count(`SELECT count(*) FROM pg_stat_activity WHERE datname = $1
			AND wait_event_type = 'Lock' AND wait_event = 'advisory' AND query LIKE '%playbacks of account%'`, deploy.db.Name) > 0
	})
	release()

	var held answer
	servertest.WaitUntil(t, "the first Play to answer", func() bool {
		select {
		case held = <-heldAnswer:
			return true
		default:
			return false
		}
	})
	if held.status != http.StatusCreated {
		t.Fatalf("the first Play: %d %s, want 201", held.status, held.body)
	}
	servertest.WaitUntil(t, "the second Play to answer", func() bool {
		select {
		case got := <-otherAnswer:
			refused = &got
			return true
		default:
			return refused != nil
		}
	})
	wantAccountLimitRefused(t, "the second Play, begun while the first held the account", *refused)
	if got := deploy.liveCount(); got != 1 {
		t.Errorf("%d live playbacks of an account limited to 1, want 1", got)
	}
	if !converts {
		return
	}

	// The refused conversion reserved nothing, and plays once the first playback has ended.
	for _, table := range []string{"transcode_jobs", "transcode_viewers"} {
		if got := deploy.count(`SELECT count(*) FROM ` + table); got != 0 {
			t.Errorf("%d rows in %s after the refused Play, want none", got, table)
		}
	}
	var playing playback
	deploy.decode(held, http.StatusCreated, &playing)
	if got := deploy.end(first, playing.ID); got.status != http.StatusNoContent {
		t.Fatalf("ending the first playback: %d %s, want 204", got.status, got.body)
	}
	deploy.playedConvertedAs(second, other)
}
