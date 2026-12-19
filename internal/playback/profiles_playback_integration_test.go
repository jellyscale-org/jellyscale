//go:build integration

package playback_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// profilePair returns the device's current profile and inserts a second
// profile of the same account.
func profilePair(t *testing.T, deploy *rig, credential string) (first, second string) {
	t.Helper()
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	sum := sha256.Sum256([]byte(credential))
	var accountID string
	if err := conn.QueryRow(context.Background(),
		`SELECT account_id::text, profile_id::text FROM devices WHERE credential_hash = $1`, sum[:]).Scan(&accountID, &first); err != nil {
		t.Fatalf("the signed-in device's account and profile: %v", err)
	}
	if err := conn.QueryRow(context.Background(),
		`INSERT INTO profiles (account_id, name) VALUES ($1::uuid, $2) RETURNING id::text`, accountID, "Guest").Scan(&second); err != nil {
		t.Fatalf("inserting a second profile: %v", err)
	}
	return first, second
}

func selectProfileTo(t *testing.T, base, credential, profileID string) answer {
	t.Helper()
	body, err := json.Marshal(map[string]any{"profileId": profileID})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPut, base+"/api/v1/profiles/selected", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+credential)
	return do(t, request)
}

func placeRow(t *testing.T, conn *pgx.Conn, profileID, titleID string) (position int64, played *time.Time, found bool) {
	t.Helper()
	err := conn.QueryRow(context.Background(),
		`SELECT position_ms, played_at FROM places WHERE profile_id = $1::uuid AND title_id = $2::uuid`,
		profileID, titleID).Scan(&position, &played)
	if err == pgx.ErrNoRows {
		return 0, nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return position, played, true
}

// A report in the last 5% finishes the title when the playback's profile is
// selected, but never while the device has another profile selected: both the
// place and the played mark stay untouched for either profile, including a
// playback that had no place before the switch. Once the starting profile is
// selected back, reporting the same finishing position finishes the title.
func TestProfileSwitchSuppressesFinishingAndWatchedState(t *testing.T) {
	films := filmsNamed(t, "Harbor End (2004).mkv", "Harbor Fresh (2004).mkv")
	deploy := started(t, films)
	titleA, titleB := deploy.filmID("Harbor End"), deploy.filmID("Harbor Fresh")
	first, second := profilePair(t, deploy, deploy.credential)
	startA, startB := startOf(t, films["Harbor End (2004).mkv"]), startOf(t, films["Harbor Fresh (2004).mkv"])
	finishA := startA + deploy.onlyVersion(titleA).LengthMs - 100
	finishB := startB + deploy.onlyVersion(titleB).LengthMs - 100

	watchingA := deploy.played(deploy.credential, map[string]any{"titleId": titleA, "device": phone()})
	deploy.reached(deploy.credential, watchingA.ID, startA+2000)
	watchingB := deploy.played(deploy.credential, map[string]any{"titleId": titleB, "device": phone()})

	if got := selectProfileTo(t, deploy.base, deploy.credential, second); got.status != http.StatusNoContent {
		t.Fatalf("selecting the second profile: %d %s, want 204", got.status, got.body)
	}
	deploy.reached(deploy.credential, watchingA.ID, finishA)
	deploy.reached(deploy.credential, watchingB.ID, finishB)

	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	if position, played, found := placeRow(t, conn, first, titleA); !found || position != 2000 || played != nil {
		t.Fatalf("the original profile's place for the title with a prior place while another profile was selected: found %v, position %d ms, played %v; want found, 2000 ms and not played",
			found, position, played)
	}
	for _, profileID := range []string{first, second} {
		if _, _, found := placeRow(t, conn, profileID, titleB); found {
			t.Errorf("profile %s got a place for the title with no prior place while another profile was selected", profileID)
		}
		if profileID != first {
			if _, _, found := placeRow(t, conn, profileID, titleA); found {
				t.Errorf("profile %s got a place for the other profile's playback", profileID)
			}
		}
	}

	if got := selectProfileTo(t, deploy.base, deploy.credential, first); got.status != http.StatusNoContent {
		t.Fatalf("selecting the original profile back: %d %s, want 204", got.status, got.body)
	}
	deploy.reached(deploy.credential, watchingA.ID, finishA)
	deploy.reached(deploy.credential, watchingB.ID, finishB)
	for _, row := range []struct {
		label, titleID string
	}{
		{"the title with a prior place", titleA},
		{"the title with no prior place", titleB},
	} {
		position, played, found := placeRow(t, conn, first, row.titleID)
		if !found || position != 0 || played == nil {
			t.Errorf("%s after selecting its profile back and reporting the same finishing position: found %v, position %d ms, played %v; want found, 0 ms and played",
				row.label, found, position, played)
		}
	}
}

// A conversion switched to another profile keeps reporting its progress:
// fall-behind detection still judges sequential reports after 20 s and ends a
// stalled playback once its film ahead is spent, not treating them as seeks
// because the place is frozen.
func TestConversionFallBehindContinuesWhileAnotherProfileIsSelected(t *testing.T) {
	deploy := started(t, map[string][]byte{
		"Slow Away (2004).mp4": sdr360(t, "plum", 120),
	}, withOptions(rigOptions{workerCores: 2, maxProcs: 4}))
	titleID := deploy.filmID("Slow Away")
	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	deploy.waitForSegments(playing, deploy.segmentNames(playing), 8)
	deploy.worker.Terminate()
	streamStart := *playing.StreamStartMs
	deploy.reportedLive(playing.ID, streamStart)
	made := deploy.madeMsOf(playing.ID)
	const firstOffset = int64(1_000)
	firstProfile, secondProfile := profilePair(t, deploy, deploy.credential)
	if got := selectProfileTo(t, deploy.base, deploy.credential, secondProfile); got.status != http.StatusNoContent {
		t.Fatalf("selecting the second profile: %d %s, want 204", got.status, got.body)
	}
	deploy.sql(`UPDATE playbacks SET made_at = now() - interval '1 minute' WHERE id = $1::uuid`, playing.ID)

	if got := deploy.report(deploy.credential, playing.ID, streamStart+firstOffset); got.status != http.StatusNoContent {
		t.Fatalf("the first report while another profile was selected: %d %s, want 204", got.status, got.body)
	}
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	var reported int64
	var ended *time.Time
	if err := conn.QueryRow(context.Background(),
		`SELECT reported_position_ms, ended_at FROM playbacks WHERE id = $1::uuid`, playing.ID).Scan(&reported, &ended); err != nil {
		t.Fatal(err)
	}
	if reported != streamStart+firstOffset || ended != nil {
		t.Fatalf("after a mismatched report: reported position %d ms, ended %v; want %d ms and still live",
			reported, ended, streamStart+firstOffset)
	}
	for _, profileID := range []string{firstProfile, secondProfile} {
		if _, _, found := placeRow(t, conn, profileID, titleID); found {
			t.Errorf("profile %s got a place from a report while another profile was selected", profileID)
		}
	}

	// Each report is a window or less on from the one before, so none is a seek:
	// the viewer plays on through the film made and stalls at the end of it, and the
	// report that finds under a piece of it ahead is followed, a report interval
	// on, by the one that ends the stalled playback.
	stalled := made - 2_000
	for offset := firstOffset; offset < stalled; {
		offset = min(offset+20_000, stalled)
		if got := deploy.report(deploy.credential, playing.ID, streamStart+offset); got.status != http.StatusNoContent {
			t.Fatalf("a mismatched report at %d ms with %d ms of film ahead: %d %s, want 204", offset, made-offset, got.status, got.body)
		}
	}
	deploy.ageSpan(playing.ID)
	wantRefused(t, "a later mismatched report at the stall",
		deploy.report(deploy.credential, playing.ID, streamStart+stalled), http.StatusGone, "conversion-stopped", "play-again")
}

// A re-encode that reports progress while another profile is selected counts as
// having played on for the device's conversion history, so the device is not
// refused another re-encode of that version for seven days.
func TestReencodeHistoryTracksProgressWhileAnotherProfileIsSelected(t *testing.T) {
	content := hdr1080(t, "maroon", 20)
	deploy := started(t, map[string][]byte{"Warm Away (2004).mp4": content})
	titleID := deploy.filmID("Warm Away")
	versionID := deploy.onlyVersion(titleID).ID
	firstProfile, secondProfile := profilePair(t, deploy, deploy.credential)
	if firstProfile == secondProfile {
		t.Fatal("the two profiles are the same")
	}
	playing := deploy.playedConverted(map[string]any{"titleId": titleID, "device": mp4Browser()})
	if got := selectProfileTo(t, deploy.base, deploy.credential, secondProfile); got.status != http.StatusNoContent {
		t.Fatalf("selecting the second profile: %d %s, want 204", got.status, got.body)
	}
	deploy.reached(deploy.credential, playing.ID, playing.StartMs+15_000)
	if got := deploy.end(deploy.credential, playing.ID); got.status != http.StatusNoContent {
		t.Fatalf("ending the playback: %d %s, want 204", got.status, got.body)
	}
	named := with(mp4Browser(), "cannotPlay", []map[string]any{{"versionId": versionID, "trackId": nil}})
	if got := deploy.play(deploy.credential, map[string]any{"titleId": titleID, "device": named}); got.status != http.StatusCreated {
		t.Fatalf("a device whose re-encode progressed while another profile was selected: %d %s, want 201", got.status, got.body)
	}
}

// A report holding the device row for its place write before committing makes a
// concurrent profile selection wait behind it: the report's place lands under
// the starting profile and the selection applies after.
func TestReportHeldBeforeCommitWritesItsPlaceBeforeProfileSelection(t *testing.T) {
	content := sixSeconds(t, "Harbor Switch (2004).mkv")
	deploy := started(t, map[string][]byte{"Harbor Switch (2004).mkv": content})
	titleID := deploy.filmID("Harbor Switch")
	start := startOf(t, content)
	firstProfile, secondProfile := profilePair(t, deploy, deploy.credential)
	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})

	reportProxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	reportReplica := deploy.apiReplica(reportProxy)
	held := make(chan struct{})
	var heldOnce sync.Once
	release := reportProxy.HoldStatements(
		func(sent []byte) bool { return bytes.Contains(sent, []byte("INSERT INTO places")) },
		func() { heldOnce.Do(func() { close(held) }) })
	t.Cleanup(release)

	reports := make(chan answer, 1)
	go func() { reports <- reportTo(t, reportReplica, deploy.credential, watching.ID, start+4000) }()
	servertest.WaitUntil(t, "the report to reach its place write", func() bool {
		select {
		case <-held:
			return true
		default:
			return false
		}
	})
	selects := make(chan answer, 1)
	go func() { selects <- selectProfileTo(t, deploy.base, deploy.credential, secondProfile) }()
	servertest.WaitUntil(t, "the profile selection to wait for the report's device lock", func() bool {
		return deploy.count(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = $1 AND wait_event_type = 'Lock' AND query LIKE '%FOR UPDATE OF devices%'`, deploy.db.Name) > 0
	})
	select {
	case got := <-selects:
		t.Fatalf("the profile selection answered %d before the held report released its device lock: %s", got.status, got.body)
	default:
	}
	release()
	if got := <-reports; got.status != http.StatusNoContent {
		t.Fatalf("the held report: %d %s, want 204", got.status, got.body)
	}
	if got := <-selects; got.status != http.StatusNoContent {
		t.Fatalf("the profile selection after the report: %d %s, want 204", got.status, got.body)
	}
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	if position, played, found := placeRow(t, conn, firstProfile, titleID); !found || position != 4000 || played != nil {
		t.Errorf("the starting profile's place: found %v, position %d ms, played %v; want found, 4000 ms and not played", found, position, played)
	}
	if _, _, found := placeRow(t, conn, secondProfile, titleID); found {
		t.Error("the selected profile got a place from the report that began before its selection")
	}
}

// A profile selection holding the device row before committing makes a
// concurrent report wait; once the selection commits the report sees the new
// profile and moves neither profile's place or watched state, while the
// playback stays live with its reported progress updated.
func TestProfileSelectionHeldBeforeCommitSuppressesReportPlace(t *testing.T) {
	content := sixSeconds(t, "Harbor Select (2004).mkv")
	deploy := started(t, map[string][]byte{"Harbor Select (2004).mkv": content})
	titleID := deploy.filmID("Harbor Select")
	start := startOf(t, content)
	firstProfile, secondProfile := profilePair(t, deploy, deploy.credential)
	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
	finish := start + deploy.onlyVersion(titleID).LengthMs - 100

	selectProxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	selectReplica := deploy.apiReplica(selectProxy)
	held := make(chan struct{})
	releaseLock := make(chan struct{})
	var arrivedOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseLock) }) }
	t.Cleanup(release)
	selectProxy.OnStatement(
		func(sent []byte) bool {
			return bytes.Contains(sent, []byte("UPDATE devices SET profile_id = profiles.id"))
		},
		func() {},
		func() {
			arrivedOnce.Do(func() { close(held) })
			<-releaseLock
		})
	selects := make(chan answer, 1)
	go func() { selects <- selectProfileTo(t, selectReplica, deploy.credential, secondProfile) }()
	servertest.WaitUntil(t, "the profile selection to hold the device row after updating it", func() bool {
		select {
		case <-held:
			return true
		default:
			return false
		}
	})
	reports := make(chan answer, 1)
	go func() { reports <- reportTo(t, deploy.base, deploy.credential, watching.ID, finish) }()
	servertest.WaitUntil(t, "the report to wait for the selected profile", func() bool {
		return deploy.count(`SELECT count(*) FROM pg_stat_activity
			WHERE datname = $1 AND wait_event_type = 'Lock' AND query ILIKE '%FOR SHARE OF devices%'`, deploy.db.Name) > 0
	})
	release()
	if got := <-selects; got.status != http.StatusNoContent {
		t.Fatalf("the held profile selection: %d %s, want 204", got.status, got.body)
	}
	if got := <-reports; got.status != http.StatusNoContent {
		t.Fatalf("the report waiting on the profile selection: %d %s, want 204", got.status, got.body)
	}
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	for _, profileID := range []string{firstProfile, secondProfile} {
		if _, _, found := placeRow(t, conn, profileID, titleID); found {
			t.Errorf("profile %s got a place from a report after the selection committed", profileID)
		}
	}
	var reported int64
	var ended *time.Time
	if err := conn.QueryRow(context.Background(),
		`SELECT reported_position_ms, ended_at FROM playbacks WHERE id = $1::uuid`, watching.ID).Scan(&reported, &ended); err != nil {
		t.Fatal(err)
	}
	if reported != finish || ended != nil {
		t.Fatalf("after the mismatched report: reported position %d ms, ended %v; want %d ms and still live", reported, ended, finish)
	}
}

// A report whose device is signed out after its sign-in check and before its
// profile lookup gets no profile: it updates no place or watched state, and the
// playback stays live with its reported progress.
func TestReportDuringSignOutWritesNoPlaceOrWatchedState(t *testing.T) {
	content := sixSeconds(t, "Harbor SignOut (2004).mkv")
	deploy := started(t, map[string][]byte{"Harbor SignOut (2004).mkv": content})
	titleID := deploy.filmID("Harbor SignOut")
	start := startOf(t, content)
	firstProfile, _ := profilePair(t, deploy, deploy.credential)
	watching := deploy.played(deploy.credential, map[string]any{"titleId": titleID, "device": phone()})
	finish := start + deploy.onlyVersion(titleID).LengthMs - 100

	reportProxy := testenv.NewDBProxy(t, testenv.DatabaseURL(t))
	reportReplica := deploy.apiReplica(reportProxy)
	held := make(chan struct{})
	releaseLock := make(chan struct{})
	var arrivedOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseLock) }) }
	t.Cleanup(release)
	reportProxy.OnStatement(
		func(sent []byte) bool {
			return bytes.Contains(sent, []byte("FROM playbacks WHERE id = $1::uuid AND device_id = $2::uuid FOR UPDATE"))
		},
		func() {},
		func() {
			arrivedOnce.Do(func() { close(held) })
			<-releaseLock
		})
	reports := make(chan answer, 1)
	go func() { reports <- reportTo(t, reportReplica, deploy.credential, watching.ID, finish) }()
	servertest.WaitUntil(t, "the report to read its playback before looking up the device", func() bool {
		select {
		case <-held:
			return true
		default:
			return false
		}
	})
	deploy.signOut(deploy.credential)
	release()
	if got := <-reports; got.status != http.StatusNoContent {
		t.Fatalf("the report after a concurrent sign-out: %d %s, want 204", got.status, got.body)
	}
	conn := servertest.Connect(t, deploy.db.Name)
	defer conn.Close(context.Background())
	if _, _, found := placeRow(t, conn, firstProfile, titleID); found {
		t.Error("the signed-out device's report wrote a place")
	}
	if played := deploy.playedRows(titleID); played != 0 {
		t.Errorf("the signed-out device's report marked %d places played, want 0", played)
	}
	var reported int64
	var ended *time.Time
	if err := conn.QueryRow(context.Background(),
		`SELECT reported_position_ms, ended_at FROM playbacks WHERE id = $1::uuid`, watching.ID).Scan(&reported, &ended); err != nil {
		t.Fatal(err)
	}
	if reported != finish || ended != nil {
		t.Fatalf("after the report during sign-out: reported position %d ms, ended %v; want %d ms and still live", reported, ended, finish)
	}
}
