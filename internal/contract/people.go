package contract

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"jellyscale/internal/collection"
	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/people"
	"jellyscale/internal/playback"
)

const (
	pendingCookie         = "jellyscale_sign_in"
	pendingCookiePath     = "/api/v1/sign-in"
	signInEndedLine       = "This sign-in has ended. Go back to Octave and start again."
	bodyLimit             = 4 << 10
	signInReturnWorkLimit = 20 * time.Second
)

var (
	// A challenge, a code, and a device credential are 32 bytes as unpadded base64url.
	tokenShape = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	// A verifier and an app's state are RFC 7636's unreserved characters.
	unreservedShape = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
	uuidShape       = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
)

func init() {
	registerIn("people.json", "signIn", (*Server).signIn)
	registerIn("people.json", "signInReturn", (*Server).signInReturn)
	registerIn("people.json", "createDevice", (*Server).createDevice)
	registerIn("people.json", "listDevices", (*Server).listDevices)
	registerIn("people.json", "signOutDevice", (*Server).signOutDevice)
	registerIn("people.json", "me", (*Server).me)
	registerIn("people.json", "signOut", (*Server).signOut)
	registerIn("people.json", "getLanguagePreferences", (*Server).getLanguagePreferences)
	registerIn("people.json", "setLanguagePreferences", (*Server).setLanguagePreferences)
	registerIn("people.json", "listProfiles", (*Server).listProfiles)
	registerIn("people.json", "selectProfile", (*Server).selectProfile)
	registerIn("people.json", "createProfile", (*Server).createProfile)
	registerIn("people.json", "renameProfile", (*Server).renameProfile)
	registerIn("people.json", "removeProfile", (*Server).removeProfile)
	registerIn("people.json", "getTrackPicks", (*Server).getTrackPicks)
	registerIn("people.json", "setTrackPicks", (*Server).setTrackPicks)
}

type viewerKey struct{}

// viewerOf is who the router found the request's credential to name.
func viewerOf(request *http.Request) people.Viewer {
	viewer, _ := request.Context().Value(viewerKey{}).(people.Viewer)
	return viewer
}

// signedIn reads a native credential from Authorization: Bearer, or a browser
// sign-in from the session cookie together with Jellyscale-Page-Key, and gives
// the request its viewer. It answers a request it refuses.
func (server *Server) signedIn(writer http.ResponseWriter, request *http.Request, operation string) (*http.Request, bool) {
	authValues := request.Header.Values("Authorization")
	if len(authValues) > 0 {
		if len(authValues) != 1 {
			server.refuse(writer, string(people.NotSignedIn), "")
			return nil, false
		}
		scheme, credential, _ := strings.Cut(authValues[0], " ")
		if !strings.EqualFold(scheme, "Bearer") || !tokenShape.MatchString(credential) {
			server.refuse(writer, string(people.NotSignedIn), "")
			return nil, false
		}
		viewer, err := server.deps.People.ViewerOf(request.Context(), credential)
		if err != nil {
			server.refuseError(writer, operation, err)
			return nil, false
		}
		markConnPhase(request.Context(), phaseVerified)
		return request.WithContext(context.WithValue(request.Context(), viewerKey{}, viewer)), true
	}
	sessionCookies := namedCookies(request, server.webSessionCookieName())
	pageKeys := request.Header.Values(pageKeyHeader)
	if len(sessionCookies) > 0 || len(pageKeys) > 0 {
		return server.webSignedIn(writer, request, operation, sessionCookies, pageKeys)
	}
	server.refuse(writer, string(people.NotSignedIn), "")
	return nil, false
}

// reasonFor names an error from a domain. A failure that is not a refusal is
// logged with its cause.
func (server *Server) reasonFor(operation string, err error) string {
	var refused people.Refusal
	if errors.As(err, &refused) {
		return string(refused)
	}
	// A canceled request has nobody left to answer, and is no failure.
	if db.IsAway(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "unavailable"
	}
	server.logFailure(operation, db.Cause(err, Location()))
	return "failed"
}

