package subtitles

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"

	"jellyscale/internal/library"
	"jellyscale/internal/media"
	"jellyscale/internal/store"
)

// ErrStoredImagesUnavailable is returned when a film has no usable Matroska
// Cues index and its extracted single-track subtitle asset is not present in
// the asset store (and no EnsureImages coordinator was provided to populate it).
var ErrStoredImagesUnavailable = errors.New("stored image tracks are not available")

// ImageTrackOptions configures shared image subtitle decoding. Zero values use
// production defaults. The cue clock starts at 0 and extraction reads existing
// image track assets without running ffmpeg in-process.
type ImageTrackOptions struct {
	// FileStartMs is subtracted from file-clock packet timestamps so decoded
	// cues are emitted on the cue clock (0 = fileStartMs).
	FileStartMs int64
	// LengthMs is the film's length in milliseconds on the cue clock.
	LengthMs int64
	// Logger receives decoder warnings. When nil, size and live-state drops are
	// reported to the default logger.
	Logger *slog.Logger
	// EnsureImages coordinates populating ImageKey assets via the cluster's
	// images job when a cue-less film's stored track is not yet in assets.
	// When nil, OpenImageTrack reads an already-stored ImageKey if present and
	// otherwise returns ErrStoredImagesUnavailable (never running FillImages
	// implicitly in-process).
	EnsureImages func(ctx context.Context, src media.Source) error
	// SlotBytes is the memory of the worker slot a window decode must fit in
	// with the retained packets and the decoder reserve. 0 bounds the window
	// only by MaxWindowDecodedBytes. DecodeAll ignores it.
	SlotBytes int64
	// SaveImageCues, when non-nil, persists verified cue metadata refreshed
	// from the file when the stored reading lacked HasRelativePos. Errors are
	// logged without failing decoding.
	SaveImageCues func(ctx context.Context, src media.Source, cues library.ImageCues) error
}

// ImageTrackReader decodes image subtitle cues from one embedded subtitle track.
// On Matroska films with usable Cues it performs pinned ranged reads for only
// the requested window. On cue-less files (cue-less MKV, MPEG-TS) it reads the
// stored single-track Matroska asset (populated once across all image tracks by
// the images job via EnsureImages). Both native bitmap delivery and OCR consume
// this reader directly.
type ImageTrackReader struct {
	store          store.Store
	object         store.Object
	track          library.ImageTrack
	cachedPackets  []library.ImagePacket // Populated only for cue-less stored single-track assets.
	useCached      bool
	fallbackCanvas BitmapCanvas
	trackForced    bool
	fileStartMs    int64
	lengthMs       int64
	slotBytes      int64
	logger         *slog.Logger
}

