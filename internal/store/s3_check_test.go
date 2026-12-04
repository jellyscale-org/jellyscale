package store_test

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"

	"jellyscale/internal/store"
)

// An operator whose store has a certificate this machine does not trust is told
// that, not only that the store could not be reached.
func TestCheckNamesAnUntrustedCertificate(t *testing.T) {
	t.Parallel()
	server := httptest.NewUnstartedServer(http.NotFoundHandler())
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	t.Cleanup(server.Close)

	remote, err := store.NewS3(store.S3Location{
		Name: "films", Endpoint: server.URL, Bucket: "films", Region: "garage",
		AccessKeyID: "id", SecretAccessKey: "secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := "the store could not be reached: its certificate is signed by an unknown authority"
	if got := remote.Check(context.Background()); got != want {
		t.Errorf("Check = %q, want %q", got, want)
	}
}
