package contract

import (
	"bytes"
	"container/list"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kolesa-team/go-webp/v2/decoder"
	"github.com/kolesa-team/go-webp/v2/encoder"
	"github.com/kolesa-team/go-webp/v2/webp"
	"golang.org/x/image/draw"

	"jellyscale/internal/collection"
	"jellyscale/internal/finding"
	"jellyscale/internal/store"
)

const (
	// Discrete output width tiers matching client card, still, and backdrop slots.
	// Arbitrary widths are rejected to bound CPU and cache cardinality.
	maxThumbnailInputBytes = 10 << 20
	maxThumbnailDimension  = 8192
	maxThumbnailPixels     = 25_000_000
	thumbnailWorkers       = 4
	thumbnailTimeout       = 30 * time.Second
	thumbnailCacheBytes    = 64 << 20
	maxThumbnailCacheEntry = 4 << 20
	thumbnailWebPQuality   = 80
	thumbnailJPEGQuality   = 85
)

var (
	thumbnailWidths = map[int]bool{
		300:  true,
		600:  true,
		1920: true,
	}
	thumbnailContentTypes = map[string]string{
		"webp": "image/webp",
		"jpeg": "image/jpeg",
		"png":  "image/png",
	}
	extToFormat = map[string]string{
		".jpg":  "jpeg",
		".jpeg": "jpeg",
		".png":  "png",
		".webp": "webp",
	}
	errThumbnailTooLarge = errors.New("picture exceeds thumbnail bounds")
	errThumbnailInvalid  = errors.New("picture could not be decoded for thumbnail")
)

type thumbnailRequest struct {
	requested  bool
	width      int
	format     string
	negotiated bool
	accept     string
}

// parseThumbnailQuery validates the optional w and format query parameters on
// getPicture. When neither is given, requested is false and the caller receives
// the stored original unchanged.
func parseThumbnailQuery(rawQuery, accept string) (thumbnailRequest, bool) {
	values, err := parseDeclaredQuery(rawQuery, "w", "format")
	if err != nil {
		return thumbnailRequest{}, false
	}
	wValues, hasW := values["w"]
	fValues, hasF := values["format"]
	if !hasW && !hasF {
		return thumbnailRequest{}, true
	}
	if len(wValues) > 1 || len(fValues) > 1 {
		return thumbnailRequest{}, false
	}
	req := thumbnailRequest{requested: true, accept: accept}
	if hasW {
		raw := wValues[0]
		width, err := strconv.Atoi(raw)
		if err != nil || strconv.Itoa(width) != raw || !thumbnailWidths[width] {
			return thumbnailRequest{}, false
		}
		req.width = width
	}
	if hasF {
		format := fValues[0]
		if _, ok := thumbnailContentTypes[format]; !ok {
			return thumbnailRequest{}, false
		}
		req.format = format
	} else {
		req.negotiated = true
	}
	return req, true
}

func resolveThumbnailFormat(req thumbnailRequest, origFormat string) string {
	if req.format != "" {
		return req.format
	}
	if acceptsMediaType(req.accept, "image/webp") {
		return "webp"
	}
	if origFormat == "webp" && !acceptsWildcard(req.accept) && acceptsMediaType(req.accept, "image/jpeg") {
		return "jpeg"
	}
	return origFormat
}

// acceptsMediaType reports whether header explicitly permits mediaType with q > 0.
func acceptsMediaType(header, mediaType string) bool {
	if header == "" {
		return false
	}
	for _, part := range strings.Split(header, ",") {
		name, q, ok := parseMediaRange(part)
		if ok && strings.EqualFold(name, mediaType) {
			return q > 0
		}
	}
	return false
}

func acceptsWildcard(header string) bool {
	for _, part := range strings.Split(header, ",") {
		name, q, ok := parseMediaRange(part)
		if ok && q > 0 && (name == "*/*" || strings.EqualFold(name, "image/*")) {
			return true
		}
	}
	return false
}