// OpenImageTrack opens streamIndex of src for windowed or full cue decoding.
func OpenImageTrack(ctx context.Context, films, assets store.Store, src media.Source, cues library.ImageCues, streamIndex int, opts ImageTrackOptions) (*ImageTrackReader, error) {
	var stream media.MediaStream
	foundStream := false
	for _, s := range src.Streams {
		if s.Index == streamIndex && s.Type == "Subtitle" {
			stream = s
			foundStream = true
			break
		}
	}
	fallbackCanvas := BitmapCanvas{Width: stream.Width, Height: stream.Height}
	trackForced := stream.IsForced

	filmObj := store.Object{Key: src.Key, Size: src.Size, ETag: src.ETag}
	var existing library.ImageTrack
	if cues != nil {
		existing = cues[streamIndex]
	}

	// Fast path: Matroska file with usable Cues. When cues is non-nil and empty
	// for streamIndex, the scan already confirmed the file has no Cues for this
	// track, so skip re-reading the head and go straight to the stored fallback.
	if cues == nil || len(existing.Points) > 0 {
		track, refreshed, usable, err := library.RefreshImageTrackMetadata(ctx, films, filmObj, streamIndex, existing)
		if err != nil {
			return nil, err
		}
		if usable {
			if refreshed != nil && opts.SaveImageCues != nil {
				if err := opts.SaveImageCues(ctx, src, refreshed); err != nil {
					log := opts.Logger
					if log == nil {
						log = slog.Default()
					}
					log.Warn("persisting verified image cue metadata failed", "source", src.ID, "error", err)
				}
			}
			return &ImageTrackReader{
				store:          films,
				object:         filmObj,
				track:          track,
				fallbackCanvas: fallbackCanvas,
				trackForced:    trackForced || track.FlagForced,
				fileStartMs:    opts.FileStartMs,
				lengthMs:       opts.LengthMs,
				slotBytes:      opts.SlotBytes,
				logger:         opts.Logger,
			}, nil
		}
	}

	// Cue-less fallback: read the stored single-track Matroska asset if already
	// present; only invoke opts.EnsureImages (cluster images job) when absent.
	if assets == nil {
		return nil, fmt.Errorf("%w: no usable Matroska Cues and no asset store", ErrStoredImagesUnavailable)
	}
	storedKey := ImageKey(src, streamIndex)
	storedObj, err := assets.Stat(ctx, storedKey)
	if errors.Is(err, store.ErrNotFound) {
		if opts.EnsureImages == nil {
			return nil, fmt.Errorf("%w: %s", ErrStoredImagesUnavailable, storedKey)
		}
		if err := opts.EnsureImages(ctx, src); err != nil {
			return nil, err
		}
		storedObj, err = assets.Stat(ctx, storedKey)
		if errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("%w: %s", ErrStoredImagesUnavailable, storedKey)
		}
	}
	if err != nil {
		return nil, err
	}

	storedTrack, err := library.ReadStoredTrack(ctx, assets, storedKey, storedObj.Size)
	if err == nil && storedTrack.HasRelativePos && len(storedTrack.Points) > 0 {
		return &ImageTrackReader{
			store:          assets,
			object:         storedObj,
			track:          storedTrack,
			fallbackCanvas: fallbackCanvas,
			trackForced:    trackForced || storedTrack.FlagForced,
			fileStartMs:    opts.FileStartMs,
			lengthMs:       opts.LengthMs,
			slotBytes:      opts.SlotBytes,
			logger:         opts.Logger,
		}, nil
	}

	// Sequential fallback on the small stored single-track .mkv asset (for
	// muxed single-track files that omit CueRelativePosition or hold 0 packets).
	seqTrack, packets, err := library.ReadStoredImagePackets(ctx, assets, storedKey, storedObj.Size)
	if err != nil {
		// An empty stored track with zero subtitle packets is valid (no cues).
		if foundStream && errors.Is(err, library.ErrUnknownPicture) {
			if codec := canonicalImageCodec(stream.Codec); codec != "" {
				return &ImageTrackReader{
					track:          library.ImageTrack{Codec: codec},
					useCached:      true,
					fallbackCanvas: fallbackCanvas,
					trackForced:    trackForced,
					fileStartMs:    opts.FileStartMs,
					lengthMs:       opts.LengthMs,
					slotBytes:      opts.SlotBytes,
					logger:         opts.Logger,
				}, nil
			}
		}
		return nil, err
	}
	return &ImageTrackReader{
		store:          assets,
		object:         storedObj,
		track:          seqTrack,
		cachedPackets:  packets,
		useCached:      true,
		fallbackCanvas: fallbackCanvas,
		trackForced:    trackForced || seqTrack.FlagForced,
		fileStartMs:    opts.FileStartMs,
		lengthMs:       opts.LengthMs,
		slotBytes:      opts.SlotBytes,
		logger:         opts.Logger,
	}, nil
}

func canonicalImageCodec(codec string) string {
	switch strings.ToLower(codec) {
	case "pgs", "pgssub", "hdmv_pgs_subtitle", "s_hdmv/pgs":
		return "pgs"
	case "vobsub", "dvdsub", "dvd_subtitle", "s_vobsub":
		return "vobsub"
	case "dvb", "dvbsub", "dvb_subtitle", "s_dvbsub":
		return "dvb"
	}
	return ""
}

// DecodeWindow decodes every cue whose start lies in [startMs, endMs) on the
// cue clock (0 = fileStartMs). More than MaxWindowDecodedBytes of estimated
// output, or more than the worker slot leaves after the retained packets and
// the decoder reserve, returns ErrDecodedBudgetExceeded and no cues.
func (r *ImageTrackReader) DecodeWindow(ctx context.Context, startMs, endMs int64) (DecodedWindow, error) {
	return r.decodeRange(ctx, startMs, endMs, MaxWindowDecodedBytes, r.slotBytes, false)
}

func (r *ImageTrackReader) decode(ctx context.Context, startMs, endMs int64, limit int, slotBytes int64) (DecodedWindow, error) {
	return r.decodeRange(ctx, startMs, endMs, limit, slotBytes, endMs <= 0)
}

