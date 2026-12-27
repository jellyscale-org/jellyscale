//go:build integration

package finding_test

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"
)

// wideLink is the shape of every wide picture's link.
var wideLink = regexp.MustCompile(`^/api/stream/v1/pictures/[0-9a-f-]{36}/wide/[A-Za-z0-9_-]{43}$`)

// sized is a canvas of one colour; two shades are two pictures.
func sized(width, height int, shade uint8) image.Image {
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	for x := range width {
		for y := range height {
			canvas.Set(x, y, color.RGBA{R: shade, G: 255 - shade, B: 64, A: 255})
		}
	}
	return canvas
}

func pngOf(t *testing.T, width, height int, shade uint8) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := png.Encode(&out, sized(width, height, shade)); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func jpegOf(t *testing.T, width, height int, shade uint8) []byte {
	t.Helper()
	var out bytes.Buffer
	if err := jpeg.Encode(&out, sized(width, height, shade), nil); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// wideOf is the wide picture the list of a kind gives a title, nil for null.
func (deploy *deployment) wideOf(kind, id string) map[string]any {
	deploy.t.Helper()
	for _, entry := range deploy.all(kind, "name", "asc", 0) {
		if entry["id"] != id {
			continue
		}
		given, present := entry["widePicture"]
		if !present {
			deploy.t.Fatalf("the %s entry %s has no widePicture field", kind, id)
		}
		found, _ := given.(map[string]any)
		return found
	}
	deploy.t.Fatalf("the %s list has no title %s", kind, id)
	return nil
}

// wantWide fails unless the title has a wide picture of the size and lettering,
// the same in its list and its details, and returns its link.
func (deploy *deployment) wantWide(kind, id string, width, height int, lettering bool) string {
	deploy.t.Helper()
	found := deploy.wideOf(kind, id)
	link, _ := found["link"].(string)
	if !wideLink.MatchString(link) {
		deploy.t.Fatalf("title %s has the wide picture %v, want a link naming the title, the kind and a digest", id, found)
	}
	want := map[string]any{"link": link, "width": float64(width), "height": float64(height), "lettering": lettering}
	same(deploy.t, "the wide picture in the list", found, asJSON(deploy.t, want))
	same(deploy.t, "the wide picture in the details", deploy.details(id)["widePicture"], asJSON(deploy.t, want))
	return link
}

// A film and a show show the background kept beside them, as Radarr and Sonarr
// write it, which loads without a sign-in at a link that changes with the
// picture. Every link that names no current wide picture is refused alike.
func TestAFilmAndAShowShowTheWidePictureKeptBesideThem(t *testing.T) {
	deploy := started(t)
	coast, harbour, newer, poster := jpegOf(t, 64, 36, 10), pngOf(t, 48, 20, 130), jpegOf(t, 80, 45, 190), picture(t, 70)
	deploy.put("Quiet Coast (1961)/Quiet Coast (1961).mkv", "Bare Field (2000).mkv",
		"Harbour (2012)/Season 01/Harbour (2012) - S01E01.mkv")
	deploy.putContent("Quiet Coast (1961)/fanart.jpg", coast)
	deploy.putContent("Quiet Coast (1961)/poster.jpg", poster)
	deploy.putContent("Harbour (2012)/fanart.png", harbour)
	deploy.scan()
	stream := deploy.startStream()

	coastID, bareID := deploy.titleID("films", "Quiet Coast", ""), deploy.titleID("films", "Bare Field", "")
	harbourID := deploy.titleID("shows", "Harbour", "")
	link := deploy.wantWide("films", coastID, 64, 36, false)
	showLink := deploy.wantWide("shows", harbourID, 48, 20, false)
	if found := deploy.wideOf("films", bareID); found != nil || deploy.details(bareID)["widePicture"] != nil {
		t.Errorf("a film with no wide picture is given %v, want null", found)
	}

	wantPoster(t, "a film's wide picture with no sign-in", getAt(t, stream, "", link), coast, "image/jpeg")
	wantPoster(t, "a show's wide picture with a credential that signs nobody in", getAt(t, stream, "not-a-credential", showLink), harbour, "image/png")
	wantRefused(t, "a wide picture asked of the api role", getAt(t, deploy.base, "", link), http.StatusNotFound, "not-offered", "ask-operator")

	digest := link[strings.LastIndex(link, "/")+1:]
	posterLink := deploy.posterOf("films", coastID)
	misses := map[string]string{
		"another kind":                 "/api/stream/v1/pictures/" + coastID + "/logo/" + digest,
		"a title with no wide picture": "/api/stream/v1/pictures/" + bareID + "/wide/" + digest,
		"an unknown title":             "/api/stream/v1/pictures/00000000-0000-4000-8000-000000000000/wide/" + digest,
		"an id that is no title's":     "/api/stream/v1/pictures/not-an-id/wide/" + digest,
		"a wrong version":              strings.TrimSuffix(link, digest) + strings.Repeat("A", 43),
		"the poster's version":         strings.TrimSuffix(link, digest) + posterLink[strings.LastIndex(posterLink, "/")+1:],
	}
	for what, missed := range misses {
		wantRefused(t, what, getAt(t, stream, "", missed), http.StatusNotFound, "picture-not-found", "reload")
	}
	wantRefused(t, "the old 2-segment poster link", getAt(t, stream, "", "/api/stream/v1/pictures/"+coastID+"/"+digest),
		http.StatusNotFound, "not-offered", "ask-operator")

	deploy.replace("Quiet Coast (1961)/fanart.jpg", newer)
	wantRefused(t, "a wide picture whose file changed since the scan", getAt(t, stream, "", link), http.StatusNotFound, "picture-not-found", "reload")
	deploy.remove("Harbour (2012)/fanart.png")
	deploy.scan()
	newLink := deploy.wantWide("films", coastID, 80, 45, false)
	if newLink == link {
		t.Errorf("after its picture changed, the link is still %q", link)
	}
	wantPoster(t, "the changed wide picture", getAt(t, stream, "", newLink), newer, "image/jpeg")
	if found := deploy.wideOf("shows", harbourID); found != nil {
		t.Errorf("a show whose wide picture is gone is given %v, want null", found)
	}
	wantRefused(t, "a wide picture that is gone", getAt(t, stream, "", showLink), http.StatusNotFound, "picture-not-found", "reload")

	deploy.remove("Quiet Coast (1961)/Quiet Coast (1961).mkv")
	deploy.scan()
	wantRefused(t, "a hidden title's wide picture", getAt(t, stream, "", newLink), http.StatusNotFound, "picture-not-found", "reload")
}

// A wide picture in object storage is measured and served as one on disk is.
func TestAWidePictureInObjectStorageIsMeasuredAndServed(t *testing.T) {
	deploy := newDeployment(t)
	remote := deploy.withObjectStorage("remote")
	shore := jpegOf(t, 96, 40, 220)
	for key, content := range map[string][]byte{"Far Shore (1999).mkv": noise(t, 4096), "Far Shore (1999)-backdrop.jpg": shore} {
		if err := remote.Put(context.Background(), key, bytes.NewReader(content)); err != nil {
			t.Fatal(err)
		}
	}
	deploy.serve()
	deploy.signIn()
	deploy.scan()
	stream := deploy.startStream()
	link := deploy.wantWide("films", deploy.titleID("films", "Far Shore", ""), 96, 40, false)
	wantPoster(t, "a wide picture in object storage", getAt(t, stream, "", link), shore, "image/jpeg")
}

// Wide pictures are sent within the posters' own bounds: a poster's send that is
// held leaves none for a wide picture.
func TestWidePicturesShareThePostersSends(t *testing.T) {
	rig := newPostersRig(t)
	rig.putContent("Small Isle (2011)-fanart.png", pngOf(t, 40, 20, 5))
	rig.scan()
	link := rig.wantWide("films", rig.titleID("films", "Small Isle", ""), 40, 20, false)
	stream := rig.startStream(streamOptions{posterSends: 1, posterWait: time.Second})
	if stuck := openSlow(t, stream, rig.bigLink); stuck.status != http.StatusOK {
		t.Fatalf("the stuck client: status %d, want 200", stuck.status)
	}
	wantRefused(t, "a wide picture while the one send is held", getAt(t, stream, "", link), http.StatusTooManyRequests, "too-busy", "retry")
}