func (server *Server) logPeopleFailure(operation string, err error) {
	var failure people.Failure
	if !errors.As(err, &failure) {
		return
	}
	if failure.Refusal == people.ProviderUnavailable || failure.Refusal == people.ProviderRefused || failure.Refusal == people.TooBusy {
		server.logFailure(operation, failure.Cause)
	}
	if failure.Bound != "" {
		server.logFailure(operation, failure.Bound)
	}
}

func (server *Server) refuseError(writer http.ResponseWriter, operation string, err error) string {
	name := server.reasonFor(operation, err)
	if name == "failed" {
		// Logged as a failure above, and not counted again as a refusal.
		writeRefusal(writer, http.StatusInternalServerError, "failed", "retry")
		return name
	}
	server.logPeopleFailure(operation, err)
	var failure people.Failure
	if errors.As(err, &failure) && failure.RetryAfter > 0 {
		writer.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(failure.RetryAfter.Seconds())))))
	}
	server.refuse(writer, name, "")
	return name
}

// returnTo sends the browser back to the app, with the state the app sent.
func returnTo(writer http.ResponseWriter, request *http.Request, returnAddress, appState string, answer url.Values) {
	answer.Set("state", appState)
	http.Redirect(writer, request, returnAddress+"?"+answer.Encode(), http.StatusFound)
}

// redirectRefusal sends the browser back to the app with the reason and the
// next action.
func (server *Server) redirectRefusal(writer http.ResponseWriter, request *http.Request, returnAddress, appState, operation string, err error) {
	name := server.reasonFor(operation, err)
	if name != "failed" {
		server.logRefusal(name)
	}
	// A refusal for the provider, the connection to it, or a reached bound also
	// says why, for the operator.
	server.logPeopleFailure(operation, err)
	returnTo(writer, request, returnAddress, appState, url.Values{"reason": {name}, "action": {server.reasons[name].Action}})
}

// parseDeclaredQuery parses only the named query parameters (matched in any
// letter case) from rawQuery. Stray parameters are ignored even when malformed
// or carrying a semicolon; a declared parameter whose pair is malformed or
// carries a raw semicolon returns an error.
func parseDeclaredQuery(rawQuery string, declared ...string) (url.Values, error) {
	values := url.Values{}
	for rawQuery != "" {
		var pair string
		pair, rawQuery, _ = strings.Cut(rawQuery, "&")
		if pair == "" {
			continue
		}
		rawKey, rawValue, _ := strings.Cut(pair, "=")
		if strings.Contains(rawKey, ";") {
			continue
		}
		key, err := url.QueryUnescape(rawKey)
		if err != nil {
			continue
		}
		canonical, ok := matchDeclaredName(key, declared)
		if !ok {
			continue
		}
		if strings.Contains(rawValue, ";") {
			return nil, errors.New("semicolon in declared query parameter")
		}
		value, err := url.QueryUnescape(rawValue)
		if err != nil {
			return nil, err
		}
		values[canonical] = append(values[canonical], value)
	}
	return values, nil
}

func matchDeclaredName(key string, declared []string) (string, bool) {
	for _, name := range declared {
		if strings.EqualFold(key, name) {
			return name, true
		}
	}
	return "", false
}