func parseMediaRange(part string) (name string, q float64, ok bool) {
	part = strings.TrimSpace(part)
	if part == "" {
		return "", 0, false
	}
	name, rest, _ := strings.Cut(part, ";")
	name = strings.TrimSpace(name)
	if name == "" {
		return "", 0, false
	}
	q = 1.0
	for rest != "" {
		var param string
		param, rest, _ = strings.Cut(rest, ";")
		k, v, found := strings.Cut(param, "=")
		if !found || !strings.EqualFold(strings.TrimSpace(k), "q") {
			continue
		}
		parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil || math.IsNaN(parsed) || parsed < 0 || parsed > 1 {
			return "", 0, false
		}
		q = parsed
		break
	}
	return name, q, true
}

func (server *Server) sendThumbnail(writer http.ResponseWriter, request *http.Request, operation string,
	params map[string]string, lookup pictureLookup, req thumbnailRequest) {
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
		return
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
	origFormat, ok := extToFormat[strings.ToLower(path.Ext(poster.Key))]
	if !ok {
		LogFailure(operation, "a picture has an unsupported format for thumbnails")
		server.refuse(writer, "failed", "")
		return
	}
	targetFormat := resolveThumbnailFormat(req, origFormat)
	cacheKey := thumbnailCacheKey(poster, req.width, targetFormat)

	release, err := limits.take(ctx, limits.sends)
	if err != nil {
		server.refuse(writer, "too-busy", "")
		return
	}
	defer release()

	entry, hit := limits.cache.get(cacheKey)
	if hit && !poster.Immutable {
		valid, err := limits.statMatches(ctx, files, poster)
		if errors.Is(err, errPosterBusy) {
			server.refuse(writer, "too-busy", "")
			return
		}
		if err != nil && ctx.Err() != nil {
			return
		}
		if err != nil {
			LogFailure(operation, "a picture's location did not answer")
			server.refuse(writer, "unavailable", "")
			return
		}
		if !valid {
			limits.cache.delete(cacheKey)
			server.refuse(writer, "picture-not-found", "")
			return
		}
	}
	if !hit {
		entry, err = limits.makeThumbnail(ctx, files, poster, origFormat, req.width, targetFormat, cacheKey)
		switch {
		case errors.Is(err, errPosterBusy):
			server.refuse(writer, "too-busy", "")
			return
		case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrChanged), errors.Is(err, store.ErrBadKey):
			server.refuse(writer, "picture-not-found", "")
			return
		case errors.Is(err, errThumbnailTooLarge), errors.Is(err, errThumbnailInvalid):
			LogFailure(operation, err.Error())
			server.refuse(writer, "failed", "")
			return
		case err != nil && ctx.Err() != nil:
			return
		case err != nil:
			var storeErr thumbnailStoreError
			if errors.As(err, &storeErr) {
				LogFailure(operation, "a picture's location did not answer")
				server.refuse(writer, "unavailable", "")
			} else {
				LogFailure(operation, "a thumbnail could not be generated")
				server.refuse(writer, "failed", "")
			}
			return
		}
	}

	header := writer.Header()
	header.Set("Content-Type", entry.contentType)
	header.Set("Content-Length", strconv.Itoa(len(entry.data)))
	header.Set("Cache-Control", "public, max-age=31536000, immutable")
	header.Set("X-Content-Type-Options", "nosniff")
	if req.negotiated {
		header.Set("Vary", "Accept")
	}
	send := &mediaWriter{ResponseWriter: writer, server: server, progress: server.deps.SendProgress, cancel: func() {}}
	_, _ = io.Copy(send, bytes.NewReader(entry.data))
}

type thumbnailStoreError struct{ err error }

func (e thumbnailStoreError) Error() string { return e.err.Error() }
func (e thumbnailStoreError) Unwrap() error { return e.err }

func thumbnailCacheKey(poster collection.PictureFile, width int, format string) string {
	return poster.Location + "\x00" + poster.Key + "\x00" + poster.Version + "\x00" + strconv.Itoa(width) + "\x00" + format
}

