package contract

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/collection"
	"jellyscale/internal/store"
)

func putPicture(t *testing.T, files store.Store, key, content string) {
	t.Helper()
	if err := files.Put(context.Background(), key, strings.NewReader(content)); err != nil {
		t.Fatalf("Put of %s: %v", key, err)
	}
}

// servePicture answers a request for the link of picture, from files, the location it names.
func servePicture(t *testing.T, files store.Store, picture collection.PictureFile) *httptest.ResponseRecorder {
	t.Helper()
	server, err := New(&Dependencies{Stores: map[string]store.Store{picture.Location: files}, Posters: NewPosterLimits(0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(context.Context, *pgxpool.Pool, string) (collection.PictureFile, error) { return picture, nil }
	answer := httptest.NewRecorder()
	server.sendPicture(answer, httptest.NewRequest(http.MethodGet, "/", nil), "getPicture",
		map[string]string{"titleId": "title", "kind": "poster", "pictureVersion": picture.Digest()}, lookup)
	return answer
}

func assertServed(t *testing.T, answer *httptest.ResponseRecorder, content string) {
	t.Helper()
	if answer.Code != http.StatusOK || answer.Body.String() != content {
		t.Errorf("the link answered %d %q, want it to serve %q", answer.Code, answer.Body.String(), content)
	}
}

// A picture beside the films is served while its file is as it was when it was chosen, and
// refused once the file has changed, whatever its key: one named like what the enricher
// keeps is not taken for it.
func TestAPictureBesideTheFilmsIsRefusedOnceItsFileChanges(t *testing.T) {
	for _, folder := range []string{"posters", "backdrops", "stills"} {
		t.Run(folder, func(t *testing.T) {
			films := store.NewPosix(t.TempDir())
			key := "metadata/" + folder + "/title/picture.png"
			putPicture(t, films, key, "first picture")
			chosen, err := films.Stat(context.Background(), key)
			if err != nil {
				t.Fatal(err)
			}
			picture := collection.PictureFile{Location: "films", Key: key, Version: chosen.ETag}
			assertServed(t, servePicture(t, films, picture), "first picture")

			putPicture(t, films, key, "second, longer picture")
			assertRefusal(t, servePicture(t, films, picture), http.StatusNotFound, "picture-not-found", "reload")
		})
	}
}

// A picture the enricher keeps is served from its file whatever version the store gives it,
// so a copy or restore that leaves the file a new time does not refuse its link.
func TestAnImmutablePictureIsServedWhateverVersionItsFileHas(t *testing.T) {
	const content = "a picture"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(content)))
	for _, folder := range []string{"posters", "backdrops", "stills"} {
		t.Run(folder, func(t *testing.T) {
			root := t.TempDir()
			made := store.NewPosix(root)
			key := "metadata/" + folder + "/title/" + digest + ".png"
			putPicture(t, made, key, content)
			picture := collection.PictureFile{Location: "made", Key: key, Version: digest, Immutable: true}
			assertServed(t, servePicture(t, made, picture), content)

			// A restored copy has the same bytes under a file time of its own.
			restored := time.Unix(1_000_000_000, 0)
			if err := os.Chtimes(filepath.Join(root, filepath.FromSlash(key)), restored, restored); err != nil {
				t.Fatal(err)
			}
			assertServed(t, servePicture(t, made, picture), content)
		})
	}
}
