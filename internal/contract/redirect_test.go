package contract

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// An unclean path may be redirected to its clean form, but the redirect stays on this
// server. A browser reads a backslash as a slash and drops a tab or a line break, so
// "/\evil.example" and "/<TAB>/evil.example" each name another host.
func TestAnUncleanPathNeverRedirectsOffThisServer(t *testing.T) {
	server := readyServer(t)
	for _, target := range []string{"/%5Cevil.example//", "/%5C%5Cevil.example//", "/%09/evil.example//"} {
		t.Run(target, func(t *testing.T) {
			recorder := httptest.NewRecorder()
			server.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, target, nil))
			if recorder.Code < 300 || recorder.Code > 399 {
				return
			}
			location := recorder.Header().Get("Location")
			if leavesServer(location) {
				t.Errorf("GET %s is redirected to %q, which a browser reads as another host", target, location)
			}
		})
	}
}

// leavesServer says whether a browser would take location to another host. A browser drops
// tabs and line breaks, reads a backslash as a slash, and skips the extra slashes after the
// two that open a host, so "/\\evil.example" names evil.example, as "///evil.example" does.
func leavesServer(location string) bool {
	read := strings.NewReplacer("\\", "/", "\t", "", "\r", "", "\n", "").Replace(location)
	parsed, err := url.Parse(read)
	return err != nil || strings.HasPrefix(read, "//") || parsed.Scheme != "" || parsed.Host != ""
}