func (server *Server) signIn(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	writer.Header().Set("Cache-Control", "no-store")
	query, err := parseDeclaredQuery(request.URL.RawQuery, "app", "challenge", "state", "redirected")
	if err != nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	apps := query["app"]
	challenges := query["challenge"]
	states := query["state"]
	redirecteds := query["redirected"]
	if len(apps) != 1 || len(challenges) != 1 || len(states) != 1 || len(redirecteds) > 1 {
		server.refuse(writer, "invalid-request", "")
		return
	}
	app, challenge, state := apps[0], challenges[0], states[0]
	redirected := ""
	if len(redirecteds) == 1 {
		redirected = redirecteds[0]
	}
	returnAddress, known := server.returnAddresses[app]
	if !known || !tokenShape.MatchString(challenge) || !unreservedShape.MatchString(state) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	// The cookie must be set on the host the provider returns to. Once only, so
	// that a proxy that rewrites Host can't loop the browser.
	public, _ := url.Parse(server.deps.PublicAddress) // Checked with the configuration.
	if !strings.EqualFold(request.Host, public.Host) && redirected != "1" {
		query := url.Values{"app": {app}, "challenge": {challenge}, "state": {state}, "redirected": {"1"}}
		http.Redirect(writer, request, server.deps.PublicAddress+request.URL.EscapedPath()+"?"+query.Encode(), http.StatusFound)
		return
	}
	authorize, sealed, err := server.deps.People.Begin(request.Context(), app, challenge, state)
	if err != nil {
		server.redirectRefusal(writer, request, returnAddress, state, "signIn", err)
		return
	}
	http.SetCookie(writer, &http.Cookie{
		Name:     pendingCookie,
		Value:    sealed,
		Path:     pendingCookiePath,
		MaxAge:   int(people.PendingLife.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   public.Scheme == "https",
	})
	http.Redirect(writer, request, authorize, http.StatusFound)
}

// phonePendingOf reads the browser's phone pending sign-in, if it has one that opens.
func (server *Server) phonePendingOf(request *http.Request) (people.Pending, string, bool) {
	cookie, err := request.Cookie(pendingCookie)
	if err != nil {
		return people.Pending{}, "", false
	}
	pending, err := server.deps.People.OpenPending(cookie.Value)
	if err != nil || pending.Web {
		return people.Pending{}, "", false
	}
	returnAddress, known := server.returnAddresses[pending.App]
	return pending, returnAddress, known
}

func (server *Server) writeUnmatchedSignInReturn(writer http.ResponseWriter, cause string) {
	server.logRefusal(string(people.SignInEnded))
	server.logFailure("signInReturn", cause)
	writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	writer.WriteHeader(http.StatusBadRequest)
	_, _ = io.WriteString(writer, signInEndedLine+"\n")
}

func (server *Server) signInReturn(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	writer.Header().Set("Referrer-Policy", "no-referrer")
	query, err := parseDeclaredQuery(request.URL.RawQuery, "state", "code", "error")
	if err != nil {
		server.writeUnmatchedSignInReturn(writer, "the provider answer's query could not be read")
		return
	}
	webPending, hasWeb := server.webPendingOf(request)
	phonePending, returnAddress, hasPhone := server.phonePendingOf(request)
	if !hasWeb && !hasPhone {
		server.writeUnmatchedSignInReturn(writer, "no pending sign-in matched the answer")
		return
	}
	var unmatchedCause string
	if hasWeb {
		cause, matched := people.MatchPendingReturn(webPending, query)
		if matched {
			server.finishWebReturn(writer, request, webPending, query)
			return
		}
		unmatchedCause = cause
	}
	if hasPhone {
		cause, matched := people.MatchPendingReturn(phonePending, query)
		if matched {
			server.finishPhoneReturn(writer, request, phonePending, returnAddress, query)
			return
		}
		unmatchedCause = cause
	}
	server.writeUnmatchedSignInReturn(writer, unmatchedCause)
}

func (server *Server) finishWebReturn(writer http.ResponseWriter, request *http.Request, pending people.Pending, query url.Values) {
	workCtx, cancel := context.WithTimeout(request.Context(), signInReturnWorkLimit)
	defer cancel()
	issued, waited, err := server.deps.People.Finish(workCtx, pending, query)
	if waited {
		server.logFailure("signInReturn", "the provider sign-in bound was reached")
	}
	if err != nil {
		server.expireWebPendingCookie(writer)
		server.redirectWebFragmentRefusal(writer, request, pending.Return, pending.AppState, "signInReturn", err)
		return
	}
	// Keep the web pending cookie so finishWebSignIn, and approveTvSignIn for
	// a proof, can bind what was issued to it. With a proof it is set again to
	// last as long as the proof, however long the person took at the provider.
	values := url.Values{}
	if issued.Code != "" {
		values.Set("code", issued.Code)
	}
	if issued.Proof != "" {
		values.Set("proof", issued.Proof)
		// webPendingOf found exactly one such cookie before the return was matched to it.
		server.setWebPendingCookie(writer, namedCookies(request, server.webPendingCookieName())[0].Value, people.ProofLife)
	}
	server.redirectWebFragment(writer, request, pending.Return, pending.AppState, values)
}

func (server *Server) finishPhoneReturn(writer http.ResponseWriter, request *http.Request, pending people.Pending, returnAddress string, query url.Values) {
	http.SetCookie(writer, &http.Cookie{
		Name:     pendingCookie,
		Path:     pendingCookiePath,
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   server.isHTTPS(),
	})
	workCtx, cancel := context.WithTimeout(request.Context(), signInReturnWorkLimit)
	defer cancel()
	issued, waited, err := server.deps.People.Finish(workCtx, pending, query)
	if waited {
		server.logFailure("signInReturn", "the provider sign-in bound was reached")
	}
	if err != nil {
		server.redirectRefusal(writer, request, returnAddress, pending.AppState, "signInReturn", err)
		return
	}
	returnTo(writer, request, returnAddress, pending.AppState, url.Values{"code": {issued.Code}})
}

func isReadTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (server *Server) createDevice(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	writer.Header().Set("Cache-Control", "no-store")
	raw, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, bodyLimit))
	if isReadTimeout(err) {
		server.logFailure("createDevice", "a request timed out")
		writer.Header().Set("Connection", "close")
		server.refuse(writer, "request-timed-out", "")
		return
	}
	if err != nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	var body struct {
		Code     string          `json:"code"`
		Verifier string          `json:"verifier"`
		Name     json.RawMessage `json:"name"`
	}
	err = json.Unmarshal(raw, &body)
	name, validName := requestedDeviceName(body.Name)
	if err != nil || !validName || !tokenShape.MatchString(body.Code) || !unreservedShape.MatchString(body.Verifier) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	credential, device, waited, err := server.deps.People.CreateDevice(request.Context(), body.Code, body.Verifier, name)
	if waited {
		server.logFailure("createDevice", "the sign-in request bound was reached")
	}
	if err != nil {
		server.refuseError(writer, "createDevice", err)
		return
	}
	writeJSON(writer, http.StatusCreated, map[string]any{"credential": credential, "device": deviceAnswer(device)})
}

