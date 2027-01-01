package contract

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/image/webp"

	"jellyscale/internal/collection"
	"jellyscale/internal/pictures"
	"jellyscale/internal/store"
)

func makeSyntheticImage(w, h int, alpha bool) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			a := uint8(255)
			if alpha && x < w/2 {
				a = 64
			}
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x * 255) / max(1, w-1)),
				G: uint8((y * 255) / max(1, h-1)),
				B: uint8(((x + y) * 127) / max(1, w+h-2)),
				A: a,
			})
		}
	}
	return img
}

func encodeJPEG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func encodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// injectJPEGOrientation inserts an APP1 Exif header carrying the given orientation tag (1-8).
func injectJPEGOrientation(t *testing.T, data []byte, orientation uint16) []byte {
	t.Helper()
	if len(data) < 2 || data[0] != 0xff || data[1] != 0xd8 {
		t.Fatal("not a JPEG")
	}
	tiff := make([]byte, 26)
	copy(tiff[0:2], "MM")
	binary.BigEndian.PutUint16(tiff[2:4], 42)
	binary.BigEndian.PutUint32(tiff[4:8], 8)
	binary.BigEndian.PutUint16(tiff[8:10], 1)
	binary.BigEndian.PutUint16(tiff[10:12], 0x0112)
	binary.BigEndian.PutUint16(tiff[12:14], 3) // SHORT
	binary.BigEndian.PutUint32(tiff[14:18], 1)
	binary.BigEndian.PutUint16(tiff[18:20], orientation)
	payload := append([]byte("Exif\x00\x00"), tiff...)
	app1 := make([]byte, 4+len(payload))
	app1[0], app1[1] = 0xff, 0xe1
	binary.BigEndian.PutUint16(app1[2:4], uint16(2+len(payload)))
	copy(app1[4:], payload)

	out := make([]byte, 0, len(data)+len(app1))
	out = append(out, data[:2]...)
	out = append(out, app1...)
	out = append(out, data[2:]...)
	return out
}

// fakePNGHeader constructs a valid PNG signature + IHDR chunk claiming (w, h)
// without allocating a giant pixel buffer.
func fakePNGHeader(w, h uint32) []byte {
	var buf bytes.Buffer
	buf.WriteString("\x89PNG\r\n\x1a\n")
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:4], w)
	binary.BigEndian.PutUint32(ihdr[4:8], h)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // RGB
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(ihdr)))
	buf.Write(lenBuf[:])
	buf.WriteString("IHDR")
	buf.Write(ihdr)
	crc := crc32.NewIEEE()
	_, _ = crc.Write([]byte("IHDR"))
	_, _ = crc.Write(ihdr)
	_ = binary.Write(&buf, binary.BigEndian, crc.Sum32())
	return buf.Bytes()
}

func TestParseThumbnailQuery(t *testing.T) {
	cases := []struct {
		name           string
		rawQuery       string
		accept         string
		ok             bool
		wantRequested  bool
		wantWidth      int
		wantFormat     string
		wantNegotiated bool
	}{
		{name: "empty", rawQuery: "", accept: "image/webp", ok: true, wantRequested: false},
		{name: "undeclared ignored", rawQuery: "foo=bar", accept: "image/webp", ok: true, wantRequested: false},
		{name: "w 300 negotiated", rawQuery: "w=300", accept: "image/webp", ok: true, wantRequested: true, wantWidth: 300, wantNegotiated: true},
		{name: "w 600 negotiated", rawQuery: "w=600", ok: true, wantRequested: true, wantWidth: 600, wantNegotiated: true},
		{name: "w 1920 negotiated", rawQuery: "w=1920", ok: true, wantRequested: true, wantWidth: 1920, wantNegotiated: true},
		{name: "format webp without w rejected", rawQuery: "format=webp", ok: false},
		{name: "format png without w rejected", rawQuery: "format=png", ok: false},
		{name: "w and format", rawQuery: "w=300&format=jpeg", ok: true, wantRequested: true, wantWidth: 300, wantFormat: "jpeg"},
		{name: "w and format png", rawQuery: "w=600&format=png", ok: true, wantRequested: true, wantWidth: 600, wantFormat: "png"},
		{name: "unlisted width 500", rawQuery: "w=500", ok: false},
		{name: "unlisted width 1280", rawQuery: "w=1280", ok: false},
		{name: "zero width", rawQuery: "w=0", ok: false},
		{name: "negative width", rawQuery: "w=-300", ok: false},
		{name: "plus sign width", rawQuery: "w=%2B300", ok: false},
		{name: "leading zero width", rawQuery: "w=0300", ok: false},
		{name: "empty width", rawQuery: "w=", ok: false},
		{name: "bare width", rawQuery: "w", ok: false},
		{name: "non numeric width", rawQuery: "w=small", ok: false},
		{name: "duplicate width", rawQuery: "w=300&w=600", ok: false},
		{name: "unsupported format avif", rawQuery: "format=avif", ok: false},
		{name: "uppercase format", rawQuery: "format=WEBP", ok: false},
		{name: "empty format", rawQuery: "format=", ok: false},
		{name: "duplicate format", rawQuery: "format=webp&format=jpeg", ok: false},
		{name: "semicolon in w", rawQuery: "w=300;600", ok: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseThumbnailQuery(tc.rawQuery, tc.accept)
			if ok != tc.ok {
				t.Fatalf("parseThumbnailQuery(%q) ok = %v, want %v", tc.rawQuery, ok, tc.ok)
			}
			if !ok {
				return
			}
			if got.requested != tc.wantRequested || got.width != tc.wantWidth || got.format != tc.wantFormat || got.negotiated != tc.wantNegotiated {
				t.Fatalf("got %+v, want requested=%v width=%d format=%q negotiated=%v",
					got, tc.wantRequested, tc.wantWidth, tc.wantFormat, tc.wantNegotiated)
			}
		})
	}
}

