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
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
	"jellyscale/internal/pictures"
	"jellyscale/internal/store"
)

func init() {
	registerIn("finding.json", "getPicture", (*Server).getPicture)
}

// posterKind, wideKind, stillKind and chapterKind are the kinds of picture
// getPicture sends.
const (
	posterKind  = "poster"
	wideKind    = "wide"
	stillKind   = "still"
	chapterKind = "chapter"
)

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
	// pictureHead is as many bytes as tell a picture's format.
	pictureHead = 16
)

var errPosterBusy = errors.New("no poster slot came free in time")

var posterTypes = map[string]string{".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".webp": "image/webp"}

// PosterLimits are the bounds one stream replica sends posters within.
type PosterLimits struct {
	wait       time.Duration
	lookups    chan struct{}
	sends      chan struct{}
	reads      chan struct{}
	transforms chan struct{}
	memory     *pictures.Budget
	cache      *thumbnailCache
	flights    *thumbnailFlights
}

// NewPosterLimits bounds the sends at once and how long a request waits for a
// send or a read slot. Zero values use PosterSends and PosterWait.
func NewPosterLimits(sends int, wait time.Duration) *PosterLimits {
	if sends <= 0 {
		sends = PosterSends
	}
	if wait <= 0 {
		wait = PosterWait
	}
	return &PosterLimits{
		wait:       wait,
		lookups:    make(chan struct{}, posterLookups),
		sends:      make(chan struct{}, sends),
		reads:      make(chan struct{}, posterReads),
		transforms: make(chan struct{}, thumbnailWorkers),
		memory:     pictures.NewBudget(pictures.Memory),
		cache:      newThumbnailCache(thumbnailCacheBytes, pictures.MaxOutput),
		flights:    newThumbnailFlights(),
	}
}

// getPicture sends a title's picture of the kind named.
// It reads no sign-in.
func (server *Server) getPicture(writer http.ResponseWriter, request *http.Request, params map[string]string) {
	var lookup pictureLookup
	switch params["kind"] {
	case posterKind:
		lookup = finding.Poster
	case wideKind:
		lookup = finding.Wide
	case stillKind:
		lookup = finding.Still
	case chapterKind:
		// A title has many, so the address says which.
		lookup = func(ctx context.Context, pool *pgxpool.Pool, titleID string) (collection.PictureFile, error) {
			return finding.ChapterPicture(ctx, pool, server.deps.Made, titleID, params["pictureVersion"])
		}
	default:
		// Refused before a lookup slot is taken, so it costs the database nothing.
		server.refuse(writer, "picture-not-found", "")
		return
	}
	thumb, ok := parseThumbnailQuery(request.URL.RawQuery, strings.Join(request.Header.Values("Accept"), ", "))
	if !ok {
		server.refuse(writer, "invalid-request", "")
		return
	}
	if thumb.requested {
		server.sendThumbnail(writer, request, "getPicture", params, lookup, thumb)
		return
	}
	server.sendPicture(writer, request, "getPicture", params, lookup)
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
	if poster.Digest() != params["pictureVersion"] {
		server.refuse(writer, "picture-not-found", "")
		return
	}
	source := server.keptPicture(ctx, poster)
	files := server.deps.Stores[source.Location]
	if files == nil {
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
	picture, body, object, err := limits.open(ctx, files, source)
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
	// Only a picture's type is taken from the bytes: a file that is none must not
	// be declared as the HTML or script it may hold.
	head, _ := picture.Peek(pictureHead)
	contentType, ok := thumbnailContentTypes[pictures.Format(head)]
	if !ok {
		contentType = posterTypes[strings.ToLower(path.Ext(poster.Key))]
	}
	header.Set("Content-Type", contentType)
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

// keptPicture is the picture's copy in the made location once there is one, so
// that it is there while the film storage is slow or away, else the picture.
func (server *Server) keptPicture(ctx context.Context, poster collection.PictureFile) collection.PictureFile {
	made := server.deps.Stores[server.deps.Made]
	if poster.Immutable || made == nil {
		return poster
	}
	if _, err := made.Stat(ctx, poster.CopyKey()); err != nil {
		return poster
	}
	// The copy is named by the picture's version, so it never changes.
	return collection.PictureFile{Location: server.deps.Made, Key: poster.CopyKey(), Version: poster.Version, Immutable: true}
}

// lookUpPicture looks a picture up in one of the replica's poster lookup slots.
func (server *Server) lookUpPicture(ctx context.Context, titleID string, lookup pictureLookup) (collection.PictureFile, error) {
	limits := server.deps.Posters
	release, err := limits.take(ctx, limits.lookups)
	if err != nil {
		return collection.PictureFile{}, err
	}
	defer release()
	return lookup(ctx, server.deps.DB, titleID)
}

// open opens the poster in a read slot, and gives the slot back once the store
// has answered with its first bytes.
func (limits *PosterLimits) open(ctx context.Context, files store.Store, poster collection.PictureFile) (*bufio.Reader, io.Closer, store.Object, error) {
	release, err := limits.take(ctx, limits.reads)
	if err != nil {
		return nil, nil, store.Object{}, err
	}
	defer release()
	version := poster.Version
	if poster.Immutable {
		// Cached stills and provider pictures are content-addressed and immutable,
		// so a restored copy's changed mtime must not turn a valid one into
		// picture-not-found.
		version = ""
	}
	body, object, err := files.Open(ctx, poster.Key, 0, version)
	if err != nil {
		return nil, nil, store.Object{}, err
	}
	picture := bufio.NewReaderSize(body, posterBuffer)
	if _, err := picture.Peek(pictureHead); err != nil && !errors.Is(err, io.EOF) {
		_ = body.Close()
		return nil, nil, store.Object{}, err
	}
	return picture, body, object, nil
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