func requestedDeviceName(raw json.RawMessage) (string, bool) {
	if raw == nil {
		return "", true
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}
	name, ok := value.(string)
	return name, ok
}

func deviceAnswer(device people.Device) map[string]any {
	return map[string]any{
		"id":          device.ID,
		"app":         device.App,
		"name":        device.Name,
		"signedInAt":  device.SignedInAt.UTC().Format(time.RFC3339Nano),
		"lastUsedAt":  device.LastUsedAt.UTC().Format(time.RFC3339Nano),
		"current":     device.Current,
		"shared":      device.Shared,
		"pinRequired": device.PinRequired,
	}
}

func (server *Server) listDevices(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	devices, err := server.deps.People.ListDevices(request.Context(), viewerOf(request))
	if err != nil {
		server.refuseError(writer, "listDevices", err)
		return
	}
	answer := make([]map[string]any, len(devices))
	for index, device := range devices {
		answer[index] = deviceAnswer(device)
	}
	writeJSON(writer, http.StatusOK, map[string]any{"devices": answer})
}

func (server *Server) signOutDevice(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if err := server.deps.People.SignOutDevice(request.Context(), viewerOf(request), params["id"]); err != nil {
		server.refuseError(writer, "signOutDevice", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (server *Server) me(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	viewer := viewerOf(request)
	name, err := server.deps.People.AccountName(request.Context(), viewer)
	if err != nil {
		server.refuseError(writer, "me", err)
		return
	}
	answer := map[string]any{"isOperator": viewer.IsOperator}
	// Left out, as the contract says, so a client tests for the field and not for an empty string.
	if name != "" {
		answer["accountName"] = name
	}
	writeJSON(writer, http.StatusOK, answer)
}

// languagePreferences is the shape of the read answer and the write request:
// every mode is always named, and a language is null when none is preferred.
type languagePreferences struct {
	AudioMode                 string  `json:"audioMode"`
	PreferredAudioLanguage    *string `json:"preferredAudioLanguage"`
	SubtitleMode              string  `json:"subtitleMode"`
	PreferredSubtitleLanguage *string `json:"preferredSubtitleLanguage"`
}

func preferencesAnswer(kept people.LanguagePreferences) languagePreferences {
	return languagePreferences{
		AudioMode: kept.AudioMode, PreferredAudioLanguage: kept.PreferredAudioLanguage,
		SubtitleMode: kept.SubtitleMode, PreferredSubtitleLanguage: kept.PreferredSubtitleLanguage,
	}
}

func (server *Server) getLanguagePreferences(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	kept, err := server.deps.People.LanguagePreferences(request.Context(), viewerOf(request))
	if err != nil {
		server.refuseError(writer, "getLanguagePreferences", err)
		return
	}
	writeJSON(writer, http.StatusOK, preferencesAnswer(kept))
}

func (server *Server) setLanguagePreferences(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	var body languagePreferences
	if !server.readBody(writer, request, "setLanguagePreferences", bodyLimit, &body) {
		return
	}
	preferences, valid := declaredPreferences(body)
	if !valid {
		server.refuse(writer, "invalid-request", "")
		return
	}
	kept, err := server.deps.People.SetLanguagePreferences(request.Context(), viewerOf(request), preferences)
	if err != nil {
		server.refuseError(writer, "setLanguagePreferences", err)
		return
	}
	writeJSON(writer, http.StatusOK, preferencesAnswer(kept))
}

func declaredPreferences(body languagePreferences) (people.LanguagePreferences, bool) {
	switch body.AudioMode {
	case people.AudioOriginal, people.AudioPreferred:
	default:
		return people.LanguagePreferences{}, false
	}
	switch body.SubtitleMode {
	case people.SubtitlesOff, people.SubtitlesNeeded, people.SubtitlesAlways:
	default:
		return people.LanguagePreferences{}, false
	}
	audio, ok := preferredLanguage(body.PreferredAudioLanguage)
	if !ok {
		return people.LanguagePreferences{}, false
	}
	subtitle, ok := preferredLanguage(body.PreferredSubtitleLanguage)
	if !ok {
		return people.LanguagePreferences{}, false
	}
	if body.AudioMode == people.AudioOriginal && audio != nil ||
		body.AudioMode == people.AudioPreferred && audio == nil {
		return people.LanguagePreferences{}, false
	}
	return people.LanguagePreferences{AudioMode: body.AudioMode, PreferredAudioLanguage: audio,
		SubtitleMode: body.SubtitleMode, PreferredSubtitleLanguage: subtitle}, true
}

// preferredLanguage normalizes a language into the single form getTitle's track
// facts use, so a stored preference can be matched against a published track.
func preferredLanguage(raw *string) (*string, bool) {
	if raw == nil {
		return nil, true
	}
	normalized := library.NormalizeLanguage(*raw)
	if normalized == "" {
		return nil, false
	}
	return &normalized, true
}

// softHint is a Play preference that can never refuse the request: a value that
// is not a language names no track, and so changes nothing.
func softHint(raw *string) string {
	if raw == nil {
		return ""
	}
	return library.NormalizeLanguage(*raw)
}

// trackPicks is the shape of the read answer and the write request: either
// track may be null when the profile keeps no choice of that kind.
type trackPicks struct {
	AudioTrackID    *string `json:"audioTrackId"`
	SubtitleTrackID *string `json:"subtitleTrackId"`
	SubtitlesOff    bool    `json:"subtitlesOff"`
}

func trackPicksAnswer(kept people.TrackPicks) trackPicks {
	return trackPicks{AudioTrackID: kept.AudioTrackID, SubtitleTrackID: kept.SubtitleTrackID, SubtitlesOff: kept.SubtitlesOff}
}

func (server *Server) getTrackPicks(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if !uuidShape.MatchString(params["titleId"]) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	kept, err := server.deps.People.TrackPicks(request.Context(), viewerOf(request), params["titleId"])
	if err != nil {
		server.refuseError(writer, "getTrackPicks", err)
		return
	}
	writeJSON(writer, http.StatusOK, trackPicksAnswer(kept))
}

func (server *Server) setTrackPicks(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if !uuidShape.MatchString(params["titleId"]) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	var body *trackPicks
	if !server.readBody(writer, request, "setTrackPicks", bodyLimit, &body) {
		return
	}
	if body == nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	picks, valid := declaredTrackPicks(*body)
	if !valid {
		server.refuse(writer, "invalid-request", "")
		return
	}
	// Each pick is kept with what the track is, so its like is found on another
	// device or episode; one that can't be looked up is kept by id alone.
	var film bool
	describe := func(id *string) (*people.KeptTrack, error) {
		if id == nil {
			return nil, nil
		}
		track, isFilm, err := collection.PickedTrack(request.Context(), server.deps.DB, params["titleId"], *id)
		film = isFilm
		if errors.Is(err, collection.ErrTrackGone) || errors.Is(err, collection.ErrBeingChecked) {
			return &people.KeptTrack{ID: *id}, nil
		}
		if err != nil {
			return nil, err
		}
		described := playback.Described(track)
		return &described, nil
	}
	var err error
	if picks.Audio, err = describe(picks.AudioTrackID); err == nil {
		picks.Subtitle, err = describe(picks.SubtitleTrackID)
	}
	if err != nil {
		server.refuseError(writer, "setTrackPicks", err)
		return
	}
	kept, err := server.deps.People.SetTrackPicks(request.Context(), viewerOf(request), params["titleId"], picks, film)
	if err != nil {
		server.refuseError(writer, "setTrackPicks", err)
		return
	}
	writeJSON(writer, http.StatusOK, trackPicksAnswer(kept))
}

// declaredTrackPicks keeps track IDs as the opaque strings getTitle gives,
// bounded and without whitespace or control characters; null or omitted names no pick.
func declaredTrackPicks(body trackPicks) (people.TrackPicks, bool) {
	audio, ok := keptTrackID(body.AudioTrackID)
	if !ok {
		return people.TrackPicks{}, false
	}
	subtitle, ok := keptTrackID(body.SubtitleTrackID)
	if !ok || body.SubtitlesOff && subtitle != nil {
		return people.TrackPicks{}, false
	}
	return people.TrackPicks{AudioTrackID: audio, SubtitleTrackID: subtitle, SubtitlesOff: body.SubtitlesOff}, true
}

func keptTrackID(raw *string) (*string, bool) {
	if raw == nil {
		return nil, true
	}
	if len(*raw) == 0 || len(*raw) > 256 || strings.IndexFunc(*raw, func(char rune) bool { return unicode.IsSpace(char) || unicode.IsControl(char) }) >= 0 {
		return nil, false
	}
	return raw, true
}

func (server *Server) signOut(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	viewer := viewerOf(request)
	if err := server.deps.People.SignOut(request.Context(), viewer); err != nil {
		server.refuseError(writer, "signOut", err)
		return
	}
	if viewer.Web {
		server.expireWebSessionCookie(writer)
	}
	writer.WriteHeader(http.StatusNoContent)
}

func profileAnswer(profile people.Profile) map[string]any {
	return map[string]any{
		"id":          profile.ID,
		"name":        profile.Name,
		"current":     profile.Current,
		"limited":     profile.Limited,
		"protected":   profile.Protected,
		"pinRequired": profile.PinRequired,
	}
}

func (server *Server) listProfiles(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	profiles, err := server.deps.People.Profiles(request.Context(), viewerOf(request))
	if err != nil {
		server.refuseError(writer, "listProfiles", err)
		return
	}
	answer := make([]map[string]any, len(profiles))
	for index, profile := range profiles {
		answer[index] = profileAnswer(profile)
	}
	writeJSON(writer, http.StatusOK, map[string]any{"profiles": answer})
}

func (server *Server) selectProfile(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	raw, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, bodyLimit))
	if isReadTimeout(err) {
		server.logFailure("selectProfile", "a request timed out")
		writer.Header().Set("Connection", "close")
		server.refuse(writer, "request-timed-out", "")
		return
	}
	if err != nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	profileID, pin, ok := declaredProfileSelection(raw)
	if !ok {
		server.refuse(writer, "invalid-request", "")
		return
	}
	err = server.deps.People.SelectProfileWithPin(request.Context(), viewerOf(request), profileID, pin)
	if errors.Is(err, people.ErrProfileNotAvailable) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	if err != nil {
		server.refuseError(writer, "selectProfile", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

// declaredProfileSelection reads profileId and optional pin from a selectProfile
// body. Unknown fields are ignored; repeated profileId/pin, malformed JSON or a
// value that is not a string is invalid-request, so a parser difference cannot
// make two owners see different selections.
func declaredProfileSelection(raw []byte) (string, string, bool) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return "", "", false
	}
	var profileID, pin string
	found := false
	foundPin := false
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return "", "", false
		}
		key, ok := keyToken.(string)
		if !ok {
			return "", "", false
		}
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return "", "", false
		}
		switch {
		case strings.EqualFold(key, "profileId"):
			if found {
				return "", "", false
			}
			var decoded any
			if err := json.Unmarshal(value, &decoded); err != nil {
				return "", "", false
			}
			text, ok := decoded.(string)
			if !ok {
				return "", "", false
			}
			profileID, found = text, true
		case strings.EqualFold(key, "pin"):
			if foundPin {
				return "", "", false
			}
			var decoded any
			if err := json.Unmarshal(value, &decoded); err != nil {
				return "", "", false
			}
			text, ok := decoded.(string)
			if !ok {
				return "", "", false
			}
			pin, foundPin = text, true
		}
	}
	if _, err := decoder.Token(); err != nil {
		return "", "", false
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		return "", "", false
	}
	return profileID, pin, found
}