func TestResolveThumbnailFormat(t *testing.T) {
	cases := []struct {
		name   string
		req    thumbnailRequest
		orig   string
		expect string
	}{
		{name: "explicit webp overrides accept", req: thumbnailRequest{format: "webp", accept: "image/jpeg"}, orig: "jpeg", expect: "webp"},
		{name: "explicit jpeg overrides accept", req: thumbnailRequest{format: "jpeg", accept: "image/webp"}, orig: "png", expect: "jpeg"},
		{name: "browser accept chooses webp", req: thumbnailRequest{negotiated: true, accept: "image/avif,image/webp,image/apng,*/*;q=0.8"}, orig: "jpeg", expect: "webp"},
		{name: "webp q=0 falls back to jpeg", req: thumbnailRequest{negotiated: true, accept: "image/webp;q=0, image/*;q=0.8"}, orig: "jpeg", expect: "jpeg"},
		{name: "webp q=0.5 chooses webp", req: thumbnailRequest{negotiated: true, accept: "image/webp;q=0.5"}, orig: "png", expect: "webp"},
		{name: "invalid q rejected", req: thumbnailRequest{negotiated: true, accept: "image/webp;q=2"}, orig: "jpeg", expect: "jpeg"},
		{name: "scientific q rejected", req: thumbnailRequest{negotiated: true, accept: "image/webp;q=1e-1"}, orig: "jpeg", expect: "jpeg"},
		{name: "plus q rejected", req: thumbnailRequest{negotiated: true, accept: "image/webp;q=+0.5"}, orig: "jpeg", expect: "jpeg"},
		{name: "underscore q rejected", req: thumbnailRequest{negotiated: true, accept: "image/webp;q=0_5"}, orig: "jpeg", expect: "jpeg"},
		{name: "four digit q rejected", req: thumbnailRequest{negotiated: true, accept: "image/webp;q=0.1234"}, orig: "jpeg", expect: "jpeg"},
		{name: "wildcard alone keeps original", req: thumbnailRequest{negotiated: true, accept: "*/*"}, orig: "jpeg", expect: "jpeg"},
		{name: "empty accept keeps original", req: thumbnailRequest{negotiated: true, accept: ""}, orig: "png", expect: "png"},
		{name: "webp original with explicit jpeg accept falls back", req: thumbnailRequest{negotiated: true, accept: "image/jpeg"}, orig: "webp", expect: "jpeg"},
		{name: "webp original with explicit png accept falls back", req: thumbnailRequest{negotiated: true, accept: "image/png"}, orig: "webp", expect: "png"},
		{name: "webp original q=0 overrides wildcard with jpeg", req: thumbnailRequest{negotiated: true, accept: "image/webp;q=0, image/jpeg;q=0.9, */*;q=0.1"}, orig: "webp", expect: "jpeg"},
		{name: "webp original q=0 overrides image wildcard", req: thumbnailRequest{negotiated: true, accept: "image/webp;q=0, image/*;q=0.8"}, orig: "webp", expect: "jpeg"},
		{name: "webp original q=0 prefers higher png q", req: thumbnailRequest{negotiated: true, accept: "image/webp;q=0, image/jpeg;q=0.5, image/png;q=0.9"}, orig: "webp", expect: "png"},
		{name: "webp original with wildcard keeps webp", req: thumbnailRequest{negotiated: true, accept: "image/jpeg, */*;q=0.8"}, orig: "webp", expect: "webp"},
		{name: "duplicate exact ranges use highest valid q", req: thumbnailRequest{negotiated: true, accept: "image/webp;q=0, image/webp;q=0.8"}, orig: "jpeg", expect: "webp"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveThumbnailFormat(tc.req, tc.orig); got != tc.expect {
				t.Errorf("got %q, want %q", got, tc.expect)
			}
		})
	}
}

