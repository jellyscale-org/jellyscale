package contract

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"jellyscale/internal/db"
	"jellyscale/internal/people"
)

const (
	pendingCookie     = "jellyscale_sign_in"
	pendingCookiePath = "/api/v1/sign-in"
	signInEndedLine   = "This sign-in has ended. Go back to Octave and start again."
	bodyLimit         = 4 << 10
)

var (
	// A challenge and a code are 32 bytes as unpadded base64url.
	tokenShape = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	// A verifier is RFC 7636's.
	verifierShape = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)
)

func init() {
	registerIn("people.json", "signIn", (*Server).signIn)
	registerIn("people.json", "signInReturn", (*Server).signInReturn)
	registerIn("people.json", "createDevice", (*Server).createDevice)
	registerIn("people.json", "me", (*Server).me)
	registerIn("people.json", "signOut", (*Server).signOut)
}

type viewerKey struct{}

// viewerOf is who the router found the request's credential to name.
func viewerOf(request *http.Request) people.Viewer {
	viewer, _ := request.Context().Value(viewerKey{}).(people.Viewer)
	return viewer
}

// signedIn reads the credential from the Authorization header, and nowhere
// else, and gives the request its viewer. It answers a request it refuses.
func (server *Server) signedIn(writer http.ResponseWriter, request *http.Request, operation string) (*http.Request, bool) {
	scheme, credential, _ := strings.Cut(request.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "Bearer") || credential == "" {
		server.refuse(writer, string(people.NotSignedIn), "")
		return nil, false
	}
	viewer, err := server.deps.People.ViewerOf(request.Context(), credential)
	if err != nil {
		server.refuseError(writer, operation, err)
		return nil, false
	}
	return request.WithContext(context.WithValue(request.Context(), viewerKey{}, viewer)), true
}

// reasonFor names an error from a domain. A failure that is not a refusal is
// logged with its cause.
func reasonFor(operation string, err error) string {
	var refused people.Refusal
	if errors.As(err, &refused) {
		return string(refused)
	}
	// A canceled request has nobody left to answer, and is no failure.
	if db.IsAway(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return "unavailable"
	}
	LogFailure(operation, db.Cause(err, Location()))
	return "failed"
}

func (server *Server) refuseError(writer http.ResponseWriter, operation string, err error) {
	name := reasonFor(operation, err)
	if name == "failed" {
		// Logged as a failure above, and not counted again as a refusal.
		writeRefusal(writer, http.StatusInternalServerError, "failed", "retry")
		return
	}
	server.refuse(writer, name, "")
}

// redirectRefusal sends the browser back to the app with the reason and the
// next action.
func (server *Server) redirectRefusal(writer http.ResponseWriter, request *http.Request, returnAddress, operation string, err error) {
	name := reasonFor(operation, err)
	if name != "failed" {
		logRefusal(name)
	}
	// A refusal for the provider or the connection to it also says why, for the
	// operator: an outage, a wrong issuer and a forged token look alike to the app.
	var failure people.Failure
	if errors.As(err, &failure) && (failure.Refusal == people.ProviderUnavailable || failure.Refusal == people.ProviderRefused) {
		LogFailure(operation, failure.Cause)
	}
	query := url.Values{"reason": {name}, "action": {server.reasons[name].Action}}
	http.Redirect(writer, request, returnAddress+"?"+query.Encode(), http.StatusFound)
}

// queryValue reads a parameter whose name may be in any capitals.
func queryValue(request *http.Request, name string) string {
	for key, values := range request.URL.Query() {
		if strings.EqualFold(key, name) && len(values) > 0 {
			return values[0]
		}
	}
	return ""
}

func (server *Server) signIn(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	writer.Header().Set("Cache-Control", "no-store")
	app, challenge := queryValue(request, "app"), queryValue(request, "challenge")
	returnAddress, known := server.returnAddresses[app]
	if !known || !tokenShape.MatchString(challenge) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	// The cookie must be set on the host the provider returns to. Once only, so
	// that a proxy that rewrites Host can't loop the browser.
	public, _ := url.Parse(server.deps.PublicAddress) // Checked with the configuration.
	if !strings.EqualFold(request.Host, public.Host) && queryValue(request, "redirected") != "1" {
		query := url.Values{"app": {app}, "challenge": {challenge}, "redirected": {"1"}}
		http.Redirect(writer, request, server.deps.PublicAddress+request.URL.EscapedPath()+"?"+query.Encode(), http.StatusFound)
		return
	}
	authorize, sealed, err := server.deps.People.Begin(app, challenge)
	if err != nil {
		server.redirectRefusal(writer, request, returnAddress, "signIn", err)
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

// pendingOf reads the browser's pending sign-in, if it has one that opens.
func (server *Server) pendingOf(request *http.Request) (people.Pending, string, bool) {
	cookie, err := request.Cookie(pendingCookie)
	if err != nil {
		return people.Pending{}, "", false
	}
	pending, err := server.deps.People.OpenPending(cookie.Value)
	if err != nil {
		return people.Pending{}, "", false
	}
	returnAddress, known := server.returnAddresses[pending.App]
	return pending, returnAddress, known
}

func (server *Server) signInReturn(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("Referrer-Policy", "no-referrer")
	pending, returnAddress, found := server.pendingOf(request)
	if !found {
		// Nothing says which app this was, so there is nowhere to send it.
		logRefusal(string(people.SignInEnded))
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
		writer.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(writer, signInEndedLine+"\n")
		return
	}
	http.SetCookie(writer, &http.Cookie{Name: pendingCookie, Path: pendingCookiePath, MaxAge: -1, HttpOnly: true})
	code, err := server.deps.People.Finish(request.Context(), pending, request.URL.Query())
	if err != nil {
		server.redirectRefusal(writer, request, returnAddress, "signInReturn", err)
		return
	}
	http.Redirect(writer, request, returnAddress+"?"+url.Values{"code": {code}}.Encode(), http.StatusFound)
}

func (server *Server) createDevice(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	writer.Header().Set("Cache-Control", "no-store")
	var body struct {
		Code     string `json:"code"`
		Verifier string `json:"verifier"`
	}
	err := json.NewDecoder(http.MaxBytesReader(writer, request.Body, bodyLimit)).Decode(&body)
	if err != nil || !tokenShape.MatchString(body.Code) || !verifierShape.MatchString(body.Verifier) {
		server.refuse(writer, "invalid-request", "")
		return
	}
	credential, err := server.deps.People.CreateDevice(request.Context(), body.Code, body.Verifier)
	if err != nil {
		server.refuseError(writer, "createDevice", err)
		return
	}
	writeJSON(writer, http.StatusCreated, map[string]any{"credential": credential})
}

func (server *Server) me(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	writeJSON(writer, http.StatusOK, map[string]any{"isOperator": viewerOf(request).IsOperator})
}

func (server *Server) signOut(writer http.ResponseWriter, request *http.Request, _ map[string]string) {
	if err := server.deps.People.SignOut(request.Context(), viewerOf(request)); err != nil {
		server.refuseError(writer, "signOut", err)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}
