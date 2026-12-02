package contract

import (
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"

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

func (server *Server) setWebPendingCookie(writer http.ResponseWriter, value string) {
	http.SetCookie(writer, &http.Cookie{
		Name:     server.webPendingCookieName(),
		Value:    value,
		Path:     "/",
		MaxAge:   int(people.PendingLife.Seconds()),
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

// originKey normalizes scheme, host and default port for origin comparison.
func originKey(parsed *url.URL) (string, bool) {
	if parsed == nil || parsed.User != nil {
		return "", false
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return "", false
	}
	port := parsed.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	return scheme + "\x00" + host + "\x00" + port, true
}

func sameOriginHeader(raw, publicAddress string) bool {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	public, err := url.Parse(publicAddress)
	if err != nil {
		return false
	}
	got, gotOK := originKey(parsed)
	want, wantOK := originKey(public)
	return gotOK && wantOK && got == want
}

func sameOriginURL(raw, publicAddress string) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	public, err := url.Parse(publicAddress)
	if err != nil {
		return false
	}
	got, gotOK := originKey(parsed)
	want, wantOK := originKey(public)
	return gotOK && wantOK && got == want
}

// checkNavigationOrigin checks the browser-reported origin of webSignIn.
// A navigation carries no Origin header, so Sec-Fetch-Site must be same-origin
// and any Referer must share the configured publicAddress origin.
func (server *Server) checkNavigationOrigin(request *http.Request) (string, bool) {
	sites := request.Header.Values("Sec-Fetch-Site")
	if len(sites) == 0 {
		return "update-app", false
	}
	if len(sites) != 1 || sites[0] != "same-origin" {
		return "ask-operator", false
	}
	referers := request.Header.Values("Referer")
	if len(referers) > 1 {
		return "ask-operator", false
	}
	if len(referers) == 1 && referers[0] != "" && !sameOriginURL(referers[0], server.deps.PublicAddress) {
		return "ask-operator", false
	}
	return "", true
}

// checkBrowserOrigin checks Sec-Fetch-Site and Origin against publicAddress
// rather than Host, because a reverse proxy may rewrite Host.
func (server *Server) checkBrowserOrigin(request *http.Request) (string, bool) {
	sites := request.Header.Values("Sec-Fetch-Site")
	origins := request.Header.Values("Origin")
	if len(sites) == 0 && len(origins) == 0 {
		return "update-app", false
	}
	if len(sites) > 1 || (len(sites) == 1 && sites[0] != "same-origin") {
		return "ask-operator", false
	}
	if len(origins) > 1 || (len(origins) == 1 && !sameOriginHeader(origins[0], server.deps.PublicAddress)) {
		return "ask-operator", false
	}
	return "", true
}

func isHexDigit(ch byte) bool {
	return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f') || (ch >= 'A' && ch <= 'F')
}

// isReturnURLByte reports whether ch is an RFC 3986 unreserved or reserved
// byte other than '#', or '%'.
func isReturnURLByte(ch byte) bool {
	if (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
		return true
	}
	switch ch {
	case '-', '.', '_', '~', ':', '/', '?', '[', ']', '@', '!', '$', '&', '\'', '(', ')', '*', '+', ',', ';', '=', '%':
		return true
	}
	return false
}

// validReturnAddress enforces open-redirect safety and cookie size bounds for
// Octave Web's return path and query.
func validReturnAddress(raw string) bool {
	if len(raw) == 0 || len(raw) > maxReturnBytes || raw[0] != '/' {
		return false
	}
	if len(raw) > 1 && (raw[1] == '/' || raw[1] == '\\') {
		return false
	}
	for index := 0; index < len(raw); index++ {
		ch := raw[index]
		if !isReturnURLByte(ch) {
			return false
		}
		if ch == '%' {
			if index+2 >= len(raw) || !isHexDigit(raw[index+1]) || !isHexDigit(raw[index+2]) {
				return false
			}
			index += 2
		}
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" || parsed.User != nil || parsed.Fragment != "" {
		return false
	}
	rawPath, _, _ := strings.Cut(raw, "?")
	decoded, err := url.PathUnescape(rawPath)
	if err != nil {
		return false
	}
	cleaned := strings.ToLower(path.Clean(decoded))
	return cleaned != "/api" && !strings.HasPrefix(cleaned, "/api/")
}

func (server *Server) redirectWebStartRefusal(writer http.ResponseWriter, request *http.Request, reasonName, action string) {
	logRefusal(reasonName)
	query := url.Values{"reason": {reasonName}, "action": {action}}
	http.Redirect(writer, request, server.deps.PublicAddress+"/?"+query.Encode(), http.StatusFound)
}

func (server *Server) redirectWebFragment(writer http.ResponseWriter, request *http.Request, returnPath, appState string, values url.Values) {
	values.Set("state", appState)
	http.Redirect(writer, request, server.deps.PublicAddress+returnPath+"#"+values.Encode(), http.StatusFound)
}

func (server *Server) redirectWebFragmentRefusal(writer http.ResponseWriter, request *http.Request, returnPath, appState, operation string, err error) {
	name := reasonFor(operation, err)
	if name != "failed" {
		logRefusal(name)
	}
	logPeopleFailure(operation, err)
	server.redirectWebFragment(writer, request, returnPath, appState, url.Values{"reason": {name}, "action": {server.reasons[name].Action}})
}

func (server *Server) webSignIn(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	writer.Header().Set("Referrer-Policy", "no-referrer")
	if action, ok := server.checkNavigationOrigin(request); !ok {
		server.redirectWebStartRefusal(writer, request, "wrong-origin", action)
		return
	}
	challenges := queryValues(request, "challenge")
	states := queryValues(request, "state")
	returns := queryValues(request, "return")
	if len(challenges) != 1 || len(states) != 1 || len(returns) > 1 {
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
	authorize, sealed, err := server.deps.People.BeginWeb(request.Context(), challenge, state, returnPath)
	if err != nil {
		server.redirectWebFragmentRefusal(writer, request, returnPath, state, "webSignIn", err)
		return
	}
	// Fail-safe so the server never sends a cookie a browser would drop silently.
	if len(server.webPendingCookieName())+1+len(sealed) > maxWebPendingCookieBytes {
		server.redirectWebStartRefusal(writer, request, "invalid-request", "update-app")
		return
	}
	server.setWebPendingCookie(writer, sealed)
	http.Redirect(writer, request, authorize, http.StatusFound)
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
		LogFailure("finishWebSignIn", "a request timed out")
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
		LogFailure("finishWebSignIn", "the sign-in request bound was reached")
	}
	if err != nil {
		server.refuseError(writer, "finishWebSignIn", err)
		return
	}
	server.setWebSessionCookie(writer, sessionCookie)
	server.expireWebPendingCookie(writer)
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
