package contract

import (
	"net/http"
	"strconv"
	"strings"
)

// ServeHTTP routes only paths and methods the joined contract declares. A
// caller the contract does not name is never served without a sign-in.
func (s *Server) ServeHTTP(w http.ResponseWriter, request *http.Request) {
	defer recoverRefusal(w)
	if !s.ready.Load() {
		s.refuse(w, "unavailable", "")
		return
	}

	path := strings.ToLower(request.URL.Path)
	for _, item := range s.routes {
		if !strings.EqualFold(item.method, request.Method) {
			continue
		}
		params, ok := matchPath(item.path, path)
		if !ok {
			continue
		}
		if item.operation.WhoMayCall != "anyone-with-address" {
			s.refuse(w, "not-offered", "")
			return
		}
		handlers[item.operation.OperationID](s, w, request, params)
		return
	}

	if strings.HasPrefix(path, "/api") {
		s.refuse(w, "not-offered", "")
		return
	}
	s.refuse(w, "unknown-address", "")
}

// matchPath matches path words without regard to capitals and names each
// parameter in braces. Identifiers keep their own capitals.
func matchPath(pattern, path string) (map[string]string, bool) {
	want := strings.Split(strings.Trim(pattern, "/"), "/")
	got := strings.Split(strings.Trim(path, "/"), "/")
	if len(want) != len(got) {
		return nil, false
	}
	params := map[string]string{}
	for index, word := range want {
		if strings.HasPrefix(word, "{") && strings.HasSuffix(word, "}") {
			params[word[1:len(word)-1]] = got[index]
			continue
		}
		if !strings.EqualFold(word, got[index]) {
			return nil, false
		}
	}
	return params, true
}

func parseVersion(value string) (int, bool) {
	value = strings.ToLower(value)
	if !strings.HasPrefix(value, "v") {
		return 0, false
	}
	number, err := strconv.Atoi(value[1:])
	if err != nil {
		return 0, false
	}
	return number, true
}