func TestTransformPictureScalingFormatsAndBounds(t *testing.T) {
	ctx := context.Background()

	t.Run("downscale poster jpeg to 300 and 600 webp", func(t *testing.T) {
		raw := encodeJPEG(t, makeSyntheticImage(900, 1350, false))
		for _, tc := range []struct{ tier, wantW, wantH int }{
			{300, 300, 450},
			{600, 600, 900},
		} {
			out, err := NewPosterLimits(0, 0).transformPicture(ctx, raw, "jpeg", tc.tier, "webp")
			if err != nil {
				t.Fatalf("tier %d: %v", tc.tier, err)
			}
			cfg, err := webp.DecodeConfig(bytes.NewReader(out))
			if err != nil {
				t.Fatalf("tier %d decode config: %v", tc.tier, err)
			}
			if cfg.Width != tc.wantW || cfg.Height != tc.wantH {
				t.Errorf("tier %d got %dx%d, want %dx%d", tc.tier, cfg.Width, cfg.Height, tc.wantW, tc.wantH)
			}
			if len(out) >= 4<<20 {
				t.Errorf("tier %d size %d exceeds 4 MiB cap", tc.tier, len(out))
			}
		}
	})

	t.Run("downscale backdrop png to 1920 webp", func(t *testing.T) {
		raw := encodePNG(t, makeSyntheticImage(2560, 1440, false))
		out, err := NewPosterLimits(0, 0).transformPicture(ctx, raw, "png", 1920, "webp")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := webp.DecodeConfig(bytes.NewReader(out))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Width != 1920 || cfg.Height != 1080 {
			t.Errorf("got %dx%d, want 1920x1080", cfg.Width, cfg.Height)
		}
	})

	t.Run("never upscales and passes through matching original", func(t *testing.T) {
		raw := encodeJPEG(t, makeSyntheticImage(200, 300, false))
		same, err := NewPosterLimits(0, 0).transformPicture(ctx, raw, "jpeg", 600, "jpeg")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(same, raw) {
			t.Error("matching size/format/orientation did not pass original bytes through")
		}
		asWebP, err := NewPosterLimits(0, 0).transformPicture(ctx, raw, "jpeg", 1920, "webp")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := webp.DecodeConfig(bytes.NewReader(asWebP))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Width != 200 || cfg.Height != 300 {
			t.Errorf("upscaled small image to %dx%d, want 200x300", cfg.Width, cfg.Height)
		}
	})

	t.Run("preserves png alpha in webp", func(t *testing.T) {
		raw := encodePNG(t, makeSyntheticImage(400, 200, true))
		out, err := NewPosterLimits(0, 0).transformPicture(ctx, raw, "png", 300, "webp")
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := webp.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatal(err)
		}
		_, _, _, a := decoded.At(5, 5).RGBA()
		if a > 0x6000 {
			t.Errorf("left half alpha was %#x, expected semi-transparent", a)
		}
	})

	t.Run("composites transparent png onto opaque black matte for jpeg", func(t *testing.T) {
		img := image.NewNRGBA(image.Rect(0, 0, 200, 100))
		for y := range 100 {
			for x := range 200 {
				if x < 100 {
					img.SetNRGBA(x, y, color.NRGBA{R: 255, G: 255, B: 255, A: 0})
				} else {
					img.SetNRGBA(x, y, color.NRGBA{R: 255, G: 255, B: 255, A: 128})
				}
			}
		}
		out, err := NewPosterLimits(0, 0).transformPicture(ctx, encodePNG(t, img), "png", 300, "jpeg")
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := jpeg.Decode(bytes.NewReader(out))
		if err != nil {
			t.Fatal(err)
		}
		r0, g0, b0, _ := decoded.At(20, 50).RGBA()
		if r0>>8 > 8 || g0>>8 > 8 || b0>>8 > 8 {
			t.Errorf("fully transparent pixel got RGB=(%d,%d,%d), want matte black", r0>>8, g0>>8, b0>>8)
		}
		r1, g1, b1, _ := decoded.At(150, 50).RGBA()
		if r1>>8 < 100 || r1>>8 > 155 || g1>>8 < 100 || g1>>8 > 155 || b1>>8 < 100 || b1>>8 > 155 {
			t.Errorf("half-transparent white pixel got RGB=(%d,%d,%d), want ~128 over black matte", r1>>8, g1>>8, b1>>8)
		}
	})

	t.Run("rejects encoded output exceeding 4 MiB cache bound", func(t *testing.T) {
		// High-entropy deterministic image whose 1920x1080 PNG exceeds 4 MiB.
		noisy := image.NewNRGBA(image.Rect(0, 0, 1920, 1080))
		var seed uint32 = 0x12345678
		for i := 0; i < len(noisy.Pix); i += 4 {
			seed = seed*1664525 + 1013904223
			noisy.Pix[i] = byte(seed >> 24)
			noisy.Pix[i+1] = byte(seed >> 16)
			noisy.Pix[i+2] = byte(seed >> 8)
			noisy.Pix[i+3] = 255
		}
		var jpg bytes.Buffer
		if err := jpeg.Encode(&jpg, noisy, &jpeg.Options{Quality: 90}); err != nil {
			t.Fatal(err)
		}
		if _, err := NewPosterLimits(0, 0).transformPicture(ctx, jpg.Bytes(), "jpeg", 1920, "png"); !errors.Is(err, errThumbnailTooLarge) {
			t.Errorf("noisy 1920x1080 PNG got err=%v, want errThumbnailTooLarge", err)
		}
	})

	t.Run("applies jpeg exif orientation before scaling", func(t *testing.T) {
		base := encodeJPEG(t, makeSyntheticImage(800, 400, false))
		rotated := injectJPEGOrientation(t, base, 6) // 90 deg CW -> display 400x800
		out, err := NewPosterLimits(0, 0).transformPicture(ctx, rotated, "jpeg", 300, "jpeg")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(out))
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Width != 300 || cfg.Height != 600 {
			t.Errorf("got %dx%d, want 300x600 after EXIF orientation 6", cfg.Width, cfg.Height)
		}
	})

	t.Run("rejects dimension and pixel bombs before decode", func(t *testing.T) {
		if _, err := NewPosterLimits(0, 0).transformPicture(ctx, fakePNGHeader(8193, 10), "png", 300, "webp"); !errors.Is(err, errThumbnailTooLarge) {
			t.Errorf("wide bomb: got %v, want errThumbnailTooLarge", err)
		}
		if _, err := NewPosterLimits(0, 0).transformPicture(ctx, fakePNGHeader(6000, 5000), "png", 300, "webp"); !errors.Is(err, errThumbnailTooLarge) {
			t.Errorf("30MP bomb: got %v, want errThumbnailTooLarge", err)
		}
		if _, err := NewPosterLimits(0, 0).transformPicture(ctx, nil, "png", 300, "webp"); !errors.Is(err, errThumbnailInvalid) {
			t.Errorf("empty input: got %v, want errThumbnailInvalid", err)
		}
		if _, err := NewPosterLimits(0, 0).transformPicture(ctx, []byte("not an image"), "jpeg", 300, "webp"); !errors.Is(err, errThumbnailInvalid) {
			t.Errorf("corrupt input: got %v, want errThumbnailInvalid", err)
		}
	})
}