func (limits *PosterLimits) statMatches(ctx context.Context, files store.Store, poster collection.PictureFile) (bool, error) {
	release, err := limits.take(ctx, limits.reads)
	if err != nil {
		return false, err
	}
	defer release()
	object, err := files.Stat(ctx, poster.Key)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrBadKey) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return object.ETag == poster.Version, nil
}

func (limits *PosterLimits) makeThumbnail(ctx context.Context, files store.Store, poster collection.PictureFile,
	origFormat string, widthTier int, targetFormat, cacheKey string) (thumbnailEntry, error) {
	return limits.flights.do(ctx, cacheKey, func(flightCtx context.Context) (thumbnailEntry, error) {
		if entry, ok := limits.cache.get(cacheKey); ok {
			return entry, nil
		}
		raw, err := limits.readPictureBytes(flightCtx, files, poster)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrChanged) || errors.Is(err, store.ErrBadKey) ||
				errors.Is(err, errPosterBusy) || errors.Is(err, errThumbnailTooLarge) {
				return thumbnailEntry{}, err
			}
			return thumbnailEntry{}, thumbnailStoreError{err: err}
		}

		release, err := limits.take(flightCtx, limits.transforms)
		if err != nil {
			return thumbnailEntry{}, err
		}
		defer release()

		encoded, err := transformPicture(flightCtx, raw, origFormat, widthTier, targetFormat)
		if err != nil {
			return thumbnailEntry{}, err
		}
		entry := thumbnailEntry{data: encoded, contentType: thumbnailContentTypes[targetFormat]}
		limits.cache.put(cacheKey, entry)
		return entry, nil
	})
}

