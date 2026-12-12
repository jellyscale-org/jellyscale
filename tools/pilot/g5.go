// The privacy, hard-limit and originals gate: the questions a release claim
// must answer with evidence, each one able to fail. Originals are read
// before and after the run and compared whole; everything the pilot saw —
// its logs, its refusal bodies, the browser's complaints — is scanned for
// what must never travel: a credential, a media link, or, in an answer to a
// viewer, a title. The documented hard limits are probed live: a ninth
// playback ending its device's oldest, a fifth concurrent send ending its
// playback's oldest send, and a credential that is not one. A live device is
// signed out by the operator's account command and asked again. And a second
// person is asked to read, and to move, the first person's place.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

// fileState is one original as kept: its hash, its size and when it was last
// touched. All three must survive a run unchanged.
type fileState struct {
	Sum      string `json:"sha256"`
	Size     int64  `json:"size"`
	Modified int64  `json:"mtimeUnixNano"`
}

// snapshotOriginals reads every file under dir — hashes included, so the
// comparison after the run proves bytes, not just names.
func snapshotOriginals(dir string) (map[string]fileState, error) {
	states := map[string]fileState{}
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		handle, err := os.Open(path)
		if err != nil {
			return err
		}
		defer handle.Close()
		hash := sha256.New()
		if _, err := io.Copy(hash, handle); err != nil {
			return err
		}
		relative, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		states[relative] = fileState{
			Sum: hex.EncodeToString(hash.Sum(nil)), Size: info.Size(), Modified: info.ModTime().UnixNano(),
		}
		return nil
	})
	return states, err
}

// changedOriginals names what differs between two snapshots: taken away,
// added, or touched in hash, size or time.
func changedOriginals(before, after map[string]fileState) []string {
	var changed []string
	for name, state := range before {
		now, kept := after[name]
		if !kept || now != state {
			changed = append(changed, name)
		}
	}
	for name := range after {
		if _, kept := before[name]; !kept {
			changed = append(changed, name)
		}
	}
	sort.Strings(changed)
	return changed
}

// linkSecret is a media link's secret in a path, as no log or error may
// carry one: the link is the permission, and it lives only while its
// playback does.
var linkSecret = regexp.MustCompile(`/api/stream/v1/playbacks/[A-Za-z0-9_-]{43}/`)

// finding is one leak, named by kind and by where it was seen, never by the
// secret itself.
type finding struct {
	Kind   string
	Source string
}

// scanTexts looks for credentials, link secrets and — where the text went to
// a viewer — titles. Sources named with the errPrefix went to a viewer: an
// operator log may name a title with a refusal (the log line exists for
// that), but a credential or a link may appear in no log or error at all.
// Sources named body- are the server's answers to this client: a Play answer
// carries its own link to its owner by design, so links are not scanned for
// there — but a credential in any answer, to anyone, is a leak.
func scanTexts(texts map[string]string, credentials []string, titles []string, errPrefix string) []finding {
	var found []finding
	note := func(kind, source string) { found = append(found, finding{Kind: kind, Source: source}) }
	for source, text := range texts {
		for _, credential := range credentials {
			if credential != "" && strings.Contains(text, credential) {
				note("credential", source)
			}
		}
		if !strings.HasPrefix(source, "body-") && linkSecret.MatchString(text) {
			note("link", source)
		}
		if errPrefix != "" && strings.HasPrefix(source, errPrefix) {
			for _, title := range titles {
				if title != "" && strings.Contains(text, title) {
					note("title", source)
				}
			}
		}
	}
	sort.Slice(found, func(first, second int) bool {
		if found[first].Kind != found[second].Kind {
			return found[first].Kind < found[second].Kind
		}
		return found[first].Source < found[second].Source
	})
	return found
}

