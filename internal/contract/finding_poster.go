package contract

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
	"jellyscale/internal/store"
)

func init() {
	registerIn("finding.json", "getPoster", (*Server).getPoster)
	registerIn("finding.json", "getPicture", (*Server).getPicture)
}

// wideKind is the one kind of picture getPicture sends.
const wideKind = "wide"

// The bounds on the posters and wide pictures one stream replica sends, counted
// together. A read slot is held only
// until the store has answered; a send for as long as its client reads.
const (
	// posterLookups is how many posters a replica looks up in the database at
	// once, so that anyone asking for posters leaves the replica's other
	// connections to the films being played: of its 16, link lookups take at
	// most 8 and poster lookups 4.
	posterLookups = 4
	posterReads   = 32
	PosterSends   = 256
	PosterWait    = 10 * time.Second
	// posterBuffer is what one send holds of a picture between store and client.
	posterBuffer = 32 << 10
)

var errPosterBusy = errors.New("no poster slot came free in time")

var posterTypes = map[string]string{".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".webp": "image/webp"}

// PosterLimits are the bounds one stream replica sends posters within.
type PosterLimits struct {
	wait    time.Duration
	lookups chan struct{}
	sends   chan struct{}
	reads   chan struct{}
	gate    *posterGate
}

// NewPosterLimits bounds the sends at once and how long a request waits for a
// send or a read slot. A check may set gateAt above 0: every store read then
// waits until that many poster requests have reached the read slots.
func NewPosterLimits(sends int, wait time.Duration, gateAt int) *PosterLimits {
	limits := &PosterLimits{wait: wait, lookups: make(chan struct{}, posterLookups),
		sends: make(chan struct{}, sends), reads: make(chan struct{}, posterReads)}
	if gateAt > 0 {
		limits.gate = &posterGate{want: gateAt, open: make(chan struct{})}
	}
	return limits
}

// getPoster sends a title's poster as stored. It reads no sign-in.
func (server *Server) getPoster(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	server.sendPicture(writer, request, "getPoster", params, finding.Poster)
}

// getPicture sends a title's picture of the kind named, as getPoster sends its
// poster.
func (server *Server) getPicture(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	// Refused before a lookup slot is taken, so it costs the database nothing.
	if params["kind"] != wideKind {
		server.refuse(writer, "picture-not-found", "")
		return
	}
	server.sendPicture(writer, request, "getPicture", params, finding.Wide)
}

type pictureLookup func(context.Context, *pgxpool.Pool, string) (collection.PictureFile, error)

func (server *Server) sendPicture(writer http.ResponseWriter, request *http.Request, operation string,
	params map[string]string, lookup pictureLookup) {
	limits := server.deps.Posters
	ctx := request.Context()
	poster, err := server.lookUpPicture(ctx, params["titleId"], lookup)
	if errors.Is(err, errPosterBusy) {
		server.refuse(writer, "too-busy", "")
		return
	}
	if errors.Is(err, finding.ErrNoPicture) {
		server.refuse(writer, "picture-not-found", "")
		return
	}
	if err != nil && ctx.Err() != nil {
		return // The client left.
	}
	if err != nil {
		LogFailure(operation, "a picture could not be looked up")
		server.refuse(writer, "unavailable", "")
		return
	}
	files := server.deps.Stores[poster.Location]
	if poster.Digest() != params["pictureVersion"] || files == nil {
		server.refuse(writer, "picture-not-found", "")
		return
	}

	// A send is taken before a read slot, so that no picture is open while its
	// request waits, and a read slot's holder never waits for a send.
	release, err := limits.take(ctx, limits.sends)
	if err != nil {
		server.refuse(writer, "too-busy", "")
		return
	}
	defer release()
	picture, body, object, err := limits.open(ctx, files, poster)
	switch {
	case errors.Is(err, errPosterBusy):
		server.refuse(writer, "too-busy", "")
		return
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrChanged), errors.Is(err, store.ErrBadKey):
		server.refuse(writer, "picture-not-found", "")
		return
	case err != nil && ctx.Err() != nil:
		return // The client left.
	case err != nil:
		LogFailure(operation, "a picture's location did not answer")
		server.refuse(writer, "unavailable", "")
		return
	}
	defer body.Close()

	header := writer.Header()
	header.Set("Content-Type", posterTypes[strings.ToLower(path.Ext(poster.Key))])
	header.Set("Content-Length", strconv.FormatInt(object.Size, 10))
	header.Set("Cache-Control", "public, max-age=31536000, immutable")
	header.Set("X-Content-Type-Options", "nosniff")
	send := &mediaWriter{ResponseWriter: writer, server: server, progress: server.deps.SendProgress, cancel: func() {}}
	read := &watchedReader{reader: picture}
	_, _ = io.Copy(send, read)
	if read.err != nil && ctx.Err() == nil {
		LogFailure(operation, "a picture's location failed during a send")
	}
}