func (r *ImageTrackReader) decodeRange(ctx context.Context, startMs, endMs int64, limit int, slotBytes int64, unbounded bool) (DecodedWindow, error) {
	fileWinStart := startMs + r.fileStartMs
	// Widen VobSub packet selection backward by maxVobSubStartDelayMs so an
	// SPU whose STA_DSP delay shifts its decoded StartMs across the window
	// boundary is decoded and kept by normalizeCues rather than dropped.
	if r.track.Codec == "vobsub" {
		fileWinStart -= maxVobSubStartDelayMs
	}
	fileWinEnd := endMs + r.fileStartMs
	filmEndFileMs := int64(0)
	if r.lengthMs > 0 {
		filmEndFileMs = r.fileStartMs + r.lengthMs
	}

	var pktWin library.ImagePacketWindow
	var err error
	if r.useCached {
		pktWin, err = sliceCachedPacketsBetween(r.track, r.cachedPackets, fileWinStart, fileWinEnd, unbounded)
	} else {
		pktWin, err = r.track.ReadImageRange(ctx, r.store, r.object, fileWinStart, fileWinEnd, unbounded)
	}
	if err != nil {
		return DecodedWindow{}, err
	}
	if slotBytes > 0 {
		retained := retainedPacketBytes(r, pktWin)
		decoderReserve := int64(max(maxPGSDecoderBytes, maxDVBDecoderBytes))
		available := slotBytes - retained - decoderReserve
		if available <= 0 {
			return DecodedWindow{}, fmt.Errorf("%w: %d-byte slot leaves no room for pictures after %d retained bytes and %d decoder reserve", ErrDecodedBudgetExceeded, slotBytes, retained, decoderReserve)
		}
		limit = int(min(int64(limit), available))
	}

	budget := decodeBudget{remaining: limit, logger: r.logger}
	var rawCues []DecodedCue
	var canvas BitmapCanvas
	var canvasKnown bool
	switch r.track.Codec {
	case "pgs":
		rawCues, canvas, canvasKnown, err = decodePGSPackets(pktWin.Context, pktWin.Packets, pktWin.NextPtsMs, filmEndFileMs, r.fallbackCanvas, budget)
	case "vobsub":
		rawCues, canvas, canvasKnown, err = decodeVobSubPackets(pktWin.Packets, r.track.CodecPrivate, pktWin.NextPtsMs, filmEndFileMs, r.fallbackCanvas, budget)
	case "dvb":
		rawCues, canvas, canvasKnown, err = decodeDVBPackets(pktWin.Context, pktWin.Packets, r.track.CodecPrivate, pktWin.NextPtsMs, filmEndFileMs, r.fallbackCanvas, budget)
	default:
		return DecodedWindow{}, fmt.Errorf("%w: unsupported image subtitle codec %q", library.ErrUnknownPicture, r.track.Codec)
	}

	if err != nil {
		return DecodedWindow{}, err
	}
	if canvas.Width <= 0 || canvas.Height <= 0 {
		canvas = defaultCanvasForCodec(r.track.Codec)
	}
	cues := normalizeCues(rawCues, r.fileStartMs, max(startMs, 0), endMs)
	return DecodedWindow{
		Canvas:      canvas,
		CanvasKnown: canvasKnown,
		Forced:      r.trackForced,
		Cues:        cues,
	}, nil
}

// DecodeAll decodes every cue of the track on the cue clock (0 = fileStartMs).
// More than MaxTrackDecodedBytes of estimated output returns ErrDecodedBudgetExceeded
// and no cues.
func (r *ImageTrackReader) DecodeAll(ctx context.Context) (DecodedWindow, error) {
	return r.decodeRange(ctx, 0, 0, MaxTrackDecodedBytes, 0, true)
}

// retainedPacketBytes is the restored packet payload still held in memory while a
// window decodes: the whole stored-track slice when cached, else the window's packets.
func retainedPacketBytes(reader *ImageTrackReader, pktWin library.ImagePacketWindow) int64 {
	var total int64
	if reader.useCached {
		for _, pkt := range reader.cachedPackets {
			total += int64(len(pkt.Data))
		}
		return total
	}
	for _, pkt := range pktWin.Context {
		total += int64(len(pkt.Data))
	}
	for _, pkt := range pktWin.Packets {
		total += int64(len(pkt.Data))
	}
	return total
}