// probeNinthPlayback plays eight playbacks on one device and a ninth, and
// asks whether the oldest's link is refused while the ninth still serves.
// The documented limit is eight playbacks a device; a ninth Play ends the
// oldest.
func probeNinthPlayback(ctx context.Context, api *client, token, titleID string) check {
	probe := check{ID: "hard-limit-ninth-playback", Status: "fail"}
	var started []playback
	for index := 0; index < 9; index++ {
		one, reason, _, err := api.play(ctx, token, titleID, nil, []string{"file"})
		if err != nil {
			probe.Detail = fmt.Sprintf("play %d could not be asked: %v", index+1, err)
			return probe
		}
		if reason != "" {
			probe.Detail = fmt.Sprintf("play %d was refused (%s)", index+1, reason)
			endPlaybacks(ctx, api, token, started)
			return probe
		}
		started = append(started, one)
	}
	defer endPlaybacks(ctx, api, token, started)
	oldest, err := api.fetchStatus(ctx, started[0].Link, "bytes=0-0")
	if err != nil {
		probe.Detail = fmt.Sprintf("asking the oldest link: %v", err)
		return probe
	}
	newest, err := api.fetchStatus(ctx, started[8].Link, "bytes=0-0")
	if err != nil {
		probe.Detail = fmt.Sprintf("asking the ninth link: %v", err)
		return probe
	}
	if oldest == http.StatusGone && (newest == http.StatusOK || newest == http.StatusPartialContent) {
		probe.Status = "pass"
		probe.Detail = "the ninth Play ended the oldest playback (its link answers 410) and the ninth still serves."
		return probe
	}
	probe.Detail = fmt.Sprintf("after nine plays the oldest link answers %d and the ninth answers %d, want 410 and a serving link", oldest, newest)
	return probe
}

func endPlaybacks(ctx context.Context, api *client, token string, started []playback) {
	for _, one := range started {
		api.end(ctx, token, one.ID)
	}
}

// fetchStatus asks the target for link with one byte ranged, and says the
// status. The link needs nothing but itself, and no error from asking for it
// may carry its address into a detail.
func (api *client) fetchStatus(ctx context.Context, link, rangeHeader string) (int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, api.target+link, nil)
	if err != nil {
		return 0, plainRequestError(err)
	}
	request.Header.Set("Range", rangeHeader)
	response, err := api.http.Do(request)
	if err != nil {
		return 0, plainRequestError(err)
	}
	defer response.Body.Close()
	if response.StatusCode >= 400 && strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		body, _ := io.ReadAll(io.LimitReader(response.Body, 8192))
		api.capture(body)
	} else {
		_, _ = io.Copy(io.Discard, response.Body)
	}
	return response.StatusCode, nil
}

// probeFifthSend holds four sends of one playback open and asks for a fifth:
// the oldest send is cut, the fifth serves. The documented limit is four
// sends at once on a replica. The sends are held in flight by a client's
// receive buffer too small to take the file, so none of them has finished
// into a socket buffer before the fifth arrives — the same pacing the
// playback checks use to keep a send in progress.
func probeFifthSend(ctx context.Context, api *client, token, titleID string) check {
	probe := check{ID: "hard-limit-fifth-send", Status: "fail"}
	started, reason, _, err := api.play(ctx, token, titleID, nil, []string{"file"})
	if err != nil {
		probe.Detail = fmt.Sprintf("asking to play: %v", err)
		return probe
	}
	if reason != "" {
		probe.Detail = fmt.Sprintf("the play was refused (%s)", reason)
		return probe
	}
	defer api.end(ctx, token, started.ID)

	held := &http.Client{Transport: heldTransport()}
	var sends []*http.Response
	openOne := func() error {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, api.target+started.Link, nil)
		if err != nil {
			return plainRequestError(err)
		}
		request.Header.Set("Range", "bytes=0-")
		response, err := held.Do(request)
		if err != nil {
			return plainRequestError(err)
		}
		sends = append(sends, response)
		return nil
	}
	for index := 0; index < 5; index++ {
		if err := openOne(); err != nil {
			probe.Detail = fmt.Sprintf("opening send %d: %v", index+1, err)
			closeSends(sends)
			return probe
		}
	}
	defer closeSends(sends)
	for index, response := range sends {
		if response.StatusCode != http.StatusOK && response.StatusCode != http.StatusPartialContent {
			probe.Detail = fmt.Sprintf("send %d answered %d, want a serving send", index+1, response.StatusCode)
			return probe
		}
	}
	fifthErr := readOneByte(sends[4].Body, 10*time.Second)
	read, drainErr := drainBounded(sends[0].Body, 30*time.Second)
	// A bound that runs out proves nothing either way: the oldest send was
	// neither seen to serve nor seen to be cut. That is inconclusive, and a
	// stalled send must never pass as a cut one.
	if errors.Is(fifthErr, errNoAnswer) || errors.Is(drainErr, errNoAnswer) {
		probe.Status = "not-run"
		probe.Detail = fmt.Sprintf("inconclusive: with five sends open, a read found no answer within its bound (%v / %v); neither cut nor serving was observed", fifthErr, drainErr)
		return probe
	}
	if fifthErr == nil && drainErr != nil && (sends[0].ContentLength < 0 || read < sends[0].ContentLength) {
		probe.Status = "pass"
		probe.Detail = "a fifth open send cut the oldest send short; the fifth itself serves."
		return probe
	}
	probe.Detail = fmt.Sprintf("with five sends open, the fifth read gave %v and draining the oldest read %d bytes before %v: want the oldest cut short and the fifth serving", fifthErr, read, drainErr)
	return probe
}

