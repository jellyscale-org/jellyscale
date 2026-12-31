//go:build integration

package finding_test

import (
	"bytes"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"strconv"
	"testing"

	"golang.org/x/image/webp"
)

func largeArtwork(w, h int) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x * 255) / max(1, w-1)),
				G: uint8((y * 255) / max(1, h-1)),
				B: uint8(((x ^ y) * 3) & 0xff),
				A: 255,
			})
		}
	}
	return img
}

func getWithAccept(t *testing.T, base, accept, path string) answer {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, base+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	response, err := appClient.Do(req)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return answer{status: response.StatusCode, header: response.Header, body: body}
}

func TestPictureThumbnailsEndToEnd(t *testing.T) {
	deploy := started(t)

	var posterBuf bytes.Buffer
	if err := jpeg.Encode(&posterBuf, largeArtwork(1200, 1800), &jpeg.Options{Quality: 92}); err != nil {
		t.Fatal(err)
	}
	posterOrig := posterBuf.Bytes()

	var wideBuf bytes.Buffer
	if err := png.Encode(&wideBuf, largeArtwork(2560, 1440)); err != nil {
		t.Fatal(err)
	}
	wideOrig := wideBuf.Bytes()

	deploy.put("Quiet Coast (1961).mkv")
	deploy.putContent("Quiet Coast (1961).jpg", posterOrig)
	deploy.putContent("Quiet Coast (1961)-fanart.png", wideOrig)
	deploy.scan()
	stream := deploy.startStream()

	coastID := deploy.titleID("films", "Quiet Coast", "")
	posterLink := deploy.posterOf("films", coastID)
	wideObj := deploy.wideOf("films", coastID)
	wideLink, _ := wideObj["link"].(string)
	if posterLink == "" || wideLink == "" {
		t.Fatalf("missing artwork links: poster=%q wide=%q", posterLink, wideLink)
	}

	// Unparameterized request stays exact original even with Accept: image/webp.
	wantPoster(t, "unparameterized poster with webp Accept", getWithAccept(t, stream, "image/webp", posterLink), posterOrig, "image/jpeg")

	// Explicit WebP tier on poster.
	got300 := getWithAccept(t, stream, "", posterLink+"?w=300&format=webp")
	if got300.status != http.StatusOK || got300.header.Get("Content-Type") != "image/webp" {
		t.Fatalf("w=300&format=webp: status=%d type=%q body=%s", got300.status, got300.header.Get("Content-Type"), got300.body)
	}
	if got300.header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Errorf("Cache-Control = %q", got300.header.Get("Cache-Control"))
	}
	if got300.header.Get("Vary") != "" {
		t.Errorf("explicit format set Vary: %q", got300.header.Get("Vary"))
	}
	if got300.header.Get("Content-Length") != strconv.Itoa(len(got300.body)) {
		t.Errorf("Content-Length = %q, want %d", got300.header.Get("Content-Length"), len(got300.body))
	}
	if len(got300.body) >= 4<<20 {
		t.Errorf("thumbnail size %d exceeds 4 MiB", len(got300.body))
	}
	cfg300, err := webp.DecodeConfig(bytes.NewReader(got300.body))
	if err != nil || cfg300.Width != 300 || cfg300.Height != 450 {
		t.Errorf("w=300 decoded %dx%d err=%v, want 300x450", cfg300.Width, cfg300.Height, err)
	}

	// Header-negotiated WebP tier on wide backdrop.
	got1920 := getWithAccept(t, stream, "image/avif,image/webp,*/*;q=0.8", wideLink+"?w=1920")
	if got1920.status != http.StatusOK || got1920.header.Get("Content-Type") != "image/webp" {
		t.Fatalf("w=1920 negotiated: status=%d type=%q body=%s", got1920.status, got1920.header.Get("Content-Type"), got1920.body)
	}
	if got1920.header.Get("Vary") != "Accept" {
		t.Errorf("negotiated w=1920 Vary = %q, want Accept", got1920.header.Get("Vary"))
	}
	if len(got1920.body) >= 4<<20 {
		t.Errorf("backdrop thumbnail size %d exceeds 4 MiB", len(got1920.body))
	}
	cfg1920, err := webp.DecodeConfig(bytes.NewReader(got1920.body))
	if err != nil || cfg1920.Width != 1920 || cfg1920.Height != 1080 {
		t.Errorf("w=1920 decoded %dx%d err=%v, want 1920x1080", cfg1920.Width, cfg1920.Height, err)
	}

	// Negotiated fallback without image/webp stays original format and sets Vary: Accept.
	gotFallback := getWithAccept(t, stream, "image/jpeg", posterLink+"?w=600")
	if gotFallback.status != http.StatusOK || gotFallback.header.Get("Content-Type") != "image/jpeg" || gotFallback.header.Get("Vary") != "Accept" {
		t.Fatalf("w=600 fallback: status=%d type=%q vary=%q", gotFallback.status, gotFallback.header.Get("Content-Type"), gotFallback.header.Get("Vary"))
	}
	cfg600, err := jpeg.DecodeConfig(bytes.NewReader(gotFallback.body))
	if err != nil || cfg600.Width != 600 || cfg600.Height != 900 {
		t.Errorf("w=600 decoded %dx%d err=%v, want 600x900", cfg600.Width, cfg600.Height, err)
	}

	// Unlisted width, unsupported format, and format without w are refused with 400 invalid-request.
	wantRefused(t, "unlisted width", getAt(t, stream, "", posterLink+"?w=500"), http.StatusBadRequest, "invalid-request", "update-app")
	wantRefused(t, "unsupported format", getAt(t, stream, "", posterLink+"?w=300&format=avif"), http.StatusBadRequest, "invalid-request", "update-app")
	wantRefused(t, "format without w", getAt(t, stream, "", posterLink+"?format=webp"), http.StatusBadRequest, "invalid-request", "update-app")

	// Repeated Accept headers are joined per RFC 9110.
	multiReq, err := http.NewRequest(http.MethodGet, stream+posterLink+"?w=300", nil)
	if err != nil {
		t.Fatal(err)
	}
	multiReq.Header.Add("Accept", "image/avif")
	multiReq.Header.Add("Accept", "image/webp")
	multiResp, err := appClient.Do(multiReq)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(multiResp.Body)
	_ = multiResp.Body.Close()
	if multiResp.StatusCode != http.StatusOK || multiResp.Header.Get("Content-Type") != "image/webp" || multiResp.Header.Get("Vary") != "Accept" {
		t.Errorf("repeated Accept headers: status=%d type=%q vary=%q, want 200 image/webp Vary: Accept",
			multiResp.StatusCode, multiResp.Header.Get("Content-Type"), multiResp.Header.Get("Vary"))
	}

	// Replacing the local poster invalidates the cached thumbnail link.
	var replacement bytes.Buffer
	if err := jpeg.Encode(&replacement, largeArtwork(900, 1350), &jpeg.Options{Quality: 85}); err != nil {
		t.Fatal(err)
	}
	deploy.replace("Quiet Coast (1961).jpg", replacement.Bytes())
	wantRefused(t, "replaced poster cached thumbnail", getAt(t, stream, "", posterLink+"?w=300&format=webp"), http.StatusNotFound, "picture-not-found", "reload")
}