// DecodeImageTrack opens streamIndex and decodes cues in [startMs, endMs) on
// the cue clock (or all cues when endMs <= 0).
func DecodeImageTrack(ctx context.Context, films, assets store.Store, src media.Source, cues library.ImageCues, streamIndex int, startMs, endMs int64, opts ImageTrackOptions) (DecodedWindow, error) {
	reader, err := OpenImageTrack(ctx, films, assets, src, cues, streamIndex, opts)
	if err != nil {
		return DecodedWindow{}, err
	}
	if startMs == 0 && endMs <= 0 {
		return reader.DecodeAll(ctx)
	}
	return reader.DecodeWindow(ctx, startMs, endMs)
}

func defaultCanvasForCodec(codec string) BitmapCanvas {
	switch codec {
	case "vobsub":
		return BitmapCanvas{Width: 720, Height: 480}
	case "dvb":
		return BitmapCanvas{Width: 720, Height: 576}
	default:
		return BitmapCanvas{Width: 1920, Height: 1080}
	}
}

func sliceCachedPackets(track library.ImageTrack, all []library.ImagePacket, fileStartMs, fileEndMs int64) (library.ImagePacketWindow, error) {
	return sliceCachedPacketsBetween(track, all, fileStartMs, fileEndMs, fileEndMs <= 0)
}

func sliceCachedPacketsBetween(track library.ImageTrack, all []library.ImagePacket, fileStartMs, fileEndMs int64, unbounded bool) (library.ImagePacketWindow, error) {
	if len(all) == 0 {
		return library.ImagePacketWindow{NextPtsMs: -1}, nil
	}
	lo := sort.Search(len(all), func(i int) bool { return all[i].PtsMs >= fileStartMs })
	hi := len(all)
	if !unbounded {
		hi = sort.Search(len(all), func(i int) bool { return all[i].PtsMs >= fileEndMs })
	}
	if hi < lo {
		hi = lo
	}
	nextPts := int64(-1)
	if hi < len(all) {
		nextPts = all[hi].PtsMs
	}
	windowPkts := all[lo:hi]
	var ctxPkts []library.ImagePacket
	if lo > 0 && len(windowPkts) > 0 && (track.Codec == "pgs" || track.Codec == "dvb") && !track.StartsDisplaySet(windowPkts[0]) {
		first := max(0, lo-library.MaxImageLookbackPackets)
		found := -1
		for i := lo - 1; i >= first; i-- {
			if track.StartsDisplaySet(all[i]) {
				found = i
				break
			}
		}
		if found >= 0 {
			ctxPkts = all[found:lo]
		} else if first > 0 {
			return library.ImagePacketWindow{}, fmt.Errorf("%w: no epoch start within %d preceding packets", library.ErrLookbackLimit, library.MaxImageLookbackPackets)
		} else {
			ctxPkts = all[:lo]
		}
	}
	return library.ImagePacketWindow{
		Context:   ctxPkts,
		Packets:   windowPkts,
		NextPtsMs: nextPts,
	}, nil
}

type pngBufferPool struct {
	pool sync.Pool
}

func (p *pngBufferPool) Get() *png.EncoderBuffer {
	if v := p.pool.Get(); v != nil {
		return v.(*png.EncoderBuffer)
	}
	return nil
}

func (p *pngBufferPool) Put(b *png.EncoderBuffer) {
	p.pool.Put(b)
}

var sharedPNGPool pngBufferPool

// BitmapWindowCount returns the number of 5-minute windows covering lengthMs.
// A film with no length (<= 0) has 0 windows.
func BitmapWindowCount(lengthMs int64) int {
	if lengthMs <= 0 {
		return 0
	}
	return int((lengthMs + BitmapWindowMs - 1) / BitmapWindowMs)
}