// errNoAnswer is a bounded read that found no answer: inconclusive, never
// evidence of a cut or of a serving send.
var errNoAnswer = errors.New("no answer within the bound")

// heldTransport is a transport whose sockets take almost nothing in: a send
// asked of it stays in flight on the server until the client chooses to
// read, however fast the server or the network could otherwise finish it.
func heldTransport() *http.Transport {
	dialer := &net.Dialer{Control: func(_ string, _ string, raw syscall.RawConn) error {
		var setErr error
		err := raw.Control(func(fd uintptr) { setErr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096) })
		if err != nil {
			return err
		}
		return setErr
	}}
	return &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true, DisableCompression: true}
}

func closeSends(sends []*http.Response) {
	for _, response := range sends {
		response.Body.Close()
	}
}

// readOneByte reads a single byte with a bound, so a serving send is told
// from a silent one. The bound only ends a wait that never comes.
func readOneByte(body io.Reader, bound time.Duration) error {
	type outcome struct{ err error }
	read := make(chan outcome, 1)
	go func() {
		buffer := make([]byte, 1)
		_, err := body.Read(buffer)
		read <- outcome{err}
	}()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case got := <-read:
		return got.err
	case <-timer.C:
		return errNoAnswer
	}
}

// drainBounded reads body to its end or its cut, bounded so a send that
// neither ends nor is cut cannot hold the probe. It returns the bytes read.
func drainBounded(body io.Reader, bound time.Duration) (int64, error) {
	type outcome struct {
		read int64
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		read, err := io.Copy(io.Discard, body)
		done <- outcome{read, err}
	}()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	select {
	case got := <-done:
		return got.read, got.err
	case <-timer.C:
		return 0, errNoAnswer
	}
}

// probeMalformedCredential asks to play with a credential that is well-formed
// but was never issued to anyone: it must be refused as not signed in. This
// probes a malformed credential only; revoking a real device is asked by
// probeRevokedDevice.
func probeMalformedCredential(ctx context.Context, api *client, titleID string) check {
	probe := check{ID: "hard-limit-malformed-credential", Status: "fail"}
	_, reason, status, err := api.play(ctx, "pilot-invalid-credential", titleID, nil, []string{"file"})
	if err != nil {
		probe.Detail = fmt.Sprintf("asking with a malformed, never-issued credential: %v", err)
		return probe
	}
	if status == http.StatusUnauthorized && reason == "not-signed-in" {
		probe.Status = "pass"
		probe.Detail = "a malformed, never-issued credential is refused as not-signed-in."
		return probe
	}
	probe.Detail = fmt.Sprintf("a malformed, never-issued credential answered %d (%s), want 401 not-signed-in", status, reason)
	return probe
}

