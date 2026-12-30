package contract

import (
	"errors"
	"math"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
)

// OperatorDiscoveryPrefix is the internal operator-only namespace on api for
// remote watcher hints, catch-up requests, and heartbeats. It is intentionally
// excluded from the published viewer client contract.
const OperatorDiscoveryPrefix = "/api/operator/v1/discovery/"

// ServeHTTP routes only paths and methods the joined contract declares. A
// caller the contract does not name is never served without a sign-in.
func (server *Server) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	markConnPhase(request.Context(), phaseUnverified)
	if request.URL.Path == "/readyz" && request.Method == http.MethodGet {
		writer.Header().Set("Cache-Control", "no-store")
		if server.IsReady() {
			writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = writer.Write([]byte("ok\n"))
			return
		}
		server.refuse(writer, "unavailable", "")
		return
	}
	if strings.HasPrefix(request.URL.Path, OperatorDiscoveryPrefix) {
		writer.Header().Set("Cache-Control", "no-store")
		if !server.ready.Load() {
			server.refuse(writer, "unavailable", "")
			return
		}
		if server.deps != nil && server.deps.OperatorDiscovery != nil {
			server.guard("operatorDiscovery", writer, func(answer http.ResponseWriter) {
				server.deps.OperatorDiscovery.ServeHTTP(answer, request)
			})
			return
		}
		server.refuse(writer, "not-offered", "")
		return
	}
	cleaned := path.Clean(request.URL.Path)
	matched, params, ok := server.matchRoute(request.Method, cleaned)
	if ok && uncachedOperation(matched.operation) {
		writer.Header().Set("Cache-Control", "no-store")
		writer.Header().Set("Vary", "Authorization, Cookie, Jellyscale-Page-Key")
	}
	if !server.ready.Load() {
		server.refuse(writer, "unavailable", "")
		return
	}
	if cleaned != request.URL.Path {
		// Escaped, so that no character of the path reads to a browser as the
		// start of another host: it takes a backslash for a slash.
		target := url.URL{Path: cleaned, RawQuery: request.URL.RawQuery}
		http.Redirect(writer, request, target.String(), http.StatusTemporaryRedirect)
		return
	}
	if ok {
		server.guard(matched.operation.OperationID, writer, func(answer http.ResponseWriter) {
			server.serve(matched.operation, answer, request, params)
		})
		return
	}

	if request.URL.Path == "/api" || strings.HasPrefix(request.URL.Path, "/api/") {
		server.refuse(writer, "not-offered", "")
		return
	}
	server.refuse(writer, "unknown-address", "")
}

func (server *Server) matchRoute(method, cleanedPath string) (route, map[string]string, bool) {
	for _, item := range server.routes {
		if !strings.EqualFold(item.method, method) {
			continue
		}
		if params, ok := matchPath(item.path, cleanedPath); ok {
			return item, params, true
		}
	}
	return route{}, nil, false
}

// uncachedOperation names operations whose answers and refusals must never be
// stored by any cache or shared across credentials.
func uncachedOperation(op operation) bool {
	if op.WhoMayCall == "signed-in-device" || op.WhoMayCall == "signed-in-operator" {
		return true
	}
	switch op.OperationID {
	case "webSignIn", "signInReturn", "finishWebSignIn", "startTvSignIn", "finishTvSignIn":
		return true
	}
	return false
}

// serve runs a declared operation for a version that is served and a caller
// the contract names.
func (server *Server) serve(operation operation, writer http.ResponseWriter, request *http.Request, params map[string]string) {
	if operation.ServedBy != server.role {
		server.refuse(writer, "not-offered", "")
		return
	}
	if named, versioned := params["version"]; versioned && !server.servedVersion(writer, named) {
		return
	}
	switch operation.WhoMayCall {
	case "anyone-with-address", "playback-link":
	case "signed-in-device":
		signed, ok := server.signedIn(writer, request, operation.OperationID)
		if !ok {
			return
		}
		if viewerOf(signed).PinRequired && !allowedWhilePinRequired(operation.OperationID) {
			server.refuse(writer, "pin-required", "")
			return
		}
		server.recordUserActivity(operation.OperationID, signed)
		request = signed
	case "signed-in-operator":
		signed, ok := server.signedIn(writer, request, operation.OperationID)
		if !ok {
			return
		}
		viewer := viewerOf(signed)
		if viewer.Limited {
			server.refuse(writer, "limited-profile", "")
			return
		}
		if viewer.PinRequired {
			server.refuse(writer, "pin-required", "")
			return
		}
		if !viewer.IsOperator {
			server.refuse(writer, "operator-required", "")
			return
		}
		server.recordUserActivity(operation.OperationID, signed)
		request = signed
	default:
		server.refuse(writer, "not-offered", "")
		return
	}
	handlers[operation.OperationID](server, writer, request, params)
}

// servedVersion refuses a version that isn't served.
func (server *Server) servedVersion(writer http.ResponseWriter, named string) bool {
	number, ok := parseVersion(named)
	if ok && number == 1 {
		return true
	}
	action := "update-app"
	if number > 1 {
		action = "ask-operator"
	}
	server.refuse(writer, "version-not-served", action)
	return false
}

// matchPath matches path words without regard to capitals and names each
// parameter in braces. Identifiers keep their own capitals.
func matchPath(pattern, pathValue string) (map[string]string, bool) {
	want := strings.Split(strings.Trim(pattern, "/"), "/")
	got := strings.Split(strings.Trim(pathValue, "/"), "/")
	if len(want) != len(got) {
		return nil, false
	}
	params := map[string]string{}
	for index, word := range want {
		// A parameter may be followed by a fixed ending, as {segment}.mp4 is.
		name, ending, isParam := strings.Cut(strings.TrimPrefix(word, "{"), "}")
		if strings.HasPrefix(word, "{") && isParam {
			value, ends := cutSuffixFold(got[index], ending)
			if !ends || value == "" {
				return nil, false
			}
			params[name] = value
			continue
		}
		if !strings.EqualFold(word, got[index]) {
			return nil, false
		}
	}
	return params, true
}

// cutSuffixFold is strings.CutSuffix without regard to capitals.
func cutSuffixFold(value, suffix string) (string, bool) {
	if len(value) < len(suffix) || !strings.EqualFold(value[len(value)-len(suffix):], suffix) {
		return value, false
	}
	return value[:len(value)-len(suffix)], true
}

// parseVersion reads the version named in a path. A number too large for this
// build is treated as newer than anything served: the operator must upgrade.
func parseVersion(value string) (int, bool) {
	value = strings.ToLower(value)
	if !strings.HasPrefix(value, "v") {
		return 0, false
	}
	digits := value[1:]
	if digits == "" {
		return 0, false
	}
	for _, digit := range digits {
		if digit < '0' || digit > '9' {
			return 0, false
		}
	}
	number, err := strconv.Atoi(digits)
	if errors.Is(err, strconv.ErrRange) {
		return math.MaxInt, true
	}
	if err != nil {
		return 0, false
	}
	return number, true
}
