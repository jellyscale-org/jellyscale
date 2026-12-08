package store

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

func counterValue(t *testing.T, c prometheus.Counter) float64 {
	t.Helper()
	var m dto.Metric
	if err := c.Write(&m); err != nil {
		t.Fatal(err)
	}
	return m.GetCounter().GetValue()
}

func TestPosixStoreCountsRequestsAndBytes(t *testing.T) {
	ctx := context.Background()
	loc := "metrics-posix-" + t.Name()
	st := NewPosix(t.TempDir())
	st.Name = loc

	req := func(op, res string) float64 {
		return counterValue(t, storeRequests.WithLabelValues(loc, op, res))
	}
	nbytes := func(op string) float64 {
		return counterValue(t, storeBytes.WithLabelValues(loc, op))
	}

	payload := bytes.Repeat([]byte("a"), 1024)
	if err := st.Put(ctx, "a/b.bin", bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	if got := req("put", "ok"); got != 1 {
		t.Errorf("put ok = %v, want 1", got)
	}
	if got := nbytes("put"); got != 1024 {
		t.Errorf("put bytes = %v, want 1024", got)
	}

	if _, err := st.Stat(ctx, "a/b.bin"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Stat(ctx, "a/missing.bin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing stat err = %v, want ErrNotFound", err)
	}
	if got := req("stat", "ok"); got != 1 {
		t.Errorf("stat ok = %v, want 1", got)
	}
	if got := req("stat", "not_found"); got != 1 {
		t.Errorf("stat not_found = %v, want 1", got)
	}

	rc, _, err := st.Open(ctx, "a/b.bin", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || len(data) != 1024 {
		t.Fatalf("open read %d, %v", len(data), err)
	}
	if _, _, err := st.Open(ctx, "a/missing.bin", 0, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing open err = %v, want ErrNotFound", err)
	}
	if _, err := st.ReadRange(ctx, "a/b.bin", 10, 100, ""); err != nil {
		t.Fatal(err)
	}
	if got := req("get", "ok"); got != 2 {
		t.Errorf("get ok = %v, want 2 (Open + ReadRange)", got)
	}
	if got := req("get", "not_found"); got != 1 {
		t.Errorf("get not_found = %v, want 1", got)
	}
	if got := nbytes("get"); got != 1124 {
		t.Errorf("get bytes = %v, want 1124", got)
	}

	if _, _, err := st.List(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if err := st.Delete(ctx, "a/b.bin"); err != nil {
		t.Fatal(err)
	}
	if got := req("list", "ok"); got != 1 {
		t.Errorf("list ok = %v, want 1", got)
	}
	if got := req("delete", "ok"); got != 1 {
		t.Errorf("delete ok = %v, want 1", got)
	}
}

func TestS3StoreCountsPutBytesOnceAcrossSeekableBody(t *testing.T) {
	ctx := context.Background()
	loc := "metrics-s3-" + t.Name()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("ETag", `"etag-put"`)
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	st, err := NewS3(S3Location{
		Name: loc, Endpoint: srv.URL, Bucket: "bucket", Region: "us-east-1",
		AccessKeyID: "k", SecretAccessKey: "s",
	})
	if err != nil {
		t.Fatal(err)
	}
	payload := bytes.Repeat([]byte("z"), 4096)
	if err := st.Put(ctx, "a/b.bin", bytes.NewReader(payload)); err != nil {
		t.Fatal(err)
	}
	if got := counterValue(t, storeRequests.WithLabelValues(loc, "put", "ok")); got != 1 {
		t.Errorf("s3 put ok = %v, want 1", got)
	}
	if got := counterValue(t, storeBytes.WithLabelValues(loc, "put")); got != 4096 {
		t.Errorf("s3 put bytes = %v, want 4096 (must not double-count seekable payload hash pass)", got)
	}
}
