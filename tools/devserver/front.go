package main

import (
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
)

// serveFront answers at the server's one address, as an operator's ingress does:
// /api/stream/ goes to the stream role and every other path to the api role.
func serveFront(listener net.Listener, apiAddress, streamAddress string) *http.Server {
	api, stream := forwardTo(apiAddress), forwardTo(streamAddress)
	front := &http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasPrefix(request.URL.Path, "/api/stream/") {
			stream.ServeHTTP(writer, request)
			return
		}
		api.ServeHTTP(writer, request)
	})}
	go func() { _ = front.Serve(listener) }() // It returns only when closed, at exit.
	return front
}

func forwardTo(address string) *httputil.ReverseProxy {
	target := &url.URL{Scheme: "http", Host: address}
	return &httputil.ReverseProxy{Rewrite: func(request *httputil.ProxyRequest) {
		request.SetURL(target)
		request.Out.Host = request.In.Host // The server checks which name it was reached by.
	}}
}