// A transform holds the decoded picture, the scaled one and the encoder's
// output, and nothing the size of the source's height times the output's width:
// four 4K backdrops at once otherwise take the stream role's whole memory.
func TestTransformPictureAllocationStaysBounded(t *testing.T) {
	var backdrop bytes.Buffer
	if err := jpeg.Encode(&backdrop, image.NewYCbCr(image.Rect(0, 0, 3840, 2160), image.YCbCrSubsampleRatio420), nil); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := NewPosterLimits(0, 0).transformPicture(context.Background(), backdrop.Bytes(), "jpeg", 1920, "webp"); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	// 12 MiB decoded, 8 MiB scaled, and room to spare for the encoder.
	if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 40 {
		t.Errorf("one 3840x2160 transform to 1920 wide allocated %d MiB, want at most 40", got)
	}
}

// The PNG here is a header alone: decoding it would answer invalid, so too large
// means it was refused before anything was decoded.
func TestAPictureOverTheMemoryBudgetIsRefusedFromItsHeader(t *testing.T) {
	limits := NewPosterLimits(0, 0)
	limits.memory = pictures.NewBudget(1 << 20)
	_, err := limits.transformPicture(context.Background(), fakePNGHeader(4000, 3000), "png", 1920, "webp")
	if !errors.Is(err, errThumbnailTooLarge) {
		t.Fatalf("err = %v, want too large", err)
	}
	for _, part := range []string{"4000x3000", "png"} {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("%q does not say %q", err, part)
		}
	}
}

func TestAPictureWaitingForMemoryIsAnsweredBusy(t *testing.T) {
	limits := NewPosterLimits(0, time.Millisecond)
	limits.memory = pictures.NewBudget(64 << 20)
	release, err := limits.memory.Take(context.Background(), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	data := encodePNG(t, makeSyntheticImage(800, 600, false))
	if _, err := limits.transformPicture(context.Background(), data, "png", 300, "webp"); !errors.Is(err, errPosterBusy) {
		t.Fatalf("while the memory is held: %v, want busy", err)
	}
	release()
	if _, err := limits.transformPicture(context.Background(), data, "png", 300, "webp"); err != nil {
		t.Fatalf("once it is free: %v", err)
	}
}

func TestThumbnailCacheLRUAndBounds(t *testing.T) {
	cache := newThumbnailCache(10, 6)
	cache.put("a", thumbnailEntry{data: []byte("1234"), contentType: "image/webp"})
	cache.put("b", thumbnailEntry{data: []byte("5678"), contentType: "image/webp"})
	// Oversized entry must not evict existing items.
	cache.put("huge", thumbnailEntry{data: []byte("1234567"), contentType: "image/webp"})
	if _, ok := cache.get("huge"); ok {
		t.Error("oversized entry was cached")
	}
	// Touch "a" so "b" is evicted when "c" arrives.
	if _, ok := cache.get("a"); !ok {
		t.Fatal("expected a in cache")
	}
	cache.put("c", thumbnailEntry{data: []byte("9012"), contentType: "image/webp"})
	if _, ok := cache.get("b"); ok {
		t.Error("expected least-recently-used b to be evicted")
	}
	if _, ok := cache.get("a"); !ok {
		t.Error("expected recently-used a to remain")
	}
	if _, ok := cache.get("c"); !ok {
		t.Error("expected c to remain")
	}
	if used := cache.bytesUsed(); used != 8 || used > 10 {
		t.Errorf("bytesUsed = %d, want 8", used)
	}
	cache.delete("a")
	if used := cache.bytesUsed(); used != 4 {
		t.Errorf("after delete bytesUsed = %d, want 4", used)
	}
}

func waitForFlightWaiters(t *testing.T, flights *thumbnailFlights, key string, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		flights.mu.Lock()
		got := 0
		if f, ok := flights.pending[key]; ok {
			got = f.waiters
		}
		flights.mu.Unlock()
		if got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d waiters on %q (last saw %d)", want, key, got)
		}
		runtime.Gosched()
	}
}

