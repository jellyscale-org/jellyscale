// Package contract serves the published contract over HTTP. The document is
// joined from the fragments at start; the router and the refusal writer take
// the paths, methods, callers and refusals from that same document.
package contract

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
)

const release = "1.0.0"

// handler answers one operation. Domain handlers live in <domain>.go.
type handler func(*Server, http.ResponseWriter, *http.Request, map[string]string)

var handlers = map[string]handler{}

func register(name string, answer handler) {
	handlers[name] = answer
}

// Server answers the contract's operations and refuses everything else.
type Server struct {
	document   []byte
	identity   []byte
	routes     []route
	reasons    map[string]reason
	operations []string
	ready      atomic.Bool
}

// New joins the fragments and checks that every operation has one handler and
// every handler one operation. It refuses an unknown caller on the way.
func New() (*Server, error) {
	joined, err := join()
	if err != nil {
		return nil, err
	}
	identity, err := json.Marshal(map[string]any{
		"service": "jellyscale",
		"release": release,
		"versions": []map[string]any{{
			"version":    version,
			"operations": joined.operations,
		}},
	})
	if err != nil {
		return nil, err
	}
	return &Server{
		document:   joined.document,
		identity:   identity,
		routes:     joined.routes,
		reasons:    joined.reasons,
		operations: joined.operations,
	}, nil
}

// Ready lets the server answer operations. Before it, every request is refused
// as starting up.
func (s *Server) Ready() {
	s.ready.Store(true)
}

// Versions is the list the ready line names.
func (s *Server) Versions() string {
	return version
}