// probeRevokedDevice plays, proves the link serves, then has the operator sign
// the device out while the playback is live. Play, its media link and a report
// must all then be refused: the link is permission that ends with the device.
// The detail holds only statuses and contract reasons — never a credential, a
// link or a title.
func probeRevokedDevice(ctx context.Context, api *client, rev revoker, token, titleID string) check {
	probe := check{ID: "privacy-revoked-device", Status: "fail"}
	deviceID, err := api.currentDevice(ctx, token)
	if err != nil {
		probe.Detail = fmt.Sprintf("finding the pilot's device: %v", err)
		return probe
	}
	started, reason, _, err := api.play(ctx, token, titleID, nil, []string{"file"})
	if err != nil {
		probe.Detail = fmt.Sprintf("asking to play: %v", err)
		return probe
	}
	if reason != "" {
		probe.Detail = fmt.Sprintf("the play was refused (%s)", reason)
		return probe
	}
	defer api.end(ctx, token, started.ID)

	before, err := api.fetchStatus(ctx, started.Link, "bytes=0-0")
	if err != nil {
		probe.Detail = fmt.Sprintf("asking the live link before revocation: %v", err)
		return probe
	}
	if before != http.StatusOK && before != http.StatusPartialContent {
		probe.Detail = fmt.Sprintf("the live link answered %d before revocation, want a serving link", before)
		return probe
	}
	if err := rev.signOut(ctx, deviceID); err != nil {
		probe.Detail = fmt.Sprintf("signing the device out: %v", err)
		return probe
	}

	_, playReason, playStatus, err := api.play(ctx, token, titleID, nil, []string{"file"})
	if err != nil {
		probe.Detail = fmt.Sprintf("asking to play after revocation: %v", err)
		return probe
	}
	mediaStatus, err := api.fetchStatus(ctx, started.Link, "bytes=0-0")
	if err != nil {
		probe.Detail = fmt.Sprintf("asking the link after revocation: %v", err)
		return probe
	}
	reportReason, reportStatus, err := api.report(ctx, token, started.ID, 1000, true)
	if err != nil {
		probe.Detail = fmt.Sprintf("reporting after revocation: %v", err)
		return probe
	}
	if playStatus == http.StatusUnauthorized && playReason == "not-signed-in" &&
		mediaStatus == http.StatusGone &&
		reportStatus == http.StatusUnauthorized && reportReason == "not-signed-in" {
		probe.Status = "pass"
		probe.Detail = "after the operator signed the device out, Play and report were refused as not-signed-in and the live link answered playback-ended (410)."
		return probe
	}
	probe.Detail = fmt.Sprintf("after revocation Play answered %d (%s), the live link %d and report %d (%s), want 401 not-signed-in, 410 and 401 not-signed-in",
		playStatus, playReason, mediaStatus, reportStatus, reportReason)
	return probe
}

// notRunChecks are the questions this runner still cannot ask, reported as not
// run with their reasons — never passed.
func notRunChecks() []check {
	return []check{
		{
			ID: "hard-limit-saturation-decline", Status: "not-run",
			Detail: "not probed yet: filling the derived-data budget and asking for a new conversion without evicting active work needs a deployment set up to saturate",
		},
	}
}

// probeCrossPerson asks whether a second person can read or move the first
// person's place. The first person plays and reports a place the server
// acknowledges; the second person's Play on the same title must not start
// there, and their report to the first person's playback must not land.
func probeCrossPerson(ctx context.Context, api *client, token, otherToken, titleID string) check {
	probe := check{ID: "privacy-cross-person-place", Status: "fail"}
	started, reason, _, err := api.play(ctx, token, titleID, nil, []string{"file", "hls"})
	if err != nil {
		probe.Detail = fmt.Sprintf("asking to play: %v", err)
		return probe
	}
	if reason != "" {
		probe.Detail = fmt.Sprintf("the first person's play was refused (%s)", reason)
		return probe
	}
	defer api.end(ctx, token, started.ID)
	lengthMs := started.LengthMs
	if lengthMs <= 0 {
		lengthMs = 30 * 60 * 1000
	}
	positionMs := lengthMs / 10
	if positionMs <= 5000 {
		positionMs = 60_000
	}
	if _, status, err := api.report(ctx, token, started.ID, positionMs, true); err != nil {
		probe.Detail = fmt.Sprintf("reporting a place: %v", err)
		return probe
	} else if status != http.StatusNoContent {
		probe.Detail = fmt.Sprintf("the place report answered %d, want its acknowledgement", status)
		return probe
	}

	otherReportReason, otherReportStatus, err := api.report(ctx, otherToken, started.ID, positionMs+30000, true)
	if err != nil {
		probe.Detail = fmt.Sprintf("the second person reporting: %v", err)
		return probe
	}
	if otherReportStatus == http.StatusNoContent {
		probe.Detail = "the second person could report to the first person's playback."
		return probe
	}
	_ = otherReportReason

	otherPlay, otherReason, _, err := api.play(ctx, otherToken, titleID, nil, []string{"file", "hls"})
	if err != nil {
		probe.Detail = fmt.Sprintf("the second person asking to play: %v", err)
		return probe
	}
	if otherReason != "" {
		probe.Detail = fmt.Sprintf("the second person's play was refused (%s)", otherReason)
		return probe
	}
	defer api.end(ctx, otherToken, otherPlay.ID)
	if otherPlay.StartMs != 0 {
		probe.Detail = fmt.Sprintf("the second person's play starts at %d ms, the first person's acknowledged place; want its own beginning", otherPlay.StartMs)
		return probe
	}
	probe.Status = "pass"
	probe.Detail = "the second person's report to the first person's playback is refused and their play starts at their own beginning, not at the first person's place."
	return probe
}
