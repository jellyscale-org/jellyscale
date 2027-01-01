//go:build integration

package finding_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"jellyscale/internal/store"
	"jellyscale/internal/testenv"
	"jellyscale/internal/testenv/servertest"
)

// A poster kept beside a title's files loads with no sign-in, from the stream
// role alone, at a link that names only the title and a digest. The link changes
// when the picture does, and every link that names no listed picture of that
// version is refused alike. Its type is its bytes', whatever its file is named.
func TestAPosterLoadsWithoutASignInAndItsLinkChangesWithThePicture(t *testing.T) {
	deploy := started(t)
	coast, lake, harbour, newer := picture(t, 10), picture(t, 70), picture(t, 130), picture(t, 190)
	deploy.put("Quiet Coast (1961).mkv", "Bare Field (2000).mkv", "Gone Lake (2001).mkv", "Still Pond (2003).mkv",
		"Harbour (2012)/Season 01/Harbour (2012) - S01E01.mkv")
	deploy.putContent("Quiet Coast (1961).jpg", coast)
	deploy.putContent("Gone Lake (2001).jpg", lake)
	deploy.putContent("Harbour (2012)/poster.png", harbour)
	deploy.scan()
	stream := deploy.startStream()

	coastID, bareID, lakeID := deploy.titleID("films", "Quiet Coast", ""), deploy.titleID("films", "Bare Field", ""), deploy.titleID("films", "Gone Lake", "")
	harbourID := deploy.titleID("shows", "Harbour", "")
	link, showLink, lakeLink := deploy.posterOf("films", coastID), deploy.posterOf("shows", harbourID), deploy.posterOf("films", lakeID)
	if link == "" || showLink == "" || lakeLink == "" {
		t.Fatalf("a title with a poster beside it has none in its list: %q, %q, %q", link, showLink, lakeLink)
	}
	if got := deploy.posterOf("films", bareID); got != "" {
		t.Errorf("a film with no picture has the poster %q, want null", got)
	}
	if got := deploy.details(coastID)["poster"]; got != link {
		t.Errorf("the film's details give the poster %v, and its list %q", got, link)
	}
	if got := deploy.details(harbourID)["poster"]; got != showLink {
		t.Errorf("the show's details give the poster %v, and its list %q", got, showLink)
	}
	if got := deploy.details(bareID)["poster"]; got != nil {
		t.Errorf("a film with no picture has the poster %v in its details, want null", got)
	}

	wantPoster(t, "a film's poster with no sign-in", getAt(t, stream, "", link), coast, "image/png")
	wantPoster(t, "a film's poster with a credential that signs nobody in", getAt(t, stream, "not-a-credential", link), coast, "image/png")
	wantPoster(t, "a show's poster", getAt(t, stream, "", showLink), harbour, "image/png")
	wantRefused(t, "a poster asked of the api role", getAt(t, deploy.base, "", link), http.StatusNotFound, "not-offered", "ask-operator")

	deploy.replace("Quiet Coast (1961).jpg", newer)
	wantRefused(t, "a poster whose file changed since the scan", getAt(t, stream, "", link), http.StatusNotFound, "picture-not-found", "reload")
	deploy.remove("Harbour (2012)/poster.png")
	wantRefused(t, "a poster whose file is gone", getAt(t, stream, "", showLink), http.StatusNotFound, "picture-not-found", "reload")
	deploy.remove("Gone Lake (2001).mkv")
	deploy.scan()

	newLink := deploy.posterOf("films", coastID)
	if newLink == "" || newLink == link {
		t.Fatalf("after its picture changed, the film's poster link is %q; want a new one, not %q", newLink, link)
	}
	wantPoster(t, "the changed poster at its new link", getAt(t, stream, "", newLink), newer, "image/png")
	pictureVersion := newLink[strings.LastIndex(newLink, "/")+1:]
	misses := map[string]string{
		"the changed poster's old link":  link,
		"a hidden title's poster":        lakeLink,
		"an unknown title":               "/api/stream/v1/pictures/00000000-0000-4000-8000-000000000000/poster/" + pictureVersion,
		"an id that is no title's":       "/api/stream/v1/pictures/not-an-id/poster/" + pictureVersion,
		"a wrong version":                strings.TrimSuffix(newLink, pictureVersion) + strings.Repeat("A", 43),
		"a title with no picture":        "/api/stream/v1/pictures/" + bareID + "/poster/" + pictureVersion,
		"another title's picture's link": "/api/stream/v1/pictures/" + harbourID + "/poster/" + pictureVersion,
	}
	for what, missed := range misses {
		wantRefused(t, what, getAt(t, stream, "", missed), http.StatusNotFound, "picture-not-found", "reload")
	}
	wantRefused(t, "the old 2-segment poster link", getAt(t, stream, "", "/api/stream/v1/pictures/"+harbourID+"/"+pictureVersion),
		http.StatusNotFound, "not-offered", "ask-operator")
}