// declaredProfileName reads the name that adding or renaming a person sends,
// and answers a body that has none: missing or not text is invalid-request,
// while text that cleans to nothing is for the people service to refuse.
func (server *Server) declaredProfileName(writer http.ResponseWriter, request *http.Request, operation string) (string, bool) {
	var body struct {
		Name *string `json:"name"`
	}
	if !server.readBody(writer, request, operation, bodyLimit, &body) {
		return "", false
	}
	if body.Name == nil {
		server.refuse(writer, "invalid-request", "")
		return "", false
	}
	return *body.Name, true
}

func (server *Server) createProfile(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	name, ok := server.declaredProfileName(writer, request, "createProfile")
	if !ok {
		return
	}
	profile, err := server.deps.People.CreateProfile(request.Context(), viewerOf(request), name)
	if err != nil {
		server.refuseError(writer, "createProfile", err)
		return
	}
	writeJSON(writer, http.StatusCreated, profileAnswer(profile))
}

func (server *Server) renameProfile(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	name, ok := server.declaredProfileName(writer, request, "renameProfile")
	if !ok {
		return
	}
	profile, err := server.deps.People.RenameProfile(request.Context(), viewerOf(request), params["profileId"], name)
	if err != nil {
		server.refuseError(writer, "renameProfile", err)
		return
	}
	writeJSON(writer, http.StatusOK, profileAnswer(profile))
}

func (server *Server) removeProfile(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if err := server.deps.People.RemoveProfile(request.Context(), viewerOf(request), params["profileId"]); err != nil {
		server.refuseError(writer, "removeProfile", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}