func TestThumbnailFlightsCoalesceAndCancel(t *testing.T) {
	flights := newThumbnailFlights()
	started := make(chan struct{})
	release := make(chan struct{})
	var runs atomic.Int32

	var wg sync.WaitGroup
	results := make(chan thumbnailEntry, 5)
	for range 5 {
		wg.Go(func() {
			entry, err := flights.do(context.Background(), "same", func(context.Context) (thumbnailEntry, error) {
				if runs.Add(1) == 1 {
					close(started)
				}
				<-release
				return thumbnailEntry{data: []byte("ok"), contentType: "image/webp"}, nil
			})
			if err != nil {
				t.Errorf("unexpected err: %v", err)
			}
			results <- entry
		})
	}
	<-started
	waitForFlightWaiters(t, flights, "same", 5)

	// An already-cancelled caller returns immediately without disturbing the flight.
	preCanceled, preCancel := context.WithCancel(context.Background())
	preCancel()
	if _, err := flights.do(preCanceled, "same", func(context.Context) (thumbnailEntry, error) {
		t.Error("already-cancelled caller started a second flight")
		return thumbnailEntry{}, nil
	}); !errors.Is(err, context.Canceled) {
		t.Errorf("already-cancelled caller got %v, want context.Canceled", err)
	}

	// A live waiter that cancels leaves immediately without aborting the flight.
	waitCtx, cancel := context.WithCancel(context.Background())
	waitDone := make(chan error, 1)
	go func() {
		_, err := flights.do(waitCtx, "same", func(context.Context) (thumbnailEntry, error) {
			t.Error("cancelled waiter started a second flight")
			return thumbnailEntry{}, nil
		})
		waitDone <- err
	}()
	waitForFlightWaiters(t, flights, "same", 6)
	cancel()
	if err := <-waitDone; !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled waiter got %v, want context.Canceled", err)
	}

	close(release)
	wg.Wait()
	if got := runs.Load(); got != 1 {
		t.Errorf("flight ran %d times, want 1", got)
	}
}

func TestThumbnailFlightsPanicRecovery(t *testing.T) {
	flights := newThumbnailFlights()
	started := make(chan struct{})
	proceed := make(chan struct{})

	errs := make(chan error, 3)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			_, err := flights.do(context.Background(), "panic-key", func(context.Context) (thumbnailEntry, error) {
				close(started)
				<-proceed
				panic("boom")
			})
			errs <- err
		})
	}
	<-started
	waitForFlightWaiters(t, flights, "panic-key", 3)
	close(proceed)
	wg.Wait()
	close(errs)
	for err := range errs {
		if !errors.Is(err, errThumbnailPanic) {
			t.Errorf("panicking flight waiter got %v, want errThumbnailPanic", err)
		}
	}

	// Subsequent request for the same key must succeed cleanly.
	entry, err := flights.do(context.Background(), "panic-key", func(context.Context) (thumbnailEntry, error) {
		return thumbnailEntry{data: []byte("recovered"), contentType: "image/webp"}, nil
	})
	if err != nil || string(entry.data) != "recovered" {
		t.Errorf("follow-up flight got (%q, %v), want (recovered, nil)", entry.data, err)
	}
}

func TestThumbnailFlightsCancelsWhenLastWaiterLeaves(t *testing.T) {
	flights := newThumbnailFlights()
	flightCanceled := make(chan struct{})
	started := make(chan struct{})

	waitCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := flights.do(waitCtx, "cancel-key", func(ctx context.Context) (thumbnailEntry, error) {
			close(started)
			<-ctx.Done()
			close(flightCanceled)
			return thumbnailEntry{}, ctx.Err()
		})
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("waiter got %v, want context.Canceled", err)
	}
	<-flightCanceled

	// A new caller immediately succeeds instead of joining the canceled flight.
	entry, err := flights.do(context.Background(), "cancel-key", func(context.Context) (thumbnailEntry, error) {
		return thumbnailEntry{data: []byte("fresh"), contentType: "image/webp"}, nil
	})
	if err != nil || string(entry.data) != "fresh" {
		t.Errorf("fresh caller got (%q, %v), want (fresh, nil)", entry.data, err)
	}
}

func TestMakeThumbnailAcquiresTransformBeforeReading(t *testing.T) {
	limits := NewPosterLimits(4, 2*time.Second)
	// Occupy all transform slots.
	for range thumbnailWorkers {
		limits.transforms <- struct{}{}
	}
	var opened atomic.Int32
	counting := &countingOpenStore{opened: &opened}
	poster := collection.PictureFile{Location: "made", Key: "metadata/posters/t/a.jpg", Version: "v1", Immutable: true}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := limits.makeThumbnail(ctx, counting, poster, thumbnailRequest{width: 300, format: "webp"}, "k")
	if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, errPosterBusy) {
		t.Errorf("got err=%v, want deadline/busy", err)
	}
	if got := opened.Load(); got != 0 {
		t.Errorf("store.Open was called %d times while all transform slots were busy, want 0", got)
	}
}

