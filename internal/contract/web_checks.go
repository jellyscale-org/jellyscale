package contract

import (
	"net/http"
	"net/url"
	"path"
	"strings"
)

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

func sameOrigin(raw, publicAddress string, originOnly bool) bool {
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if originOnly && (parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "") {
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
	if len(referers) == 1 && referers[0] != "" && !sameOrigin(referers[0], server.deps.PublicAddress, false) {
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
	if len(origins) > 1 || (len(origins) == 1 && !sameOrigin(origins[0], server.deps.PublicAddress, true)) {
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

// hasEncodedSlash reports whether a validated path contains %2f or %5c in any
// letter case, which browsers keep inside a segment while PathUnescape turns
// %2f into a segment separator.
func hasEncodedSlash(rawPath string) bool {
	for index := 0; index+2 < len(rawPath); index++ {
		if rawPath[index] != '%' {
			continue
		}
		code := strings.ToLower(rawPath[index+1 : index+3])
		if code == "2f" || code == "5c" {
			return true
		}
		index += 2
	}
	return false
}

// validReturnAddress enforces open-redirect safety, browser-consistent /api
// blocking and cookie size bounds for Octave Web's return path and query.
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
	// Browsers preserve empty segments from // and keep %2f/%5c inside a
	// segment, whereas path.Clean and PathUnescape do not.
	if strings.Contains(rawPath, "//") || hasEncodedSlash(rawPath) {
		return false
	}
	decoded, err := url.PathUnescape(rawPath)
	if err != nil {
		return false
	}
	cleaned := strings.ToLower(path.Clean(decoded))
	return cleaned != "/api" && !strings.HasPrefix(cleaned, "/api/")
}
