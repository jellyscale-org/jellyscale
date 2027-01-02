package pictures

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"runtime"
	"testing"

	"golang.org/x/image/webp"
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

func TestTransformScalingFormatsAndBounds(t *testing.T) {
	ctx := context.Background()

	t.Run("downscale poster jpeg to 300 and 600 webp", func(t *testing.T) {
		raw := encodeJPEG(t, makeSyntheticImage(900, 1350, false))
		for _, tc := range []struct{ tier, wantW, wantH int }{
			{300, 300, 450},
			{600, 600, 900},
		} {
			out, err := Transform(ctx, raw, tc.tier, "webp", NewBudget(Memory).Take)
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
		out, err := Transform(ctx, raw, 1920, "webp", NewBudget(Memory).Take)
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
		same, err := Transform(ctx, raw, 600, "jpeg", NewBudget(Memory).Take)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(same, raw) {
			t.Error("matching size/format/orientation did not pass original bytes through")
		}
		asWebP, err := Transform(ctx, raw, 1920, "webp", NewBudget(Memory).Take)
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
		out, err := Transform(ctx, raw, 300, "webp", NewBudget(Memory).Take)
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
		out, err := Transform(ctx, encodePNG(t, img), 300, "jpeg", NewBudget(Memory).Take)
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
		if _, err := Transform(ctx, jpg.Bytes(), 1920, "png", NewBudget(Memory).Take); !errors.Is(err, ErrTooLarge) {
			t.Errorf("noisy 1920x1080 PNG got err=%v, want ErrTooLarge", err)
		}
	})

	t.Run("applies jpeg exif orientation before scaling", func(t *testing.T) {
		base := encodeJPEG(t, makeSyntheticImage(800, 400, false))
		rotated := injectJPEGOrientation(t, base, 6) // 90 deg CW -> display 400x800
		out, err := Transform(ctx, rotated, 300, "jpeg", NewBudget(Memory).Take)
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
		if _, err := Transform(ctx, fakePNGHeader(8193, 10), 300, "webp", NewBudget(Memory).Take); !errors.Is(err, ErrTooLarge) {
			t.Errorf("wide bomb: got %v, want ErrTooLarge", err)
		}
		if _, err := Transform(ctx, fakePNGHeader(6000, 5000), 300, "webp", NewBudget(Memory).Take); !errors.Is(err, ErrTooLarge) {
			t.Errorf("30MP bomb: got %v, want ErrTooLarge", err)
		}
		if _, err := Transform(ctx, nil, 300, "webp", NewBudget(Memory).Take); !errors.Is(err, ErrInvalid) {
			t.Errorf("empty input: got %v, want ErrInvalid", err)
		}
		if _, err := Transform(ctx, []byte("not an image"), 300, "webp", NewBudget(Memory).Take); !errors.Is(err, ErrInvalid) {
			t.Errorf("corrupt input: got %v, want ErrInvalid", err)
		}
	})
}

// A transform holds the decoded picture, the scaled one and the encoder's
// output, and nothing the size of the source's height times the output's width:
// four 4K backdrops at once otherwise take the stream role's whole memory.
func TestTransformAllocationStaysBounded(t *testing.T) {
	var backdrop bytes.Buffer
	if err := jpeg.Encode(&backdrop, image.NewYCbCr(image.Rect(0, 0, 3840, 2160), image.YCbCrSubsampleRatio420), nil); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := Transform(context.Background(), backdrop.Bytes(), 1920, "webp", NewBudget(Memory).Take); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	// 12 MiB decoded, 8 MiB scaled, and room to spare for the encoder.
	if got := (after.TotalAlloc - before.TotalAlloc) >> 20; got > 40 {
		t.Errorf("one 3840x2160 transform to 1920 wide allocated %d MiB, want at most 40", got)
	}
}