// BuildBitmapWindow encodes every object of every cue belonging to window into
// one contiguous PNG .pack byte slice and returns its manifest cue entries.
// A window with no cue objects returns a 0-byte pack.
func BuildBitmapWindow(cues []DecodedCue, window int) ([]byte, []BitmapCue, error) {
	var inWindow []DecodedCue
	for _, c := range cues {
		if c.StartMs < 0 || c.EndMs <= c.StartMs {
			continue
		}
		if int(c.StartMs/BitmapWindowMs) != window {
			continue
		}
		inWindow = append(inWindow, c)
	}
	slices.SortStableFunc(inWindow, func(a, b DecodedCue) int {
		return cmp.Compare(a.StartMs, b.StartMs)
	})

	enc := png.Encoder{
		CompressionLevel: png.DefaultCompression,
		BufferPool:       &sharedPNGPool,
	}
	var pack bytes.Buffer
	outCues := make([]BitmapCue, 0, len(inWindow))
	for _, c := range inWindow {
		objs := make([]BitmapObject, 0, len(c.Objects))
		for _, obj := range c.Objects {
			if obj.Image == nil {
				continue
			}
			b := obj.Image.Bounds()
			if b.Dx() <= 0 || b.Dy() <= 0 {
				continue
			}
			off := pack.Len()
			if err := enc.Encode(&pack, obj.Image); err != nil {
				return nil, nil, err
			}
			objs = append(objs, BitmapObject{
				X:      obj.X,
				Y:      obj.Y,
				Width:  b.Dx(),
				Height: b.Dy(),
				Off:    off,
				Len:    pack.Len() - off,
			})
		}
		outCues = append(outCues, BitmapCue{
			StartMs: c.StartMs,
			EndMs:   c.EndMs,
			Window:  window,
			Forced:  c.Forced,
			Objects: objs,
		})
	}
	packBytes := pack.Bytes()
	if packBytes == nil {
		packBytes = []byte{}
	}
	return packBytes, outCues, nil
}

// BuildBitmapManifest assembles a canonical BitmapManifest matching the v1
// bitmap-cues schema (non-nil arrays, sorted readyWindows, sorted cues).
func BuildBitmapManifest(canvas BitmapCanvas, lengthMs int64, forced bool, readyWindows []int, complete bool, cues []BitmapCue) BitmapManifest {
	winCount := BitmapWindowCount(lengthMs)
	if winCount == 0 {
		return BitmapManifest{
			Canvas:       canvas,
			WindowMs:     BitmapWindowMs,
			WindowCount:  0,
			Complete:     true,
			ReadyWindows: []int{},
			Forced:       forced,
			Cues:         []BitmapCue{},
		}
	}
	ready := slices.Clone(readyWindows)
	slices.Sort(ready)
	ready = slices.Compact(ready)
	if ready == nil {
		ready = []int{}
	}
	sortedCues := make([]BitmapCue, len(cues))
	for i, c := range cues {
		if c.Objects == nil {
			c.Objects = []BitmapObject{}
		}
		sortedCues[i] = c
	}
	slices.SortStableFunc(sortedCues, func(a, b BitmapCue) int {
		return cmp.Compare(a.StartMs, b.StartMs)
	})
	return BitmapManifest{
		Canvas:       canvas,
		WindowMs:     BitmapWindowMs,
		WindowCount:  winCount,
		Complete:     complete,
		ReadyWindows: ready,
		Forced:       forced,
		Cues:         sortedCues,
	}
}

// WriteBitmapWindow persists one encoded window pack into assets.
func WriteBitmapWindow(ctx context.Context, assets store.Store, src media.Source, streamIndex, window int, pack []byte) error {
	return assets.Put(ctx, BitmapWindowKey(src, streamIndex, window), bytes.NewReader(pack))
}

// WriteBitmapManifest persists a BitmapManifest JSON object into assets.
func WriteBitmapManifest(ctx context.Context, assets store.Store, src media.Source, streamIndex int, manifest BitmapManifest) error {
	raw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	return assets.Put(ctx, BitmapManifestKey(src, streamIndex), bytes.NewReader(raw))
}

// ReadBitmapManifest loads a cached BitmapManifest from assets.
// Returns (zero, false, nil) only when the object does not exist; corrupt or
// truncated JSON returns a non-nil error.
func ReadBitmapManifest(ctx context.Context, assets store.Store, key string) (BitmapManifest, bool, error) {
	body, _, err := assets.Open(ctx, key, 0, "")
	if errors.Is(err, store.ErrNotFound) {
		return BitmapManifest{}, false, nil
	}
	if err != nil {
		return BitmapManifest{}, false, err
	}
	defer body.Close()
	var m BitmapManifest
	if err := json.NewDecoder(body).Decode(&m); err != nil {
		return BitmapManifest{}, false, fmt.Errorf("decoding bitmap manifest %s: %w", key, err)
	}
	return m, true, nil
}
