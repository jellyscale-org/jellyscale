package pocketid

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"sync/atomic"
)

// SpoilNextTokenAnswer lets the provider answer the next token request, and so
// rotate the token it was given, then spoils that answer on its way back.
func (proxy *Proxy) SpoilNextTokenAnswer(spoil func(*http.Response) error) {
	spoiling := *proxy.target.Load()
	var spent atomic.Bool
	spoiling.ModifyResponse = func(response *http.Response) error {
		if err := proxy.keepRefreshToken(response); err != nil {
			return err
		}
		if response.Request.URL.Path != tokenPath || !spent.CompareAndSwap(false, true) {
			return nil
		}
		return spoil(response)
	}
	proxy.target.Store(&spoiling)
}

// CutShort sends half of the answer's body under its full length, as a
// connection that breaks midway does.
func CutShort(response *http.Response) error {
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return err
	}
	response.Header.Set("Content-Length", strconv.Itoa(len(body)))
	response.Body = io.NopCloser(bytes.NewReader(body[:len(body)/2]))
	return nil
}

// GatewayError answers with a gateway's own status and page in place of the
// provider's answer, as a gateway that gave up waiting does.
func GatewayError(status int) func(*http.Response) error {
	return func(response *http.Response) error {
		response.StatusCode = status
		response.Header.Del("Content-Length")
		response.Header.Set("Content-Type", "text/html")
		response.ContentLength = -1
		response.Body = io.NopCloser(bytes.NewReader([]byte("gateway error")))
		return nil
	}
}