func (limits *PosterLimits) readPictureBytes(ctx context.Context, files store.Store, poster collection.PictureFile) ([]byte, error) {
	release, err := limits.take(ctx, limits.reads)
	if err != nil {
		return nil, err
	}
	defer release()

	version := poster.Version
	if poster.Immutable {
		version = ""
	}
	body, object, err := files.Open(ctx, poster.Key, 0, version)
	if err != nil {
		return nil, err
	}
	defer body.Close()

	if object.Size > maxThumbnailInputBytes {
		return nil, errThumbnailTooLarge
	}
	data, err := io.ReadAll(io.LimitReader(body, maxThumbnailInputBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxThumbnailInputBytes {
		return nil, errThumbnailTooLarge
	}
	return data, nil
}

// transformPicture checks header bounds before decoding, preserves aspect ratio
// without upscaling, applies JPEG EXIF orientation, and encodes to targetFormat.
func transformPicture(ctx context.Context, data []byte, origFormat string, widthTier int, targetFormat string) ([]byte, error) {
	if len(data) == 0 {
		return nil, errThumbnailInvalid
	}
	if len(data) > maxThumbnailInputBytes {
		return nil, errThumbnailTooLarge
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var (
		cfg         image.Config
		orientation = 1
		webpDec     *decoder.Decoder
		err         error
	)
	switch origFormat {
	case "webp":
		webpDec, err = decoder.NewDecoderBytes(data, nil)
		if err != nil {
			return nil, errThumbnailInvalid
		}
		features := webpDec.GetFeatures()
		if features.HasAnimation {
			return nil, errThumbnailInvalid
		}
		cfg = image.Config{Width: features.Width, Height: features.Height}
	case "jpeg":
		cfg, err = jpeg.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, errThumbnailInvalid
		}
		orientation = jpegOrientation(data)
	case "png":
		cfg, err = png.DecodeConfig(bytes.NewReader(data))
		if err != nil {
			return nil, errThumbnailInvalid
		}
	default:
		return nil, errThumbnailInvalid
	}

	if err := checkPictureDimensions(cfg.Width, cfg.Height); err != nil {
		return nil, err
	}
	displayW, displayH := cfg.Width, cfg.Height
	if orientation >= 5 {
		displayW, displayH = displayH, displayW
	}
	dstW, dstH := targetDimensions(displayW, displayH, widthTier)

	// Avoid pointless decode/re-encode when dimensions, format, and orientation already match.
	if dstW == displayW && dstH == displayH && targetFormat == origFormat && orientation <= 1 {
		return data, nil
	}

	var src image.Image
	switch origFormat {
	case "webp":
		src, err = webpDec.DecodeIntoContext(ctx, nil)
	case "jpeg":
		src, err = jpeg.Decode(bytes.NewReader(data))
	case "png":
		src, err = png.Decode(bytes.NewReader(data))
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errThumbnailInvalid
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if orientation > 1 {
		src = applyOrientation(src, orientation)
	}
	out := src
	if src.Bounds().Dx() != dstW || src.Bounds().Dy() != dstH {
		dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
		draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Over, nil)
		out = dst
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	switch targetFormat {
	case "webp":
		opts, err := encoder.NewLossyEncoderOptions(encoder.PresetDefault, thumbnailWebPQuality)
		if err != nil {
			return nil, err
		}
		if err := webp.EncodeContext(ctx, &buf, out, opts); err != nil {
			return nil, err
		}
	case "jpeg":
		if err := jpeg.Encode(&buf, out, &jpeg.Options{Quality: thumbnailJPEGQuality}); err != nil {
			return nil, err
		}
	case "png":
		if err := png.Encode(&buf, out); err != nil {
			return nil, err
		}
	default:
		return nil, errThumbnailInvalid
	}
	return buf.Bytes(), nil
}

func checkPictureDimensions(w, h int) error {
	if w < 1 || h < 1 {
		return errThumbnailInvalid
	}
	if w > maxThumbnailDimension || h > maxThumbnailDimension {
		return errThumbnailTooLarge
	}
	if int64(w)*int64(h) > maxThumbnailPixels {
		return errThumbnailTooLarge
	}
	return nil
}

func targetDimensions(srcW, srcH, widthTier int) (int, int) {
	if widthTier <= 0 || srcW <= widthTier {
		return srcW, srcH
	}
	dstH := max(1, int(math.Round(float64(srcH)*float64(widthTier)/float64(srcW))))
	return widthTier, dstH
}

// jpegOrientation returns the EXIF orientation tag (1-8), or 1 when absent or unreadable.
func jpegOrientation(data []byte) int {
	for at := 2; at+4 <= len(data) && data[at] == 0xff; {
		marker := data[at+1]
		if marker == 0xff {
			at++
			continue
		}
		if marker == 0xda {
			break
		}
		length := int(binary.BigEndian.Uint16(data[at+2:]))
		end := at + 2 + length
		if length < 2 || end > len(data) {
			break
		}
		exif, found := bytes.CutPrefix(data[at+4:end], []byte("Exif\x00\x00"))
		if marker == 0xe1 && found {
			return tiffOrientation(exif)
		}
		at = end
	}
	return 1
}

func tiffOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var order binary.ByteOrder = binary.BigEndian
	if string(tiff[:2]) == "II" {
		order = binary.LittleEndian
	}
	dir := int64(order.Uint32(tiff[4:]))
	if dir+2 > int64(len(tiff)) {
		return 1
	}
	count := int(order.Uint16(tiff[dir:]))
	for entry := int(dir) + 2; count > 0 && entry+12 <= len(tiff); entry, count = entry+12, count-1 {
		if order.Uint16(tiff[entry:]) != 0x0112 {
			continue
		}
		val := int(order.Uint16(tiff[entry+8:]))
		if val >= 1 && val <= 8 {
			return val
		}
		break
	}
	return 1
}

func applyOrientation(src image.Image, orientation int) image.Image {
	bounds := src.Bounds()
	w, h := bounds.Dx(), bounds.Dy()
	dstW, dstH := w, h
	if orientation >= 5 {
		dstW, dstH = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dstW, dstH))
	for y := range h {
		for x := range w {
			var dx, dy int
			switch orientation {
			case 2:
				dx, dy = w-1-x, y
			case 3:
				dx, dy = w-1-x, h-1-y
			case 4:
				dx, dy = x, h-1-y
			case 5:
				dx, dy = y, x
			case 6:
				dx, dy = h-1-y, x
			case 7:
				dx, dy = h-1-y, w-1-x
			case 8:
				dx, dy = y, w-1-x
			default:
				dx, dy = x, y
			}
			dst.Set(dx, dy, src.At(bounds.Min.X+x, bounds.Min.Y+y))
		}
	}
	return dst
}

type thumbnailEntry struct {
	data        []byte
	contentType string
}

type thumbnailCacheNode struct {
	key   string
	entry thumbnailEntry
}

// thumbnailCache is a bounded byte-weighted LRU cache for encoded thumbnails.
type thumbnailCache struct {
	mu       sync.Mutex
	maxBytes int64
	maxEntry int64
	used     int64
	order    *list.List
	items    map[string]*list.Element
}

func newThumbnailCache(maxBytes, maxEntry int64) *thumbnailCache {
	if maxBytes <= 0 {
		maxBytes = thumbnailCacheBytes
	}
	if maxEntry <= 0 {
		maxEntry = maxThumbnailCacheEntry
	}
	return &thumbnailCache{
		maxBytes: maxBytes,
		maxEntry: maxEntry,
		order:    list.New(),
		items:    map[string]*list.Element{},
	}
}

func (c *thumbnailCache) get(key string) (thumbnailEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return thumbnailEntry{}, false
	}
	c.order.MoveToFront(elem)
	return elem.Value.(*thumbnailCacheNode).entry, true
}

