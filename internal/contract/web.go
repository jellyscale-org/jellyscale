package contract

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"jellyscale/internal/people"
)

const (
	pageKeyHeader            = "Jellyscale-Page-Key"
	loopbackSessionCookie    = "jellyscale"
	secureSessionCookie      = "__Host-jellyscale"
	loopbackWebPendingCookie = "jellyscale_web_sign_in"
	secureWebPendingCookie   = "__Host-jellyscale_sign_in"
	maxWebPendingCookieBytes = 4000
	maxReturnBytes           = 1024
)

func init() {
	registerIn("people.json", "webSignIn", (*Server).webSignIn)
	registerIn("people.json", "finishWebSignIn", (*Server).finishWebSignIn)
}

func (server *Server) isHTTPS() bool {
	public, err := url.Parse(server.deps.PublicAddress)
	return err == nil && public.Scheme == "https"
}

func (server *Server) webSessionCookieName() string {
	if server.isHTTPS() {
		return secureSessionCookie
	}
	return loopbackSessionCookie
}

func (server *Server) webPendingCookieName() string {
	if server.isHTTPS() {
		return secureWebPendingCookie
	}
	return loopbackWebPendingCookie
}

func (server *Server) setWebPendingCookie(writer http.ResponseWriter, value string, life time.Duration) {
	http.SetCookie(writer, &http.Cookie{
		Name:     server.webPendingCookieName(),
		Value:    value,
		Path:     "/",
		MaxAge:   int(life.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   server.isHTTPS(),
	})
}

func (server *Server) expireWebPendingCookie(writer http.ResponseWriter) {
	http.SetCookie(writer, &http.Cookie{
		Name:     server.webPendingCookieName(),
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   server.isHTTPS(),
	})
}

func (server *Server) setWebSessionCookie(writer http.ResponseWriter, value string) {
	http.SetCookie(writer, &http.Cookie{
		Name:     server.webSessionCookieName(),
		Value:    value,
		Path:     "/",
		MaxAge:   int(people.WebMaxLife.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   server.isHTTPS(),
	})
}

func (server *Server) expireWebSessionCookie(writer http.ResponseWriter) {
	http.SetCookie(writer, &http.Cookie{
		Name:     server.webSessionCookieName(),
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   server.isHTTPS(),
	})
}

func namedCookies(request *http.Request, name string) []*http.Cookie {
	var found []*http.Cookie
	for _, cookie := range request.Cookies() {
		if cookie.Name == name {
			found = append(found, cookie)
		}
	}
	return found
}

func (server *Server) redirectWebStartRefusal(writer http.ResponseWriter, request *http.Request, reasonName, action string) {
	server.logRefusal(reasonName)
	query := url.Values{"reason": {reasonName}, "action": {action}}
	http.Redirect(writer, request, server.deps.PublicAddress+"/?"+query.Encode(), http.StatusFound)
}

func (server *Server) redirectWebFragment(writer http.ResponseWriter, request *http.Request, returnPath, appState string, values url.Values) {
	values.Set("state", appState)
	http.Redirect(writer, request, server.deps.PublicAddress+returnPath+"#"+values.Encode(), http.StatusFound)
}

func (server *Server) redirectWebFragmentRefusal(writer http.ResponseWriter, request *http.Request, returnPath, appState, operation string, err error) {
	name := server.reasonFor(operation, err)
	if name != "failed" {
		server.logRefusal(name)
	}
	server.logPeopleFailure(operation, err)
	server.redirectWebFragment(writer, request, returnPath, appState, url.Values{"reason": {name}, "action": {server.reasons[name].Action}})
}

func (server *Server) webSignIn(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	writer.Header().Set("Referrer-Policy", "no-referrer")
	if action, ok := server.checkNavigationOrigin(request); !ok {
		server.redirectWebStartRefusal(writer, request, "wrong-origin", action)
		return
	}
	query, err := parseDeclaredQuery(request.URL.RawQuery, "challenge", "state", "return", "approve", "proveFor", "purpose")
	if err != nil {
		server.redirectWebStartRefusal(writer, request, "invalid-request", "update-app")
		return
	}
	challenges := query["challenge"]
	states := query["state"]
	returns := query["return"]
	approves := query["approve"]
	proveFors := query["proveFor"]
	purposes := query["purpose"]
	if len(challenges) != 1 || len(states) != 1 || len(returns) > 1 || len(approves)+len(proveFors)+len(purposes) > 1 {
		server.redirectWebStartRefusal(writer, request, "invalid-request", "update-app")
		return
	}
	purpose := ""
	if len(purposes) == 1 {
		purpose = purposes[0]
		if purpose != "manage" {
			server.redirectWebStartRefusal(writer, request, "invalid-request", "update-app")
			return
		}
	}
	// Whether a TV waits with the code is not asked: a start reads and writes nothing.
	approve, ok := tvCodeOf(approves)
	if !ok {
		server.redirectWebStartRefusal(writer, request, "invalid-request", "update-app")
		return
	}
	proveFor, ok := tvCodeOf(proveFors)
	if !ok {
		server.redirectWebStartRefusal(writer, request, "invalid-request", "update-app")
		return
	}
	challenge, state := challenges[0], states[0]
	returnPath := "/"
	if len(returns) == 1 {
		returnPath = returns[0]
	}
	if !tokenShape.MatchString(challenge) || !unreservedShape.MatchString(state) || !validReturnAddress(returnPath) {
		server.redirectWebStartRefusal(writer, request, "invalid-request", "update-app")
		return
	}
	var authorize, sealed string
	switch {
	case purpose == "manage":
		authorize, sealed, err = server.deps.People.BeginManagementProof(request.Context(), challenge, state, returnPath)
	case approve != "":
		authorize, sealed, err = server.deps.People.BeginTVProof(request.Context(), approve, challenge, state, returnPath)
	case proveFor != "":
		authorize, sealed, err = server.deps.People.BeginWebProving(request.Context(), proveFor, challenge, state, returnPath)
	default:
		authorize, sealed, err = server.deps.People.BeginWeb(request.Context(), challenge, state, returnPath)
	}
	if err != nil {
		server.redirectWebFragmentRefusal(writer, request, returnPath, state, "webSignIn", err)
		return
	}
	// Fail-safe so the server never sends a cookie a browser would drop silently.
	if len(server.webPendingCookieName())+1+len(sealed) > maxWebPendingCookieBytes {
		server.redirectWebStartRefusal(writer, request, "invalid-request", "update-app")
		return
	}
	server.setWebPendingCookie(writer, sealed, people.PendingLife)
	http.Redirect(writer, request, authorize, http.StatusFound)
}

// tvCodeOf reads a TV's code given at most once, as a start takes it: none
// is "", and one of the wrong shape is not ok.
func tvCodeOf(values []string) (string, bool) {
	if len(values) == 0 {
		return "", true
	}
	return people.NormalizeTVCode(values[0])
}

func (server *Server) webPendingOf(request *http.Request) (people.Pending, bool) {
	cookies := namedCookies(request, server.webPendingCookieName())
	if len(cookies) != 1 {
		return people.Pending{}, false
	}
	pending, err := server.deps.People.OpenPending(cookies[0].Value)
	if err != nil || !pending.Web || !validReturnAddress(pending.Return) {
		return people.Pending{}, false
	}
	return pending, true
}

func (server *Server) finishWebSignIn(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	if action, ok := server.checkBrowserOrigin(request); !ok {
		server.refuse(writer, "wrong-origin", action)
		return
	}
	mediaType, _, mediaErr := mime.ParseMediaType(request.Header.Get("Content-Type"))
	if mediaErr != nil || !strings.EqualFold(mediaType, "application/json") {
		server.refuse(writer, "invalid-request", "")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, bodyLimit))
	if isReadTimeout(err) {
		server.logFailure("finishWebSignIn", "a request timed out")
		writer.Header().Set("Connection", "close")
		server.refuse(writer, "request-timed-out", "")
		return
	}
	if err != nil {
		server.refuse(writer, "invalid-request", "")
		return
	}
	var body struct {
		Code    string          `json:"code"`
		PageKey string          `json:"pageKey"`
		Name    json.RawMessage `json:"name"`
	}
	err = json.Unmarshal(raw, &body)
	name, validName := requestedDeviceName(body.Name)
	if err != nil || !validName || !tokenShape.MatchString(body.Code) || !unreservedShape.MatchString(body.PageKey) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	pending, ok := server.webPendingOf(request)
	if !ok {
		server.refuse(writer, string(people.SignInEnded), "")
		return
	}
	sessionCookie, device, waited, err := server.deps.People.FinishWebSignIn(request.Context(), pending, body.Code, body.PageKey, name)
	if waited {
		server.logFailure("finishWebSignIn", "the sign-in request bound was reached")
	}
	if err != nil {
		server.refuseError(writer, "finishWebSignIn", err)
		return
	}
	server.setWebSessionCookie(writer, sessionCookie)
	// A sign-in started from a TV's code keeps its pending sign-in, which its
	// proof is bound to, until the cookie's own end.
	if pending.Approve == "" {
		server.expireWebPendingCookie(writer)
	}
	writeJSON(writer, http.StatusCreated, map[string]any{"device": deviceAnswer(device)})
}

func (server *Server) webSignedIn(writer http.ResponseWriter, request *http.Request, operation string, sessionCookies []*http.Cookie, pageKeys []string) (*http.Request, bool) {
	if action, ok := server.checkBrowserOrigin(request); !ok {
		server.refuse(writer, "wrong-origin", action)
		return nil, false
	}
	if len(sessionCookies) != 1 || len(pageKeys) != 1 || !tokenShape.MatchString(sessionCookies[0].Value) || !unreservedShape.MatchString(pageKeys[0]) {
		server.refuse(writer, string(people.NotSignedIn), "")
		return nil, false
	}
	viewer, err := server.deps.People.WebViewerOf(request.Context(), sessionCookies[0].Value, pageKeys[0])
	if err != nil {
		server.refuseError(writer, operation, err)
		return nil, false
	}
	markConnPhase(request.Context(), phaseVerified)
	return request.WithContext(context.WithValue(request.Context(), viewerKey{}, viewer)), true
}
