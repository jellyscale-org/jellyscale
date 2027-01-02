package contract

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/image/webp"

	"jellyscale/internal/collection"
	"jellyscale/internal/pictures"
	"jellyscale/internal/store"
)

// awayStore is film storage that must not be asked.
type awayStore struct{ t *testing.T }

func (s awayStore) asked(call string) error {
	s.t.Errorf("the films were asked: %s", call)
	return store.ErrUnreachable
}
func (s awayStore) Open(context.Context, string, int64, string) (io.ReadCloser, store.Object, error) {
	return nil, store.Object{}, s.asked("Open")
}
func (s awayStore) ReadRange(context.Context, string, int64, int64, string) ([]byte, error) {
	return nil, s.asked("ReadRange")
}
func (s awayStore) Stat(context.Context, string) (store.Object, error) {
	return store.Object{}, s.asked("Stat")
}
func (s awayStore) List(context.Context, string) ([]store.Object, []store.Skipped, error) {
	return nil, nil, s.asked("List")
}
func (s awayStore) Put(context.Context, string, io.Reader) error { return s.asked("Put") }
func (s awayStore) Delete(context.Context, string) error         { return s.asked("Delete") }
func (s awayStore) Holds(context.Context) (bool, error)          { return false, s.asked("Holds") }

// getKept asks a stream server with films and made locations for a picture.
func getKept(t *testing.T, films, made store.Store, picture collection.PictureFile, query, accept string) *httptest.ResponseRecorder {
	t.Helper()
	server, err := New(&Dependencies{Role: "stream", Made: "made",
		Stores: map[string]store.Store{"films": films, "made": made}, Posters: NewPosterLimits(0, 0)})
	if err != nil {
		t.Fatal(err)
	}
	lookup := func(context.Context, *pgxpool.Pool, string) (collection.PictureFile, error) { return picture, nil }
	params := map[string]string{"titleId": "title", "kind": "poster", "pictureVersion": picture.Digest()}
	request := httptest.NewRequest(http.MethodGet, "/"+query, nil)
	thumb, ok := parseThumbnailQuery(request.URL.RawQuery, accept)
	if !ok {
		t.Fatalf("query %q refused", query)
	}
	// Twice: the second answer comes from the replica's memory.
	var recorder *httptest.ResponseRecorder
	for range 2 {
		recorder = httptest.NewRecorder()
		if thumb.requested {
			server.sendThumbnail(recorder, request, "getPicture", params, lookup, thumb)
		} else {
			server.sendPicture(recorder, request, "getPicture", params, lookup)
		}
		if recorder.Code != http.StatusOK {
			t.Fatalf("%q got %d %s", query, recorder.Code, recorder.Body.String())
		}
	}
	return recorder
}

func TestAKeptPictureIsSentWithoutTheFilms(t *testing.T) {
	raw := encodeJPEG(t, makeSyntheticImage(800, 1200, false))
	made := store.NewPosix(t.TempDir())
	picture := collection.PictureFile{Location: "films", Key: "A/poster.jpg", Version: "v1"}
	if err := pictures.Keep(context.Background(), made, picture, raw); err != nil {
		t.Fatal(err)
	}
	// A size of its own, so that an answer made again from the original shows.
	stored := []byte("the stored size")
	if err := made.Put(context.Background(), picture.SizeKey(300, "webp"), bytes.NewReader(stored)); err != nil {
		t.Fatal(err)
	}
	films := awayStore{t}

	for _, test := range []struct {
		query, accept, contentType string
		want                       []byte
	}{
		{"", "", "image/jpeg", raw},
		{"?w=300&format=webp", "", "image/webp", stored},
		{"?w=300", "image/webp", "image/webp", stored},
		{"?w=1920", "", "image/jpeg", raw}, // Never enlarged: the picture's own size is the picture.
	} {
		got := getKept(t, films, made, picture, test.query, test.accept)
		if !bytes.Equal(got.Body.Bytes(), test.want) || got.Header().Get("Content-Type") != test.contentType {
			t.Errorf("%q Accept %q: got %d bytes of %s, want %d of %s", test.query, test.accept,
				got.Body.Len(), got.Header().Get("Content-Type"), len(test.want), test.contentType)
		}
	}

	// A format with no stored file is made from the kept picture.
	got := getKept(t, films, made, picture, "?w=1920&format=webp", "")
	if cfg, err := webp.DecodeConfig(bytes.NewReader(got.Body.Bytes())); err != nil || cfg.Width != 800 {
		t.Errorf("w=1920 as WebP: %d wide, err %v, want 800", cfg.Width, err)
	}
}

func TestAStoredSizeOfAProviderPictureIsSent(t *testing.T) {
	raw := encodeJPEG(t, makeSyntheticImage(800, 1200, false))
	made := store.NewPosix(t.TempDir())
	picture := collection.PictureFile{Location: "made", Key: "metadata/posters/title/a", Version: "v1", Immutable: true}
	if err := made.Put(context.Background(), picture.Key, bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	stored := []byte("the stored size")
	if err := made.Put(context.Background(), picture.SizeKey(600, "jpeg"), bytes.NewReader(stored)); err != nil {
		t.Fatal(err)
	}
	if got := getKept(t, awayStore{t}, made, picture, "?w=600", ""); !bytes.Equal(got.Body.Bytes(), stored) {
		t.Errorf("got %d bytes, want the stored size", got.Body.Len())
	}
}

func TestAPictureWithNoCopyYetIsSentFromTheFilms(t *testing.T) {
	films := store.NewPosix(t.TempDir())
	raw := encodeJPEG(t, makeSyntheticImage(800, 1200, false))
	if err := films.Put(context.Background(), "poster.jpg", bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	object, err := films.Stat(context.Background(), "poster.jpg")
	if err != nil {
		t.Fatal(err)
	}
	picture := collection.PictureFile{Location: "films", Key: "poster.jpg", Version: object.ETag}
	if got := getKept(t, films, store.NewPosix(t.TempDir()), picture, "", ""); !bytes.Equal(got.Body.Bytes(), raw) {
		t.Errorf("got %d bytes, want the picture beside the films", got.Body.Len())
	}
}