func TestMakeThumbnailMutableChecksStoreDespiteInnerCache(t *testing.T) {
	films := store.NewPosix(t.TempDir())
	raw := encodeJPEG(t, makeSyntheticImage(400, 600, false))
	key := "metadata/posters/t/poster.jpg"
	if err := films.Put(context.Background(), key, bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	obj, err := films.Stat(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	poster := collection.PictureFile{Location: "films", Key: key, Version: obj.ETag}
	limits := NewPosterLimits(4, 2*time.Second)
	request := thumbnailRequest{width: 300, format: "webp"}
	cacheKey := thumbnailCacheKey(poster, request)
	limits.cache.put(cacheKey, thumbnailEntry{data: []byte("stale"), contentType: "image/webp"})

	// Replace file on disk before makeThumbnail runs; it must NOT short-circuit on inner cache.
	newer := encodeJPEG(t, makeSyntheticImage(420, 630, false))
	if err := films.Put(context.Background(), key, bytes.NewReader(newer)); err != nil {
		t.Fatal(err)
	}
	if _, err := limits.makeThumbnail(context.Background(), films, poster, request, cacheKey); !errors.Is(err, store.ErrChanged) {
		t.Errorf("mutable makeThumbnail returned %v, want store.ErrChanged", err)
	}
}

type countingOpenStore struct{ opened *atomic.Int32 }

func (s *countingOpenStore) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	s.opened.Add(1)
	return nil, store.Object{}, store.ErrNotFound
}
func (s *countingOpenStore) ReadRange(context.Context, string, int64, int64, string) ([]byte, error) {
	return nil, store.ErrNotFound
}
func (s *countingOpenStore) Stat(context.Context, string) (store.Object, error) {
	return store.Object{}, store.ErrNotFound
}
func (s *countingOpenStore) List(context.Context, string) ([]store.Object, []store.Skipped, error) {
	return nil, nil, nil
}
func (s *countingOpenStore) Put(context.Context, string, io.Reader) error { return nil }
func (s *countingOpenStore) Delete(context.Context, string) error         { return nil }
func (s *countingOpenStore) Holds(context.Context) (bool, error)          { return true, nil }

func newTestPictureServer(t *testing.T, files store.Store, location string, lookup pictureLookup) *Server {
	t.Helper()
	server, err := New(&Dependencies{
		Role:    "stream",
		Stores:  map[string]store.Store{location: files},
		Posters: NewPosterLimits(0, 0),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Replace nothing globally; call getPicture directly in unit tests via server helper.
	_ = lookup
	return server
}

func TestSendThumbnailHTTPContractsAndCache(t *testing.T) {
	raw := encodeJPEG(t, makeSyntheticImage(800, 1200, false))
	digest := fmt.Sprintf("%x", sha256.Sum256(raw))

	t.Run("unparameterized stays original even with webp accept", func(t *testing.T) {
		made := store.NewPosix(t.TempDir())
		key := "metadata/posters/title/" + digest + ".jpg"
		if err := made.Put(context.Background(), key, bytes.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
		picture := collection.PictureFile{Location: "made", Key: key, Version: digest, Immutable: true}
		server := newTestPictureServer(t, made, "made", nil)
		lookup := func(context.Context, *pgxpool.Pool, string) (collection.PictureFile, error) { return picture, nil }

		req := httptest.NewRequest(http.MethodGet, "/api/stream/v1/pictures/title/poster/"+picture.Digest(), nil)
		req.Header.Set("Accept", "image/webp")
		rec := httptest.NewRecorder()
		thumb, ok := parseThumbnailQuery(req.URL.RawQuery, req.Header.Get("Accept"))
		if !ok || thumb.requested {
			t.Fatalf("unexpected thumb query parse: %+v, %v", thumb, ok)
		}
		server.sendPicture(rec, req, "getPicture", map[string]string{"titleId": "title", "kind": "poster", "pictureVersion": picture.Digest()}, lookup)
		if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), raw) {
			t.Fatalf("got %d (%d bytes), want 200 with original %d bytes", rec.Code, rec.Body.Len(), len(raw))
		}
		if rec.Header().Get("Vary") != "" {
			t.Errorf("unparameterized response unexpectedly set Vary: %q", rec.Header().Get("Vary"))
		}
		if rec.Header().Get("ETag") != "" {
			t.Errorf("unparameterized response unexpectedly set ETag: %q", rec.Header().Get("ETag"))
		}
	})

	t.Run("negotiated w=300 sets vary and immutable cache, explicit format omits vary", func(t *testing.T) {
		made := store.NewPosix(t.TempDir())
		key := "metadata/posters/title/" + digest + ".jpg"
		if err := made.Put(context.Background(), key, bytes.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
		picture := collection.PictureFile{Location: "made", Key: key, Version: digest, Immutable: true}
		server := newTestPictureServer(t, made, "made", nil)
		lookup := func(context.Context, *pgxpool.Pool, string) (collection.PictureFile, error) { return picture, nil }

		// Negotiated WebP
		req := httptest.NewRequest(http.MethodGet, "/?w=300", nil)
		req.Header.Set("Accept", "image/avif,image/webp,*/*;q=0.8")
		thumb, ok := parseThumbnailQuery(req.URL.RawQuery, req.Header.Get("Accept"))
		if !ok {
			t.Fatal("failed to parse query")
		}
		rec := httptest.NewRecorder()
		server.sendThumbnail(rec, req, "getPicture", map[string]string{"titleId": "title", "kind": "poster", "pictureVersion": picture.Digest()}, lookup, thumb)
		if rec.Code != http.StatusOK {
			t.Fatalf("got %d %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Content-Type"); got != "image/webp" {
			t.Errorf("Content-Type = %q, want image/webp", got)
		}
		if got := rec.Header().Get("Vary"); got != "Accept" {
			t.Errorf("Vary = %q, want Accept", got)
		}
		if got := rec.Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
			t.Errorf("Cache-Control = %q", got)
		}
		if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(rec.Body.Len()) {
			t.Errorf("Content-Length = %q, want %d", got, rec.Body.Len())
		}
		if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Errorf("X-Content-Type-Options = %q", got)
		}
		cfg, err := webp.DecodeConfig(bytes.NewReader(rec.Body.Bytes()))
		if err != nil || cfg.Width != 300 || cfg.Height != 450 {
			t.Errorf("decoded %dx%d err=%v, want 300x450", cfg.Width, cfg.Height, err)
		}
		webpBytes := append([]byte(nil), rec.Body.Bytes()...)

		// Remove backing file: immutable cache hit must still serve without touching the store.
		if err := made.Delete(context.Background(), key); err != nil {
			t.Fatal(err)
		}
		reqExplicit := httptest.NewRequest(http.MethodGet, "/?w=300&format=webp", nil)
		thumbExplicit, _ := parseThumbnailQuery(reqExplicit.URL.RawQuery, "")
		recExplicit := httptest.NewRecorder()
		server.sendThumbnail(recExplicit, reqExplicit, "getPicture", map[string]string{"titleId": "title", "kind": "poster", "pictureVersion": picture.Digest()}, lookup, thumbExplicit)
		if recExplicit.Code != http.StatusOK || !bytes.Equal(recExplicit.Body.Bytes(), webpBytes) {
			t.Fatalf("explicit cache hit got %d (%d bytes), want 200 with cached %d bytes", recExplicit.Code, recExplicit.Body.Len(), len(webpBytes))
		}
		if got := recExplicit.Header().Get("Vary"); got != "" {
			t.Errorf("explicit format response set Vary: %q, want empty", got)
		}
	})

	t.Run("mutable picture replacement invalidates cached thumbnail", func(t *testing.T) {
		films := store.NewPosix(t.TempDir())
		key := "metadata/posters/title/poster.jpg"
		if err := films.Put(context.Background(), key, bytes.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
		obj, err := films.Stat(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		picture := collection.PictureFile{Location: "films", Key: key, Version: obj.ETag}
		server := newTestPictureServer(t, films, "films", nil)
		lookup := func(context.Context, *pgxpool.Pool, string) (collection.PictureFile, error) { return picture, nil }

		req := httptest.NewRequest(http.MethodGet, "/?w=300&format=webp", nil)
		thumb, _ := parseThumbnailQuery(req.URL.RawQuery, "")
		rec := httptest.NewRecorder()
		server.sendThumbnail(rec, req, "getPicture", map[string]string{"titleId": "title", "kind": "poster", "pictureVersion": picture.Digest()}, lookup, thumb)
		if rec.Code != http.StatusOK {
			t.Fatalf("initial thumbnail got %d", rec.Code)
		}

		// Replace file on disk; next request must refuse as picture-not-found.
		newer := encodeJPEG(t, makeSyntheticImage(810, 1215, false))
		if err := films.Put(context.Background(), key, bytes.NewReader(newer)); err != nil {
			t.Fatal(err)
		}
		recAfter := httptest.NewRecorder()
		server.sendThumbnail(recAfter, req, "getPicture", map[string]string{"titleId": "title", "kind": "poster", "pictureVersion": picture.Digest()}, lookup, thumb)
		assertRefusal(t, recAfter, http.StatusNotFound, "picture-not-found", "reload")
	})

	t.Run("multiple accept headers joined", func(t *testing.T) {
		made := store.NewPosix(t.TempDir())
		key := "metadata/posters/title/" + digest + ".jpg"
		if err := made.Put(context.Background(), key, bytes.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
		picture := collection.PictureFile{Location: "made", Key: key, Version: digest, Immutable: true}
		server := newTestPictureServer(t, made, "made", nil)
		lookup := func(context.Context, *pgxpool.Pool, string) (collection.PictureFile, error) { return picture, nil }

		req := httptest.NewRequest(http.MethodGet, "/?w=300", nil)
		req.Header.Add("Accept", "image/avif")
		req.Header.Add("Accept", "image/webp")
		thumb, ok := parseThumbnailQuery(req.URL.RawQuery, strings.Join(req.Header.Values("Accept"), ", "))
		if !ok {
			t.Fatal("failed to parse query")
		}
		rec := httptest.NewRecorder()
		server.sendThumbnail(rec, req, "getPicture", map[string]string{"titleId": "title", "kind": "poster", "pictureVersion": picture.Digest()}, lookup, thumb)
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/webp" || rec.Header().Get("Vary") != "Accept" {
			t.Fatalf("got %d type=%q vary=%q, want 200 image/webp Vary: Accept", rec.Code, rec.Header().Get("Content-Type"), rec.Header().Get("Vary"))
		}
	})

	t.Run("invalid width and format without w refused before database lookup", func(t *testing.T) {
		server, err := New(&Dependencies{Role: "stream", Posters: NewPosterLimits(0, 0)})
		if err != nil {
			t.Fatal(err)
		}
		server.Ready()
		for _, q := range []string{"?w=500", "?format=webp"} {
			req := httptest.NewRequest(http.MethodGet, "/api/stream/v1/pictures/00000000-0000-4000-8000-000000000000/poster/"+strings.Repeat("A", 43)+q, nil)
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
			assertRefusal(t, rec, http.StatusBadRequest, "invalid-request", "update-app")
		}
	})

	t.Run("oversized input refused cleanly", func(t *testing.T) {
		oversized := &bigStatStore{size: maxThumbnailInputBytes + 1}
		picture := collection.PictureFile{Location: "made", Key: "metadata/posters/title/big.png", Version: "v1", Immutable: true}
		server := newTestPictureServer(t, oversized, "made", nil)
		lookup := func(context.Context, *pgxpool.Pool, string) (collection.PictureFile, error) { return picture, nil }
		req := httptest.NewRequest(http.MethodGet, "/?w=300&format=webp", nil)
		thumb, _ := parseThumbnailQuery(req.URL.RawQuery, "")
		rec := httptest.NewRecorder()
		server.sendThumbnail(rec, req, "getPicture", map[string]string{"titleId": "title", "kind": "poster", "pictureVersion": picture.Digest()}, lookup, thumb)
		assertRefusal(t, rec, http.StatusInternalServerError, "failed", "retry")
	})
}

type bigStatStore struct{ size int64 }

func (s *bigStatStore) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return io.NopCloser(bytes.NewReader(nil)), store.Object{Size: s.size}, nil
}
func (s *bigStatStore) ReadRange(context.Context, string, int64, int64, string) ([]byte, error) {
	return nil, store.ErrNotFound
}
func (s *bigStatStore) Stat(context.Context, string) (store.Object, error) {
	return store.Object{Size: s.size}, nil
}
func (s *bigStatStore) List(context.Context, string) ([]store.Object, []store.Skipped, error) {
	return nil, nil, nil
}
func (s *bigStatStore) Put(context.Context, string, io.Reader) error { return nil }
func (s *bigStatStore) Delete(context.Context, string) error         { return nil }
func (s *bigStatStore) Holds(context.Context) (bool, error)          { return true, nil }

// A file's name says nothing about what is in it: pictures saved beside films
// are sometimes PNG data in a file named .jpg.
func TestPictureFormatFollowsTheBytesNotTheName(t *testing.T) {
	source := makeSyntheticImage(800, 1200, false)
	films := store.NewPosix(t.TempDir())
	send := func(t *testing.T, raw []byte, query, accept string) *httptest.ResponseRecorder {
		t.Helper()
		key := "poster.jpg"
		if err := films.Put(context.Background(), key, bytes.NewReader(raw)); err != nil {
			t.Fatal(err)
		}
		object, err := films.Stat(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		picture := collection.PictureFile{Location: "films", Key: key, Version: object.ETag}
		server := newTestPictureServer(t, films, "films", nil)
		lookup := func(context.Context, *pgxpool.Pool, string) (collection.PictureFile, error) { return picture, nil }
		params := map[string]string{"titleId": "title", "kind": "poster", "pictureVersion": picture.Digest()}
		request := httptest.NewRequest(http.MethodGet, "/"+query, nil)
		thumb, ok := parseThumbnailQuery(request.URL.RawQuery, accept)
		if !ok {
			t.Fatalf("query %q refused", query)
		}
		recorder := httptest.NewRecorder()
		if thumb.requested {
			server.sendThumbnail(recorder, request, "getPicture", params, lookup, thumb)
		} else {
			server.sendPicture(recorder, request, "getPicture", params, lookup)
		}
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s got %d %s", query, recorder.Code, recorder.Body.String())
		}
		return recorder
	}

	asPNG := encodePNG(t, source)
	for _, test := range []struct{ query, accept, want string }{
		{"", "", "image/png"},
		{"?w=300", "", "image/png"},
		{"?w=300", "image/webp", "image/webp"},
		{"?w=300&format=jpeg", "", "image/jpeg"},
	} {
		got := send(t, asPNG, test.query, test.accept)
		if contentType := got.Header().Get("Content-Type"); contentType != test.want {
			t.Errorf("PNG in a .jpg, %q Accept %q: Content-Type = %q, want %q", test.query, test.accept, contentType, test.want)
		}
		if sniffed := http.DetectContentType(got.Body.Bytes()); sniffed != test.want {
			t.Errorf("PNG in a .jpg, %q Accept %q: sent %q, want %q", test.query, test.accept, sniffed, test.want)
		}
	}

	// A file that is no picture is never declared as what its bytes look like: this route takes no sign-in.
	got := send(t, []byte("<html><script>alert(1)</script></html>"), "", "")
	if contentType := got.Header().Get("Content-Type"); contentType != "image/jpeg" {
		t.Errorf("HTML in a .jpg: Content-Type = %q, want image/jpeg", contentType)
	}
}
