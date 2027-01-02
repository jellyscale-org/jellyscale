// Package contract serves the published contract over HTTP. The document is
// joined from the fragments at start; the router and the refusal writer take
// the paths, methods, callers and refusals from that same document.
package contract

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/people"
	"jellyscale/internal/playback"
	"jellyscale/internal/spec"
	"jellyscale/internal/store"
)

const release = "1.0.0"

// handler answers one operation. Domain handlers live in <domain>.go.
type handler func(*Server, http.ResponseWriter, *http.Request, map[string]string)

var handlers = map[string]handler{}

// fragmentOf names the fragment that declares each domain's operation.
var fragmentOf = map[string]string{}

func register(name string, answer handler) {
	handlers[name] = answer
}

// registerIn is register for a domain's operation, declared in its fragment.
func registerIn(fragment, name string, answer handler) {
	register(name, answer)
	fragmentOf[name] = fragment
}

// Dependencies are the services handlers need. A lane adds a handler without
// changing New's signature: it adds a field here and reads it from Server.
type Dependencies struct {
	DB            *pgxpool.Pool
	People        *people.Service
	PublicAddress string // Where apps and browsers reach the server.
	// Role is the role this server is: "stream" serves only the operations
	// declared x-served-by stream, and "" (api) every other.
	Role     string
	Playback *playback.Service
	// Stores are the locations films are kept in, by name, for stream.
	Stores map[string]store.Store
	// Made names the one of Stores that holds what the server makes, for stream.
	Made string
	// ChapterLocations names the films locations whose films are to have chapter
	// pictures, for api: a chapter of one with none yet may still get it.
	ChapterLocations []string
	// SendProgress is how long a send may go without the client taking a byte.
	SendProgress time.Duration
	// MaxPicture is the server's largest picture, which identity names; zero
	// for none.
	MaxPicture spec.Box
	// Posters bound the posters stream sends.
	Posters *PosterLimits
	// Match reads a title's stored match state, fetches ordered provider
	// suggestions, and serves signed suggestion posters for api.
	Match *collection.MatchService
	// OperatorDiscovery serves the opt-in remote watcher hint namespace
	// outside the viewer client contract on api.
	OperatorDiscovery http.Handler
	// LinkLookupWait is how long a link not yet accepted by this replica waits
	// for a lookup slot before answering too-busy (default 10s).
	LinkLookupWait time.Duration
	// CountWindow is how long counted failure and refusal log lines aggregate
	// before flushing (default one minute).
	CountWindow time.Duration
	// Log is where counted lines are written (default slog.Default()).
	Log *slog.Logger
}

// Server answers the contract's operations and refuses everything else.
type Server struct {
	document   []byte
	identity   []byte
	routes     []route
	reasons    map[string]reason
	operations []string
	ready      atomic.Bool
	draining   atomic.Bool
	deps       *Dependencies
	role       string // Dependencies.Role, fixed at New.
	// returnAddresses is where a sign-in returns to, for each app value.
	returnAddresses map[string]string
	// links is what a stream replica keeps about playback links.
	links   *playbackLinks
	counter *eventCounter
}

// New joins the fragments and checks that every operation has one handler and
// every handler one operation. It refuses an unknown caller on the way. The
// caller may fill dependencies in while start-up checks run: no handler reads
// them until Ready.
func New(deps *Dependencies) (*Server, error) {
	joined, err := join(fragments)
	if err != nil {
		return nil, err
	}
	for name, fragment := range fragmentOf {
		if _, err := fs.Stat(fragments, version+"/"+fragment); err != nil {
			return nil, fmt.Errorf("handler %s has no operation", name)
		}
	}
	served := map[string]any{
		"version":    version,
		"operations": joined.operations,
		"minimums":   map[string]map[string]int64{"startPlayback": {"maxBitrate": playback.MaxBitrateFloor}},
	}
	if box := deps.MaxPicture; box != (spec.Box{}) {
		served["maximums"] = map[string]any{"startPlayback": map[string]any{
			"maxPicture": map[string]int{"width": box.Width, "height": box.Height}}}
	}
	identity, err := json.Marshal(map[string]any{
		"service":  "jellyscale",
		"release":  release,
		"versions": []map[string]any{served},
	})
	if err != nil {
		return nil, err
	}
	returnAddresses := map[string]string{}
	for _, item := range joined.routes {
		maps.Copy(returnAddresses, item.operation.ReturnAddress)
	}
	return &Server{
		document:        joined.document,
		identity:        identity,
		routes:          joined.routes,
		reasons:         joined.reasons,
		operations:      joined.operations,
		deps:            deps,
		role:            deps.Role,
		returnAddresses: returnAddresses,
		links:           newPlaybackLinks(deps.LinkLookupWait),
		counter:         newEventCounter(deps.CountWindow, deps.Log),
	}, nil
}

func (server *Server) events() *eventCounter {
	if server != nil && server.counter != nil {
		return server.counter
	}
	return defaultCounter
}

func (server *Server) logFailure(operation, cause string) {
	server.events().logFailure(operation, cause)
}

func (server *Server) logRefusal(reason string) {
	server.events().logRefusal(reason)
}

// Ready lets the server answer operations. Before it, every request is refused
// as starting up.
func (server *Server) Ready() {
	server.ready.Store(true)
}

// NotReady flips readiness probes (/readyz) to 503 unavailable while keeping
// in-flight and late-arriving requests draining cleanly until shutdown closes
// the listener.
func (server *Server) NotReady() {
	server.draining.Store(true)
}

// IsReady reports whether the server has finished startup and is not draining.
func (server *Server) IsReady() bool {
	return server.ready.Load() && !server.draining.Load()
}

// Versions is the list the ready line names.
func (server *Server) Versions() string {
	return version
}