// Every poster link a list gives is a path, answered at the address the app
// reached the server at, without a redirect: plain HTTP passing the host on, and
// HTTPS behind a proxy that rewrites the host; for a picture on disk and one in
// object storage alike.
func TestAPosterLinkIsAnsweredAtTheAddressTheAppReachedWhereverThePictureIsKept(t *testing.T) {
	deploy := newDeployment(t)
	remote := deploy.withObjectStorage("remote")
	coast, shore := picture(t, 40), picture(t, 220)
	deploy.put("Quiet Coast (1961).mkv")
	deploy.putContent("Quiet Coast (1961).jpg", coast)
	for key, content := range map[string][]byte{"Far Shore (1999).mkv": noise(t, 4096), "Far Shore (1999).png": shore} {
		if err := remote.Put(context.Background(), key, bytes.NewReader(content)); err != nil {
			t.Fatal(err)
		}
	}
	deploy.serve()
	deploy.signIn()
	deploy.scan()
	stream := deploy.startStream()
	want := map[string][]byte{"Quiet Coast": coast, "Far Shore": shore}
	kinds := map[string]string{"Quiet Coast": "image/png", "Far Shore": "image/png"}

	for name, reached := range fronts(t, deploy.base, stream) {
		listed := getWith(t, reached.client, reached.base, deploy.credential, "/api/v1/films")
		var body struct {
			Films []struct {
				Name   string  `json:"name"`
				Poster *string `json:"poster"`
			} `json:"films"`
		}
		if err := json.Unmarshal(listed.body, &body); err != nil || listed.status != http.StatusOK {
			t.Fatalf("%s: the films list: %d %s", name, listed.status, listed.body)
		}
		if len(body.Films) != len(want) {
			t.Fatalf("%s: the films list holds %d films, want %d: %s", name, len(body.Films), len(want), listed.body)
		}
		for _, film := range body.Films {
			if film.Poster == nil || !posterLink.MatchString(*film.Poster) {
				t.Errorf("%s: %s has the poster %v, want a path naming the title and a digest", name, film.Name, film.Poster)
				continue
			}
			wantPoster(t, name+": "+film.Name+"'s poster", getWith(t, reached.client, reached.base, "", *film.Poster), want[film.Name], kinds[film.Name])
		}
	}
}

// A poster's link names nothing of where its picture is kept: a picture given
// another name, unchanged, keeps its link, so the link can't confirm a guess of
// the file's name. On disk and in object storage alike.
func TestAPostersLinkStaysWhenItsPictureIsRenamedUnchanged(t *testing.T) {
	deploy := newDeployment(t)
	remote := deploy.withObjectStorage("remote")
	coast, shore := picture(t, 40), picture(t, 220)
	deploy.put("Quiet Coast (1961).mkv")
	deploy.putContent("Quiet Coast (1961).jpg", coast)
	for key, content := range map[string][]byte{"Far Shore (1999).mkv": noise(t, 4096), "Far Shore (1999).jpg": shore} {
		if err := remote.Put(context.Background(), key, bytes.NewReader(content)); err != nil {
			t.Fatal(err)
		}
	}
	deploy.serve()
	deploy.signIn()
	deploy.scan()
	stream := deploy.startStream()
	coastID, shoreID := deploy.titleID("films", "Quiet Coast", ""), deploy.titleID("films", "Far Shore", "")
	before := map[string]string{coastID: deploy.posterOf("films", coastID), shoreID: deploy.posterOf("films", shoreID)}

	deploy.rename("Quiet Coast (1961).jpg", "Quiet Coast (1961)-poster.jpg")
	if err := remote.Put(context.Background(), "Far Shore (1999)-poster.jpg", bytes.NewReader(shore)); err != nil {
		t.Fatal(err)
	}
	if err := remote.Delete(context.Background(), "Far Shore (1999).jpg"); err != nil {
		t.Fatal(err)
	}
	deploy.scan()
	content := map[string][]byte{coastID: coast, shoreID: shore}
	for id, link := range before {
		after := deploy.posterOf("films", id)
		if link == "" || after != link {
			t.Errorf("a poster renamed unchanged has the link %q, and had %q", after, link)
		}
		wantPoster(t, "a poster renamed unchanged", getAt(t, stream, "", after), content[id], "image/png")
	}
}

// withObjectStorage declares a second place films are kept, in the object store
// the integration tier started first, and returns it to put files in.
func (deploy *deployment) withObjectStorage(name string) store.Store {
	deploy.t.Helper()
	t := deploy.t
	_, uri, _ := strings.Cut(testenv.S3(t)[0], "=")
	parsed, err := url.Parse(uri)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	endpoint, bucket, region := query.Get("endpoint"), parsed.Host, cmp.Or(query.Get("region"), "seaweed")
	prefix := name + "-" + servertest.RandomHex(t, 6)
	remote, err := store.NewS3(store.S3Location{Name: name, Endpoint: endpoint, Bucket: bucket, Region: region,
		Prefix: prefix, AccessKeyID: query.Get("key"), SecretAccessKey: query.Get("secret")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		objects, _, err := remote.List(context.Background(), "")
		if err != nil {
			t.Errorf("list what the check left: %v", err)
		}
		for _, object := range objects {
			if err := remote.Delete(context.Background(), object.Key); err != nil {
				t.Errorf("delete a fixture: %v", err)
			}
		}
	})
	setting := "location." + name + "."
	deploy.lines = append(deploy.lines, setting+"kind = s3", setting+"endpoint = "+endpoint,
		setting+"bucket = "+bucket, setting+"region = "+region, setting+"prefix = "+prefix)
	variable := "JELLYSCALE_LOCATION_" + strings.ToUpper(name) + "_"
	deploy.env = append(deploy.env, variable+"ACCESS_KEY_ID="+query.Get("key"), variable+"SECRET_ACCESS_KEY="+query.Get("secret"))
	return remote
}
