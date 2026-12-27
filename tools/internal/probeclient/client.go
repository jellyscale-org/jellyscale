// Package probeclient is the shared client of a deployment for the tools
// that measure or check jellyscale from outside: a signed-in device's
// credential kept in a file outside the repository, the films it may see,
// Play, reports and ends, and the one TV sign-in that earns the credential.
// It never prints a credential, a link or a title it was given to measure.
// A refusal reason is returned raw; the caller decides what vocabulary it is
// admitted under (the pilot's published list, or the live contract's).
package probeclient

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// credentialFileToken is a device credential as the token file keeps it: one
// line of text, nothing else.
func LoadToken(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("the token file %s is readable by others (%04o): keep credentials readable only by their owner, for example chmod 600 %s", path, info.Mode().Perm(), path)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(body))
	if token == "" {
		return "", fmt.Errorf("the token file %s is empty", path)
	}
	return token, nil
}

// storeToken writes token to path alone, readable only by its owner, replaced
// whole so no earlier credential survives beside it.
func StoreToken(path, token string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".token-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(token + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func randomVerifier() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// challengeFor is the PKCE S256 challenge of verifier, as a TV sign-in asks.
func challengeFor(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// client talks to one deployment at target with one device's credential at a
// time: the credential travels in the Authorization header of each call, and
// nowhere else, least of all in anything the pilot writes down. Every JSON
// answer it reads is kept — the run's leak scan reads them all, refusal
// bodies included — and no body is ever written out.
type Client struct {
	Target string
	HTTP   *http.Client
	// Version is the contract version the target publishes (from its
	// identity), substituted into every operation path; "v1" when unset.
	// Callers that learn the version from the target set it before use,
	// so the paths called and the paths checked come from one place.
	Version string
	// RequestTimeout bounds one HTTP call under the caller's context;
	// the http.Client timeout applies on top of it.
	RequestTimeout time.Duration
	// MaxFilmPages caps the films listing's pages, so a self-referencing
	// cursor cannot loop forever.
	MaxFilmPages int
	// ReasonSanitizer admits a refusal reason into the caller's results;
	// nil keeps the server's reason raw.
	ReasonSanitizer func(string) string

	bodies         []string
	refusals       []string
	refusalRecords []RefusalRecord
}

// RefusalRecord is one refusal the server sent, as read: enough for a
// caller to check the reason, status and action against the live
// contract. The reason is raw server text; publish it only when the
// contract publishes it.
type RefusalRecord struct {
	Method string
	Path   string
	Status int
	Reason string
	Action string
}

// RefusalRecords is every refusal read so far, in order.
func (api *Client) RefusalRecords() []RefusalRecord { return api.refusalRecords }

func (api *Client) version() string {
	if api.Version == "" {
		return "v1"
	}
	return api.Version
}

func (api *Client) timeout() time.Duration {
	if api.RequestTimeout <= 0 {
		return 2 * time.Minute
	}
	return api.RequestTimeout
}

// operationCalls is the one table of the operations this client calls:
// operationId to method and path template. Client methods build their
// paths from it, and OperationCall publishes the same paths so a checker
// can compare them with the live contract instead of copying them.
var operationCalls = map[string]struct{ method, template string }{
	"identity":        {"GET", "/api"},
	"contract":        {"GET", "/api/{version}/contract"},
	"startTvSignIn":   {"POST", "/api/{version}/tv-sign-ins"},
	"finishTvSignIn":  {"POST", "/api/{version}/tv-sign-ins/finish"},
	"findTvApproval":  {"GET", "/api/{version}/tv-approvals/{code}"},
	"approveTvSignIn": {"POST", "/api/{version}/tv-approvals/{code}"},
	"listFilms":       {"GET", "/api/{version}/films"},
	"listDevices":     {"GET", "/api/{version}/devices"},
	"getTitle":        {"GET", "/api/{version}/titles/{titleId}"},
	"startPlayback":   {"POST", "/api/{version}/playbacks"},
	"reportPlayback":  {"POST", "/api/{version}/playbacks/{playbackId}/reports"},
	"endPlayback":     {"DELETE", "/api/{version}/playbacks/{playbackId}"},
	"me":              {"GET", "/api/{version}/me"},
}

// OperationCall is the method and path this client calls for operationId
// at version, from the same table its methods use.
func OperationCall(operationID, version string) (string, string, bool) {
	call, found := operationCalls[operationID]
	if !found {
		return "", "", false
	}
	return call.method, strings.ReplaceAll(call.template, "{version}", version), true
}

func (api *Client) callPath(operationID string) string {
	_, path, _ := OperationCall(operationID, api.version())
	return path
}

// capture keeps one answer body for the leak scan, bounded so a long run
// cannot grow it without limit. Refusals are kept apart: they are what a
// viewer could be shown, so titles are scanned for in them alone.
func (api *Client) Capture(body []byte) {
	if len(body) == 0 || len(api.bodies) >= 1024 {
		return
	}
	text := string(body)
	if len(text) > 8192 {
		text = text[:8192]
	}
	api.bodies = append(api.bodies, text)
	var refused Refusal
	if json.Unmarshal(body, &refused) == nil && refused.Reason != "" {
		api.refusals = append(api.refusals, text)
	}
}

// answerBodies is everything the client read, for the leak scan.
func (api *Client) AnswerBodies() []string { return api.bodies }

// refusalBodies is every refusal body the client read, for the leak scan.
func (api *Client) RefusalBodies() []string { return api.refusals }

func NewClient(target string) *Client {
	return &Client{
		Target:       strings.TrimSuffix(target, "/"),
		Version:      "v1",
		MaxFilmPages: 200,
		HTTP: &http.Client{
			Timeout:       2 * time.Minute,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// refusal is the server's one refusal shape: a reason and what to do.
type Refusal struct {
	Reason string `json:"reason"`
	Action string `json:"action"`
}

// answer is one server reply: its status and its body decoded as asked.
type Answer struct {
	Status int
	Reason string
	// Action is the refusal's action, raw as sent ("" when the answer
	// carried none). The caller checks it against the contract.
	Action string
	Body   []byte
}

// plainRequestError removes the address from a request error. Go's *url.Error
// carries the whole URL, and a playback link in a URL is the permission to
// fetch media: it must never reach a detail, a log or a published result.
// What remains is the operation and the cause, which is enough to diagnose a
// refusal without naming what was refused.
func PlainRequestError(err error) error {
	var failed *url.Error
	if errors.As(err, &failed) {
		return fmt.Errorf("%s: %s", failed.Op, failed.Err)
	}
	return err
}

// send makes one request at path with credential (empty for none) and an
// optional JSON body, and reads the whole answer. The body is data for the
// caller to decode; a refusal's reason is lifted out and its raw text kept
// only in body, for the leak scan, never printed.
func (api *Client) Send(ctx context.Context, method, path, credential string, payload any) (Answer, error) {
	ctx, cancel := context.WithTimeout(ctx, api.timeout())
	defer cancel()
	var reader io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return Answer{}, err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, api.Target+path, reader)
	if err != nil {
		return Answer{}, PlainRequestError(err)
	}
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if credential != "" {
		request.Header.Set("Authorization", "Bearer "+credential)
	}
	response, err := api.HTTP.Do(request)
	if err != nil {
		return Answer{}, PlainRequestError(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return Answer{}, PlainRequestError(err)
	}
	got := Answer{Status: response.StatusCode, Body: body}
	var refused Refusal
	if json.Unmarshal(body, &refused) == nil && refused.Reason != "" {
		got.Action = refused.Action
		if len(api.refusalRecords) < 1024 {
			api.refusalRecords = append(api.refusalRecords, RefusalRecord{
				Method: method, Path: path, Status: response.StatusCode,
				Reason: refused.Reason, Action: refused.Action,
			})
		}
		// The caller's sanitizer decides what is admitted; a nil one
		// keeps the reason raw. The raw body is kept only for the
		// pilot's leak scan and read by nothing else.
		if api.ReasonSanitizer != nil {
			got.Reason = api.ReasonSanitizer(refused.Reason)
		} else {
			got.Reason = refused.Reason
		}
	}
	// Credential-delivery answers are not captured: they carry the new
	// credential to its owner by design, and scanning them could only ever
	// find that. Every other JSON answer is kept for the leak scan.
	deliversCredential := strings.Contains(path, "/tv-sign-ins/finish") ||
		(method == http.MethodPost && strings.HasSuffix(path, "/devices"))
	if !deliversCredential && strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		api.Capture(body)
	}
	return got, nil
}

// filmEntry is one film of the Films list, as the pilot needs it.
type FilmEntry struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type FilmPage struct {
	Films []FilmEntry `json:"films"`
	Next  *string     `json:"next"`
}

// films lists every film the credential may see, following the list's cursor.
func (api *Client) Films(ctx context.Context, credential string) ([]FilmEntry, error) {
	var all []FilmEntry
	cursor := ""
	for page := 0; ; page++ {
		if api.MaxFilmPages > 0 && page >= api.MaxFilmPages {
			return nil, fmt.Errorf("listing films: more than %d pages (a cursor that never ends?)", api.MaxFilmPages)
		}
		path := api.callPath("listFilms") + "?sort=name&limit=200"
		if cursor != "" {
			path += "&from=" + url.QueryEscape(cursor)
		}
		got, err := api.Send(ctx, http.MethodGet, path, credential, nil)
		if err != nil {
			return nil, err
		}
		if got.Status != http.StatusOK {
			return nil, fmt.Errorf("listing films: status %d (%s)", got.Status, got.Reason)
		}
		var page FilmPage
		if err := json.Unmarshal(got.Body, &page); err != nil {
			return nil, fmt.Errorf("listing films: %w", err)
		}
		all = append(all, page.Films...)
		if page.Next == nil || *page.Next == "" {
			return all, nil
		}
		cursor = *page.Next
	}
}

// TrackInfo is one track of one version, as getTitle gives it: only what a
// pick needs.
type TrackInfo struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Codec    string `json:"codec"`
	Text     bool   `json:"text"`
	Beside   bool   `json:"beside"`
	Language string `json:"language"`
}

type TitleVersion struct {
	ID     string      `json:"id"`
	State  string      `json:"state"`
	Tracks []TrackInfo `json:"tracks"`
}

type TitleDetails struct {
	Versions []TitleVersion `json:"versions"`
}

// titleTracks lists, for each version of titleID, the tracks a pick may name.
func (api *Client) TitleTracks(ctx context.Context, credential, titleID string) ([]TitleVersion, error) {
	got, err := api.Send(ctx, http.MethodGet, strings.ReplaceAll(api.callPath("getTitle"), "{titleId}", titleID), credential, nil)
	if err != nil {
		return nil, err
	}
	if got.Status != http.StatusOK {
		return nil, fmt.Errorf("reading the title: status %d (%s)", got.Status, got.Reason)
	}
	var details TitleDetails
	if err := json.Unmarshal(got.Body, &details); err != nil {
		return nil, fmt.Errorf("reading the title: %w", err)
	}
	return details.Versions, nil
}

// pickTracks chooses the recovery gate's picks on one version: its first
// sound track, and its first text subtitle inside the file — a beside-file
// subtitle cannot be picked (the server refuses it rather than substitute),
// so a version holding only beside subtitles has nothing to pick.
func PickTracks(version TitleVersion) (audioID, subtitleID string, err error) {
	for _, track := range version.Tracks {
		// The last sound track: with several, not the default one, so a
		// takeover that lost the pick plays the wrong sound.
		if track.Kind == "audio" {
			audioID = track.ID
		}
		if track.Kind == "subtitle" && track.Text && !track.Beside && subtitleID == "" {
			subtitleID = track.ID
		}
	}
	if audioID == "" {
		return "", "", fmt.Errorf("the film has no audio track to pick")
	}
	if subtitleID == "" {
		return "", "", fmt.Errorf("the film has no text subtitle inside it to pick")
	}
	return audioID, subtitleID, nil
}

// deviceStatement is what a player that goes through the pilot says it can
// play, as a phone-shaped statement with both deliveries.
func DeviceStatement(delivery []string) map[string]any {
	return map[string]any{
		"delivery": delivery,
		"file": map[string]any{
			"containers":   []string{"mp4", "mkv", "mov"},
			"choosesAudio": true,
			"subtitlesByContainer": map[string][]string{
				"mp4": {"subrip", "ass", "hdmv_pgs_subtitle"},
				"mkv": {"subrip", "ass", "hdmv_pgs_subtitle"},
				"mov": {"subrip", "ass", "hdmv_pgs_subtitle"},
			},
		},
		"subtitles": map[string]any{
			"externalText": []string{"webvtt"},
		},
		"video": []map[string]any{{
			"codec": "h264", "profiles": []string{"constrained-baseline", "baseline", "main", "high"}, "maxLevel": 52,
			"maxWidth": 3840, "maxHeight": 2160, "maxFrameRate": 60, "interlaced": false, "ranges": []string{"sdr"}, "dolbyVisionProfiles": []int{},
		}},
		"audio": []map[string]any{
			{"codec": "aac", "maxChannels": 2},
			{"codec": "ac3", "maxChannels": 6},
		},
	}
}

// SentTrack is one track as a Play answer sent it; its Link, where the
// delivery is webvtt, is a media link and travels only in memory.
type SentTrack struct {
	TrackID  string `json:"trackId"`
	Delivery string `json:"delivery"`
	Link     string `json:"link"`
}

// playback is what the pilot keeps of one Play answer.
type Playback struct {
	ID               string      `json:"id"`
	Link             string      `json:"link"`
	Delivery         string      `json:"delivery"`
	StartMs          int64       `json:"startMs"`
	LengthMs         int64       `json:"lengthMs"`
	FileStart        int64       `json:"fileStartMs"`
	StreamStart      int64       `json:"streamStartMs"`
	SelectedAudio    string      `json:"selectedAudioTrackId"`
	SelectedSubtitle string      `json:"selectedSubtitleTrackId"`
	Subtitles        []SentTrack `json:"subtitles"`
	ReportEveryMs    int64       `json:"reportEveryMs"`
}

// play asks to play titleID, at startMs when given, as a player with the
// delivery paths named. A refusal comes back as its reason, not an error:
// the gates count it, they do not stop for it.
func (api *Client) Play(ctx context.Context, credential, titleID string, startMs *int64, delivery []string) (Playback, string, int, error) {
	return api.PlayWithPicks(ctx, credential, titleID, startMs, delivery, "", "")
}

// playWithPicks is play with the viewer's track picks named: empty strings
// keep the server's defaults, as play asks.
func (api *Client) PlayWithPicks(ctx context.Context, credential, titleID string, startMs *int64, delivery []string, audioTrackID, subtitleTrackID string) (Playback, string, int, error) {
	payload := map[string]any{"titleId": titleID, "device": DeviceStatement(delivery)}
	if startMs != nil {
		payload["startMs"] = *startMs
	}
	if audioTrackID != "" {
		payload["audioTrackId"] = audioTrackID
	}
	if subtitleTrackID != "" {
		payload["subtitleTrackId"] = subtitleTrackID
	}
	method, path, _ := OperationCall("startPlayback", api.version())
	got, err := api.Send(ctx, method, path, credential, payload)
	if err != nil {
		return Playback{}, "", 0, err
	}
	if got.Status != http.StatusCreated {
		reason := got.Reason
		if reason == "" {
			reason = fmt.Sprintf("status-%d", got.Status)
		}
		return Playback{}, reason, got.Status, nil
	}
	var started Playback
	if err := json.Unmarshal(got.Body, &started); err != nil {
		return Playback{}, "", got.Status, err
	}
	return started, "", got.Status, nil
}

// report tells the server where credential's playback reached, and waits for
// its acknowledgement: 204 keeps the playback live and keeps the place.
func (api *Client) Report(ctx context.Context, credential, playbackID string, positionMs int64, paused bool) (string, int, error) {
	got, err := api.Send(ctx, http.MethodPost, strings.ReplaceAll(api.callPath("reportPlayback"), "{playbackId}", playbackID), credential,
		map[string]any{"positionMs": positionMs, "paused": paused})
	if err != nil {
		return "", 0, err
	}
	if got.Status == http.StatusNoContent {
		return "", got.Status, nil
	}
	return got.Reason, got.Status, nil
}

// end ends one playback of credential's. Its answer says little and the
// pilot asks for nothing more.
// End ends one playback and says how the asking went: the status, and
// the error when the ask itself failed. A caller that needs to know the
// playback ended (rather than merely that ending was asked for) reads
// both; the pilot's best-effort endings ignore them.
func (api *Client) End(ctx context.Context, credential, playbackID string) (int, error) {
	got, err := api.Send(ctx, http.MethodDelete, strings.ReplaceAll(api.callPath("endPlayback"), "{playbackId}", playbackID), credential, nil)
	if err != nil {
		return 0, err
	}
	return got.Status, nil
}

// valid says whether credential is still a signed-in device's.
func (api *Client) Valid(ctx context.Context, credential string) bool {
	got, err := api.Send(ctx, http.MethodGet, api.callPath("me"), credential, nil)
	return err == nil && got.Status == http.StatusOK
}

// currentDevice names the device carrying credential, from the signed-in
// person's own device list: the one marked current. The list is kept for the
// leak scan like every other answer.
func (api *Client) CurrentDevice(ctx context.Context, credential string) (string, error) {
	got, err := api.Send(ctx, http.MethodGet, api.callPath("listDevices"), credential, nil)
	if err != nil {
		return "", err
	}
	if got.Status != http.StatusOK {
		return "", fmt.Errorf("listing the pilot's devices: status %d (%s)", got.Status, got.Reason)
	}
	var list struct {
		Devices []struct {
			ID      string `json:"id"`
			Current bool   `json:"current"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(got.Body, &list); err != nil {
		return "", err
	}
	for _, device := range list.Devices {
		if device.Current {
			return device.ID, nil
		}
	}
	return "", fmt.Errorf("the device list did not name the current device")
}

// ensureToken gives the credential of the token file at path: the one kept
// there while it still signs in, else a new TV sign-in's, approved by the
// phone credential of approverPath when that file is given, else by a person
// following the printed address. The credential itself is never shown.
func (api *Client) EnsureToken(ctx context.Context, path, approverPath, deviceName string) (string, error) {
	if token, err := LoadToken(path); err == nil {
		if api.Valid(ctx, token) {
			return token, nil
		}
		fmt.Printf("The credential in %s no longer signs in; signing in again.\n", path)
	}
	return api.earnToken(ctx, path, approverPath, deviceName)
}

// FreshToken always earns a new credential by a fresh TV sign-in and
// keeps it at path, never reusing what the file held. A checker that
// claims to exercise sign-in itself uses this: a reused credential
// proves nothing about the sign-in endpoints.
func (api *Client) FreshToken(ctx context.Context, path, approverPath, deviceName string) (string, error) {
	return api.earnToken(ctx, path, approverPath, deviceName)
}

// earnToken is the one TV sign-in: approved by the phone credential of
// approverPath when given, else by a person at the printed address.
func (api *Client) earnToken(ctx context.Context, path, approverPath, deviceName string) (string, error) {
	var approver string
	if approverPath != "" {
		loaded, err := LoadToken(approverPath)
		if err != nil {
			return "", fmt.Errorf("reading the approver token: %w", err)
		}
		approver = loaded
	}
	token, err := api.tvSignIn(ctx, approver, deviceName)
	if err != nil {
		return "", err
	}
	if err := StoreToken(path, token); err != nil {
		return "", fmt.Errorf("keeping the new credential: %w", err)
	}
	fmt.Printf("Signed in as a TV device; its credential is only in %s.\n", path)
	return token, nil
}

// tvStarted is a TV's code and where a person approves it.
type tvStarted struct {
	Code      string `json:"code"`
	ApproveAt string `json:"approveAt"`
	PollAfter int    `json:"pollAfter"`
	ExpiresAt string `json:"expiresAt"`
}

// tvSignIn asks for a code, has it approved, and collects the credential the
// approval earns. With approver (a phone credential) the pilot approves it
// itself; without one it prints where a person approves it and polls.
func (api *Client) tvSignIn(ctx context.Context, approver, deviceName string) (string, error) {
	verifier, err := randomVerifier()
	if err != nil {
		return "", err
	}
	for attempt := 0; attempt < 3; attempt++ {
		started, err := api.tvStart(ctx, challengeFor(verifier), deviceName)
		if err != nil {
			return "", err
		}
		if approver != "" {
			if err := api.tvApprove(ctx, approver, started.Code); err != nil {
				return "", err
			}
		} else {
			fmt.Printf("Approve the TV code %s at %s?code=%s in Octave Web or a phone app; it waits until %s.\n",
				started.Code, started.ApproveAt, url.QueryEscape(started.Code), started.ExpiresAt)
		}
		token, ended, err := api.tvPoll(ctx, started, verifier)
		if err != nil {
			return "", err
		}
		if !ended {
			return token, nil
		}
		// The code ended unapproved or uncollected: a TV starts again.
		verifier, err = randomVerifier()
		if err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("the TV sign-in code ended three times without approval")
}

func (api *Client) tvStart(ctx context.Context, challenge, deviceName string) (tvStarted, error) {
	got, err := api.Send(ctx, http.MethodPost, api.callPath("startTvSignIn"), "", map[string]any{
		"app": "android-tv", "challenge": challenge, "name": deviceName,
	})
	if err != nil {
		return tvStarted{}, err
	}
	if got.Status != http.StatusCreated {
		return tvStarted{}, fmt.Errorf("starting a TV sign-in: status %d (%s)", got.Status, got.Reason)
	}
	var started tvStarted
	if err := json.Unmarshal(got.Body, &started); err != nil {
		return started, err
	}
	return started, nil
}

func (api *Client) tvApprove(ctx context.Context, approver, code string) error {
	path := strings.ReplaceAll(api.callPath("findTvApproval"), "{code}", url.PathEscape(code))
	found, err := api.Send(ctx, http.MethodGet, path, approver, nil)
	if err != nil {
		return err
	}
	if found.Status != http.StatusOK {
		return fmt.Errorf("finding the TV code to approve: status %d (%s)", found.Status, found.Reason)
	}
	done, err := api.Send(ctx, http.MethodPost, path, approver, map[string]any{})
	if err != nil {
		return err
	}
	if done.Status != http.StatusNoContent {
		return fmt.Errorf("approving the TV sign-in: status %d (%s)", done.Status, done.Reason)
	}
	return nil
}

// tvPoll collects an approved code's credential, waiting pollAfter between
// asks. ended says the code is over and a new one must be asked for. The
// finish call may be held by the server for some seconds, so its client
// waits longer than the answer ever takes: a timeout here is the pilot
// giving up, never a measurement.
func (api *Client) tvPoll(ctx context.Context, started tvStarted, verifier string) (string, bool, error) {
	pollAfter := time.Duration(started.PollAfter) * time.Second
	if pollAfter <= 0 || pollAfter > 10*time.Second {
		pollAfter = 5 * time.Second
	}
	for {
		finishCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
		got, err := api.Send(finishCtx, http.MethodPost, api.callPath("finishTvSignIn"), "", map[string]any{
			"code": started.Code, "verifier": verifier,
		})
		cancel()
		if err != nil {
			return "", false, fmt.Errorf("collecting the TV sign-in: %w", err)
		}
		switch got.Status {
		case http.StatusCreated:
			var device struct {
				Credential string `json:"credential"`
			}
			if err := json.Unmarshal(got.Body, &device); err != nil {
				return "", false, err
			}
			if device.Credential == "" {
				return "", false, fmt.Errorf("the approved TV sign-in gave no credential")
			}
			return device.Credential, false, nil
		case http.StatusAccepted:
			select {
			case <-ctx.Done():
				return "", false, ctx.Err()
			case <-time.After(pollAfter):
			}
		case http.StatusUnauthorized:
			return "", true, nil
		case http.StatusBadGateway:
			// A proxy's 502 while an api restarts is not the code ending:
			// keep collecting it while the code is still valid.
			if err := waitForCode(ctx, started.ExpiresAt, pollAfter); err != nil {
				return "", false, fmt.Errorf("collecting the TV sign-in: status %d (%s) while the code was pending: %w", got.Status, got.Reason, err)
			}
		default:
			return "", false, fmt.Errorf("collecting the TV sign-in: status %d (%s)", got.Status, got.Reason)
		}
	}
}

// waitForCode waits pollAfter, or fails when the run or the code runs out,
// whichever comes first. The code's own end is the expiresAt it was given
// with; a proxy answering 502 for longer than that cannot keep it alive.
func waitForCode(ctx context.Context, expiresAt string, pollAfter time.Duration) error {
	waitCtx := ctx
	cancel := func() {}
	if expires, err := time.Parse(time.RFC3339Nano, expiresAt); err == nil {
		waitCtx, cancel = context.WithDeadline(ctx, expires)
	}
	defer cancel()
	timer := time.NewTimer(pollAfter)
	defer timer.Stop()
	select {
	case <-waitCtx.Done():
		return waitCtx.Err()
	case <-timer.C:
		return nil
	}
}