func (c *thumbnailCache) put(key string, entry thumbnailEntry) {
	size := int64(len(entry.data))
	if size <= 0 || size > c.maxEntry || size > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.items[key]; ok {
		node := elem.Value.(*thumbnailCacheNode)
		c.used -= int64(len(node.entry.data))
		node.entry = entry
		c.used += size
		c.order.MoveToFront(elem)
	} else {
		elem := c.order.PushFront(&thumbnailCacheNode{key: key, entry: entry})
		c.items[key] = elem
		c.used += size
	}
	for c.used > c.maxBytes && c.order.Len() > 0 {
		back := c.order.Back()
		c.order.Remove(back)
		node := back.Value.(*thumbnailCacheNode)
		delete(c.items, node.key)
		c.used -= int64(len(node.entry.data))
	}
}

func (c *thumbnailCache) delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return
	}
	c.order.Remove(elem)
	delete(c.items, key)
	c.used -= int64(len(elem.Value.(*thumbnailCacheNode).entry.data))
}

func (c *thumbnailCache) bytesUsed() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

type thumbnailFlight struct {
	done  chan struct{}
	entry thumbnailEntry
	err   error
}

// thumbnailFlights coalesces concurrent misses for the same thumbnail variant
// so only one decode/resize/encode runs per replica.
type thumbnailFlights struct {
	mu      sync.Mutex
	pending map[string]*thumbnailFlight
}

func newThumbnailFlights() *thumbnailFlights {
	return &thumbnailFlights{pending: map[string]*thumbnailFlight{}}
}

func (f *thumbnailFlights) do(ctx context.Context, key string, fn func(context.Context) (thumbnailEntry, error)) (thumbnailEntry, error) {
	f.mu.Lock()
	if flight, ok := f.pending[key]; ok {
		f.mu.Unlock()
		select {
		case <-flight.done:
			return flight.entry, flight.err
		case <-ctx.Done():
			return thumbnailEntry{}, ctx.Err()
		}
	}
	flight := &thumbnailFlight{done: make(chan struct{})}
	f.pending[key] = flight
	f.mu.Unlock()

	flightCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), thumbnailTimeout)
	defer cancel()
	entry, err := fn(flightCtx)

	f.mu.Lock()
	flight.entry = entry
	flight.err = err
	close(flight.done)
	delete(f.pending, key)
	f.mu.Unlock()

	if err != nil {
		return thumbnailEntry{}, err
	}
	return entry, nil
}