// lookUpPicture looks a picture up in one of the replica's poster lookup slots.
func (server *Server) lookUpPicture(ctx context.Context, titleID string, lookup pictureLookup) (collection.PictureFile, error) {
	limits := server.deps.Posters
	release, err := limits.take(ctx, limits.lookups)
	if err != nil {
		return collection.PictureFile{}, err
	}
	defer release()
	if server.deps.PosterLookupGate != nil {
		server.deps.PosterLookupGate()
	}
	return lookup(ctx, server.deps.DB, titleID)
}

// open opens the poster in a read slot, and gives the slot back once the store
// has answered with the first byte.
func (limits *PosterLimits) open(ctx context.Context, files store.Store, poster collection.PictureFile) (*bufio.Reader, io.Closer, store.Object, error) {
	release, err := limits.takeRead(ctx)
	if err != nil {
		return nil, nil, store.Object{}, err
	}
	defer release()
	limits.gate.hold(ctx)
	body, object, err := files.Open(ctx, poster.Key, 0, poster.Version)
	if err != nil {
		return nil, nil, store.Object{}, err
	}
	picture := bufio.NewReaderSize(body, posterBuffer)
	if _, err := picture.Peek(1); err != nil && !errors.Is(err, io.EOF) {
		_ = body.Close()
		return nil, nil, store.Object{}, err
	}
	return picture, body, object, nil
}

// takeRead takes a read slot as take does. The gate counts a request once it
// holds a slot or has found none free.
func (limits *PosterLimits) takeRead(ctx context.Context) (func(), error) {
	select {
	case limits.reads <- struct{}{}:
		limits.gate.arrive()
		return func() { <-limits.reads }, nil
	default:
	}
	limits.gate.arrive()
	return limits.take(ctx, limits.reads)
}

// take takes a slot, waiting up to the limits' wait for one. A free slot is
// always taken, however long the request waited before. It returns the slot's
// release.
func (limits *PosterLimits) take(ctx context.Context, slots chan struct{}) (func(), error) {
	release := func() { <-slots }
	select {
	case slots <- struct{}{}:
		return release, nil
	default:
	}
	timer := time.NewTimer(limits.wait)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return release, nil
	case <-timer.C:
		return nil, errPosterBusy
	case <-ctx.Done():
		return nil, errPosterBusy
	}
}

// watchedReader keeps the error that ended a read, other than its end.
type watchedReader struct {
	reader io.Reader
	err    error
}

func (watched *watchedReader) Read(data []byte) (int, error) {
	count, err := watched.reader.Read(data)
	if err != nil && !errors.Is(err, io.EOF) {
		watched.err = err
	}
	return count, err
}

// posterGate is a check's seam: it counts poster requests as they reach the
// read slots, and holds every store read until want have. Nil, it holds nothing.
type posterGate struct {
	want    int
	mu      sync.Mutex
	arrived int
	open    chan struct{}
}

func (gate *posterGate) arrive() {
	if gate == nil {
		return
	}
	gate.mu.Lock()
	defer gate.mu.Unlock()
	gate.arrived++
	if gate.arrived == gate.want {
		close(gate.open)
	}
}

func (gate *posterGate) hold(ctx context.Context) {
	if gate == nil {
		return
	}
	select {
	case <-gate.open:
	case <-ctx.Done():
	}
}
