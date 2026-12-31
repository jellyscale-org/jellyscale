package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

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

func TestUploadFailuresAreCountedByLocationAndCause(t *testing.T) {
	loc := "metrics-upload-" + t.Name()
	cases := []struct {
		name  string
		err   error
		cause string
	}{
		{"bad key", errors.Join(ErrBadKey, errors.New("detail")), "bad_key"},
		{"unreachable", errors.Join(ErrUnreachable, errors.New("detail")), "unreachable"},
		{"timeout", errors.Join(ErrTimeout, context.DeadlineExceeded), "timeout"},
		{"refused", errors.Join(ErrRefused, errors.New("detail")), "refused"},
		{"interrupted", errors.Join(ErrInterrupted, io.ErrUnexpectedEOF), "interrupted"},
		{"changed", errors.Join(ErrChanged, errors.New("detail")), "changed"},
		{"failed", ErrFailed, "failed"},
		{"other", errors.New("something else"), "failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := counterValue(t, storeUploadFailures.WithLabelValues(loc, c.cause))
			countRequest(loc, "put", c.err)
			if got := counterValue(t, storeUploadFailures.WithLabelValues(loc, c.cause)) - before; got != 1 {
				t.Errorf("upload failures under %q rose by %v, want 1", c.cause, got)
			}
		})
	}
	// A caller deadline passed or a canceled put is not an upload failure.
	uploadsBefore := uploadFailures(t, loc)
	canceledBefore := counterValue(t, storeRequests.WithLabelValues(loc, "put", "canceled"))
	countRequest(loc, "put", context.DeadlineExceeded)
	if got := uploadFailures(t, loc) - uploadsBefore; got != 0 {
		t.Errorf("caller deadline exceeded added %v upload failures, want 0", got)
	}
	if got := counterValue(t, storeRequests.WithLabelValues(loc, "put", "canceled")) - canceledBefore; got != 1 {
		t.Errorf("caller deadline exceeded added %v canceled put requests, want 1", got)
	}
	// A successful put and a failed get are not upload failures.
	countRequest(loc, "put", nil)
	countRequest(loc, "get", ErrUnreachable)
	for _, c := range []struct{ name, cause string }{{"bad key", "bad_key"}, {"unreachable", "unreachable"}} {
		if got := counterValue(t, storeUploadFailures.WithLabelValues(loc, c.cause)); got != 1 {
			t.Errorf("%s series = %v after success/get, want 1", c.name, got)
		}
	}
	// A real Put through a location counts the same way.
	other := "metrics-upload-posix-" + t.Name()
	st := NewPosix(t.TempDir())
	st.Name = other
	before := counterValue(t, storeUploadFailures.WithLabelValues(other, "bad_key"))
	if err := st.Put(context.Background(), "../outside", bytes.NewReader([]byte("x"))); !errors.Is(err, ErrBadKey) {
		t.Fatalf("Put of a bad key: %v, want ErrBadKey", err)
	}
	if got := counterValue(t, storeUploadFailures.WithLabelValues(other, "bad_key")) - before; got != 1 {
		t.Errorf("a bad-key Put added %v upload failures, want 1", got)
	}
}

// A Put that finds no object failed, rather than being counted as a not_found
// answer, and is an upload failure.
func TestPutNotFoundCountsAsFailed(t *testing.T) {
	loc := "metrics-put-notfound-" + t.Name()
	failedBefore := counterValue(t, storeRequests.WithLabelValues(loc, "put", "failed"))
	notFoundBefore := counterValue(t, storeRequests.WithLabelValues(loc, "put", "not_found"))
	uploadBefore := counterValue(t, storeUploadFailures.WithLabelValues(loc, "failed"))
	countRequest(loc, "put", ErrNotFound)
	if got := counterValue(t, storeRequests.WithLabelValues(loc, "put", "failed")) - failedBefore; got != 1 {
		t.Errorf("a not-found Put added %v failed requests, want 1", got)
	}
	if got := counterValue(t, storeRequests.WithLabelValues(loc, "put", "not_found")) - notFoundBefore; got != 0 {
		t.Errorf("a not-found Put added %v not_found requests, want 0", got)
	}
	if got := counterValue(t, storeUploadFailures.WithLabelValues(loc, "failed")) - uploadBefore; got != 1 {
		t.Errorf("a not-found Put added %v upload failures, want 1", got)
	}
}

// uploadFailures is every upload failure of a location, whatever its cause.
func uploadFailures(t *testing.T, loc string) float64 {
	t.Helper()
	var total float64
	for _, cause := range []string{"bad_key", "unreachable", "timeout", "refused", "interrupted", "changed", "canceled", "failed"} {
		total += counterValue(t, storeUploadFailures.WithLabelValues(loc, cause))
	}
	return total
}

// callersGivingUp are the ways a caller gives up: with a plain cancel, or, as a job's context is canceled,
// with a cause of its own, whose error is not context.Canceled.
var callersGivingUp = []struct {
	name  string
	cause error
}{{"plain cancel", nil}, {"cancel with a cause", errors.New("the job was given up")}}

// givingUp is a context and the cancel that gives it up the way cause says.
func givingUp(cause error) (context.Context, func()) {
	if cause == nil {
		return context.WithCancel(context.Background())
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	return ctx, func() { cancel(cause) }
}

// A caller that gives up has not met a failing store: the call is counted canceled, not failed, and a
// canceled Put is no upload failure. Each backend answers a canceled caller with the context's error.
func TestCallsOfACallerThatGaveUpAreCountedCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(srv.Close)
	remote, err := NewS3(S3Location{Name: "metrics-canceled-s3", Endpoint: srv.URL, Bucket: "bucket", Region: "us-east-1", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	disk := NewPosix(t.TempDir())
	disk.Name = "metrics-canceled-posix"
	for _, giving := range callersGivingUp {
		ctx, cancel := givingUp(giving.cause)
		cancel()
		for _, location := range []struct {
			name  string
			store Store
		}{{disk.Name, disk}, {"metrics-canceled-s3", remote}} {
			calls := []struct {
				name, operation string
				call            func() error
			}{
				{"list", "list", func() error { _, _, err := location.store.List(ctx, ""); return err }},
				{"stat", "stat", func() error { _, err := location.store.Stat(ctx, "a"); return err }},
				{"open", "get", func() error { _, _, err := location.store.Open(ctx, "a", 0, ""); return err }},
				{"read range", "get", func() error { _, err := location.store.ReadRange(ctx, "a", 0, 1, ""); return err }},
				{"put", "put", func() error { return location.store.Put(ctx, "a", strings.NewReader("x")) }},
				{"delete", "delete", func() error { return location.store.Delete(ctx, "a") }},
			}
			for _, c := range calls {
				t.Run(giving.name+"/"+location.name+"/"+c.name, func(t *testing.T) {
					canceled := counterValue(t, storeRequests.WithLabelValues(location.name, c.operation, "canceled"))
					failed := counterValue(t, storeRequests.WithLabelValues(location.name, c.operation, "failed"))
					uploads := uploadFailures(t, location.name)
					if err := c.call(); !errors.Is(err, context.Canceled) {
						t.Fatalf("%s with a canceled context returned %v, want context.Canceled", c.name, err)
					}
					if got := counterValue(t, storeRequests.WithLabelValues(location.name, c.operation, "canceled")) - canceled; got != 1 {
						t.Errorf("canceled %s requests rose by %v, want 1", c.operation, got)
					}
					if got := counterValue(t, storeRequests.WithLabelValues(location.name, c.operation, "failed")) - failed; got != 0 {
						t.Errorf("failed %s requests rose by %v, want 0: the caller gave up, the store did not fail", c.operation, got)
					}
					if got := uploadFailures(t, location.name) - uploads; got != 0 {
						t.Errorf("upload failures rose by %v, want 0", got)
					}
				})
			}
		}
	}
}

// A Put that its caller cancels while the store is still taking it, as a job's upload is when the job is
// replaced, is counted canceled and is no upload failure.
func TestAPutCanceledWhileUploadingIsNotAnUploadFailure(t *testing.T) {
	for _, giving := range callersGivingUp {
		t.Run(giving.name, func(t *testing.T) {
			loc := "metrics-canceled-midflight-" + giving.name
			received := make(chan struct{})
			var once sync.Once
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				once.Do(func() { close(received) })
				<-r.Context().Done() // The store holds its answer until the caller is gone.
			}))
			t.Cleanup(srv.Close)
			remote, err := NewS3(S3Location{Name: loc, Endpoint: srv.URL, Bucket: "bucket", Region: "us-east-1", AccessKeyID: "k", SecretAccessKey: "s"})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := givingUp(giving.cause)
			t.Cleanup(cancel)
			// The counters are the process's, so a repeat of the test starts from where the last left them.
			canceled := counterValue(t, storeRequests.WithLabelValues(loc, "put", "canceled"))
			failed := counterValue(t, storeRequests.WithLabelValues(loc, "put", "failed"))
			uploads := uploadFailures(t, loc)
			put := make(chan error, 1)
			go func() { put <- remote.Put(ctx, "a/b.bin", bytes.NewReader(bytes.Repeat([]byte("z"), 4096))) }()
			select {
			case <-received:
			case err := <-put:
				t.Fatalf("the Put ended before the store had it: %v", err)
			case <-time.After(30 * time.Second):
				t.Fatal("the store did not receive the Put")
			}
			cancel()
			select {
			case err := <-put:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("a Put canceled while uploading returned %v, want context.Canceled", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("the Put did not end when its caller gave up")
			}
			if got := counterValue(t, storeRequests.WithLabelValues(loc, "put", "canceled")) - canceled; got != 1 {
				t.Errorf("canceled put requests rose by %v, want 1", got)
			}
			if got := counterValue(t, storeRequests.WithLabelValues(loc, "put", "failed")) - failed; got != 0 {
				t.Errorf("failed put requests rose by %v, want 0", got)
			}
			if got := uploadFailures(t, loc) - uploads; got != 0 {
				t.Errorf("upload failures rose by %v, want 0", got)
			}
		})
	}
}

// Only a caller's cancellation or expired caller deadline is set apart from
// failures: a store timeout (even wrapping a context error) and every fault of
// the store stay failed.
func TestRequestResultsSetACallersCancellationApartFromFailures(t *testing.T) {
	cases := []struct {
		name, operation string
		err             error
		result          string
	}{
		{"ok", "get", nil, "ok"},
		{"not found", "get", ErrNotFound, "not_found"},
		{"not found put", "put", ErrNotFound, "failed"},
		{"canceled", "get", context.Canceled, "canceled"},
		{"canceled put", "put", context.Canceled, "canceled"},
		{"wrapped canceled", "stat", fmt.Errorf("sending: %w", context.Canceled), "canceled"},
		{"deadline passed", "get", context.DeadlineExceeded, "canceled"},
		{"deadline passed put", "put", context.DeadlineExceeded, "canceled"},
		{"wrapped deadline passed", "stat", fmt.Errorf("sending: %w", context.DeadlineExceeded), "canceled"},
		{"store timeout", "put", errors.Join(ErrTimeout, context.DeadlineExceeded), "failed"},
		{"store timeout with canceled", "get", errors.Join(ErrTimeout, context.Canceled), "failed"},
		{"unreachable", "stat", errors.Join(ErrUnreachable, errors.New("detail")), "failed"},
		{"failed", "list", ErrFailed, "failed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			loc := "metrics-results-" + t.Name()
			results := []string{"ok", "not_found", "failed", "canceled"}
			before := map[string]float64{} // The counters are the process's, so a repeat of the test starts from where the last left them.
			for _, result := range results {
				before[result] = counterValue(t, storeRequests.WithLabelValues(loc, c.operation, result))
			}
			countRequest(loc, c.operation, c.err)
			for _, result := range results {
				want := 0.0
				if result == c.result {
					want = 1
				}
				if got := counterValue(t, storeRequests.WithLabelValues(loc, c.operation, result)) - before[result]; got != want {
					t.Errorf("%s %s requests rose by %v, want %v", c.operation, result, got, want)
				}
			}
		})
	}
}

// Failed calls across all store operations (get, put, stat, list, delete) are
// counted by bounded location, operation and cause, without leaking paths or raw
// error text. Successes, non-put not_found and caller cancellations are excluded.
func TestStoreFailuresAreCountedAcrossAllOperations(t *testing.T) {
	loc := "metrics-all-failures-" + t.Name()
	rawSecret := "/private/films/invented-feature.mkv"
	ops := []string{"get", "put", "stat", "list", "delete"}
	causes := []struct {
		name  string
		err   error
		cause string
	}{
		{"bad key", errors.Join(ErrBadKey, errors.New(rawSecret)), "bad_key"},
		{"unreachable", errors.Join(ErrUnreachable, errors.New(rawSecret)), "unreachable"},
		{"timeout", errors.Join(ErrTimeout, context.DeadlineExceeded), "timeout"},
		{"refused", errors.Join(ErrRefused, errors.New(rawSecret)), "refused"},
		{"interrupted", errors.Join(ErrInterrupted, io.ErrUnexpectedEOF), "interrupted"},
		{"changed", errors.Join(ErrChanged, errors.New(rawSecret)), "changed"},
		{"failed", errors.New(rawSecret), "failed"},
	}
	for _, op := range ops {
		for _, c := range causes {
			t.Run(op+"/"+c.name, func(t *testing.T) {
				before := counterValue(t, storeFailures.WithLabelValues(loc, op, c.cause))
				countRequest(loc, op, c.err)
				if got := counterValue(t, storeFailures.WithLabelValues(loc, op, c.cause)) - before; got != 1 {
					t.Errorf("store failures %s/%s rose by %v, want 1", op, c.cause, got)
				}
			})
		}
		// Success, non-put not_found, caller cancel and caller deadline never increment storeFailures.
		beforeTotal := allStoreFailures(t, loc, op)
		countRequest(loc, op, nil)
		countRequest(loc, op, context.Canceled)
		countRequest(loc, op, context.DeadlineExceeded)
		if op != "put" {
			countRequest(loc, op, ErrNotFound)
		}
		if got := allStoreFailures(t, loc, op) - beforeTotal; got != 0 {
			t.Errorf("store failures for %s rose by %v on non-failure results, want 0", op, got)
		}
	}

	// Put ErrNotFound counts as failed in both storeFailures and storeUploadFailures.
	beforePutFail := counterValue(t, storeFailures.WithLabelValues(loc, "put", "failed"))
	beforeUploadFail := counterValue(t, storeUploadFailures.WithLabelValues(loc, "failed"))
	countRequest(loc, "put", ErrNotFound)
	if got := counterValue(t, storeFailures.WithLabelValues(loc, "put", "failed")) - beforePutFail; got != 1 {
		t.Errorf("put ErrNotFound added %v to storeFailures, want 1", got)
	}
	if got := counterValue(t, storeUploadFailures.WithLabelValues(loc, "failed")) - beforeUploadFail; got != 1 {
		t.Errorf("put ErrNotFound added %v to storeUploadFailures, want 1", got)
	}

	// Real Posix bad-key failures across stat, get, put, delete, list.
	posixLoc := "metrics-posix-failures-" + t.Name()
	st := NewPosix(t.TempDir())
	st.Name = posixLoc
	ctx := context.Background()
	for _, tc := range []struct {
		op   string
		call func() error
	}{
		{"stat", func() error { _, err := st.Stat(ctx, "../outside"); return err }},
		{"get", func() error { _, _, err := st.Open(ctx, "../outside", 0, ""); return err }},
		{"put", func() error { return st.Put(ctx, "../outside", strings.NewReader("x")) }},
		{"delete", func() error { return st.Delete(ctx, "../outside") }},
		{"list", func() error { _, _, err := st.List(ctx, "../outside"); return err }},
	} {
		before := counterValue(t, storeFailures.WithLabelValues(posixLoc, tc.op, "bad_key"))
		if err := tc.call(); !errors.Is(err, ErrBadKey) {
			t.Fatalf("posix %s bad key returned %v, want ErrBadKey", tc.op, err)
		}
		if got := counterValue(t, storeFailures.WithLabelValues(posixLoc, tc.op, "bad_key")) - before; got != 1 {
			t.Errorf("posix %s bad_key failure rose by %v, want 1", tc.op, got)
		}
	}

	// Ensure /metrics contains jellyscale_store_failures_total and never leaks raw paths.
	reg := prometheus.NewRegistry()
	for _, c := range Collectors() {
		if err := reg.Register(c); err != nil {
			t.Fatal(err)
		}
	}
	families, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, f := range families {
		if f.GetName() == "jellyscale_store_failures_total" {
			found = true
		}
		if strings.Contains(f.String(), rawSecret) {
			t.Errorf("metric family %s leaked raw error path %q", f.GetName(), rawSecret)
		}
	}
	if !found {
		t.Error("jellyscale_store_failures_total not exposed by Collectors()")
	}
}

func TestCallsWhoseCallerDeadlinePassedAreCountedCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	t.Cleanup(srv.Close)
	remote, err := NewS3(S3Location{Name: "metrics-deadline-s3", Endpoint: srv.URL, Bucket: "bucket", Region: "us-east-1", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	disk := NewPosix(t.TempDir())
	disk.Name = "metrics-deadline-posix"
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	for _, location := range []struct {
		name  string
		store Store
	}{{disk.Name, disk}, {"metrics-deadline-s3", remote}} {
		calls := []struct {
			name, operation string
			call            func() error
		}{
			{"list", "list", func() error { _, _, err := location.store.List(ctx, ""); return err }},
			{"stat", "stat", func() error { _, err := location.store.Stat(ctx, "a"); return err }},
			{"open", "get", func() error { _, _, err := location.store.Open(ctx, "a", 0, ""); return err }},
			{"read range", "get", func() error { _, err := location.store.ReadRange(ctx, "a", 0, 1, ""); return err }},
			{"put", "put", func() error { return location.store.Put(ctx, "a", strings.NewReader("x")) }},
			{"delete", "delete", func() error { return location.store.Delete(ctx, "a") }},
		}
		for _, c := range calls {
			t.Run(location.name+"/"+c.name, func(t *testing.T) {
				canceled := counterValue(t, storeRequests.WithLabelValues(location.name, c.operation, "canceled"))
				failed := counterValue(t, storeRequests.WithLabelValues(location.name, c.operation, "failed"))
				allFail := allStoreFailures(t, location.name, c.operation)
				uploads := uploadFailures(t, location.name)
				if err := c.call(); !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("%s with expired caller deadline returned %v, want context.DeadlineExceeded", c.name, err)
				}
				if got := counterValue(t, storeRequests.WithLabelValues(location.name, c.operation, "canceled")) - canceled; got != 1 {
					t.Errorf("canceled %s requests rose by %v, want 1", c.operation, got)
				}
				if got := counterValue(t, storeRequests.WithLabelValues(location.name, c.operation, "failed")) - failed; got != 0 {
					t.Errorf("failed %s requests rose by %v, want 0", c.operation, got)
				}
				if got := allStoreFailures(t, location.name, c.operation) - allFail; got != 0 {
					t.Errorf("storeFailures %s rose by %v, want 0", c.operation, got)
				}
				if got := uploadFailures(t, location.name) - uploads; got != 0 {
					t.Errorf("uploadFailures rose by %v, want 0", got)
				}
			})
		}
	}
}

// deadlineContext expires with context.DeadlineExceeded when expire is called,
// letting tests fire a caller deadline at an exact synchronization point
// without wall-clock sleeps.
type deadlineContext struct {
	context.Context
	done chan struct{}
	once sync.Once
	mu   sync.Mutex
	err  error
}

func newDeadlineContext() (*deadlineContext, func()) {
	c := &deadlineContext{Context: context.Background(), done: make(chan struct{})}
	return c, func() {
		c.once.Do(func() {
			c.mu.Lock()
			c.err = context.DeadlineExceeded
			c.mu.Unlock()
			close(c.done)
		})
	}
}

func (c *deadlineContext) Done() <-chan struct{} { return c.done }
func (c *deadlineContext) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func TestS3StoreTimeoutRemainsFailedWhileCallerDeadlineMidflightCountsCanceled(t *testing.T) {
	loc := "metrics-midflight-deadline-s3-" + t.Name()
	release := make(chan struct{})
	received := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			_, _ = io.Copy(io.Discard, r.Body)
		}
		received <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	remote, err := NewS3(S3Location{Name: loc, Endpoint: srv.URL, Bucket: "bucket", Region: "us-east-1", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		t.Fatal(err)
	}

	// Mid-flight caller deadline expiration on open and put counts canceled, never failed.
	for _, tc := range []struct {
		name, op string
		call     func(context.Context) error
	}{
		{"open", "get", func(ctx context.Context) error { _, _, err := remote.Open(ctx, "a/b.bin", 0, ""); return err }},
		{"put", "put", func(ctx context.Context) error { return remote.Put(ctx, "a/b.bin", bytes.NewReader([]byte("payload"))) }},
	} {
		t.Run("caller_deadline/"+tc.name, func(t *testing.T) {
			canceled := counterValue(t, storeRequests.WithLabelValues(loc, tc.op, "canceled"))
			failed := counterValue(t, storeRequests.WithLabelValues(loc, tc.op, "failed"))
			allFail := allStoreFailures(t, loc, tc.op)
			uploads := uploadFailures(t, loc)
			ctx, expire := newDeadlineContext()
			done := make(chan error, 1)
			go func() { done <- tc.call(ctx) }()
			select {
			case <-received:
			case err := <-done:
				t.Fatalf("%s returned before reaching server: %v", tc.name, err)
			case <-time.After(10 * time.Second):
				t.Fatalf("%s never reached server", tc.name)
			}
			expire()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("%s returned %v, want context.DeadlineExceeded", tc.name, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s did not return after caller deadline expired", tc.name)
			}
			if got := counterValue(t, storeRequests.WithLabelValues(loc, tc.op, "canceled")) - canceled; got != 1 {
				t.Errorf("canceled %s requests rose by %v, want 1", tc.op, got)
			}
			if got := counterValue(t, storeRequests.WithLabelValues(loc, tc.op, "failed")) - failed; got != 0 {
				t.Errorf("failed %s requests rose by %v, want 0", tc.op, got)
			}
			if got := allStoreFailures(t, loc, tc.op) - allFail; got != 0 {
				t.Errorf("storeFailures %s rose by %v, want 0", tc.op, got)
			}
			if got := uploadFailures(t, loc) - uploads; got != 0 {
				t.Errorf("uploadFailures rose by %v, want 0", got)
			}
		})
	}

	// Real store timeout with live caller context counts failed with cause="timeout".
	timeoutLoc := "metrics-store-timeout-s3-" + t.Name()
	timedRemote, err := NewS3(S3Location{Name: timeoutLoc, Endpoint: srv.URL, Bucket: "bucket", Region: "us-east-1", AccessKeyID: "k", SecretAccessKey: "s"})
	if err != nil {
		t.Fatal(err)
	}
	ShortenBounds(timedRemote, 50*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond, 50*time.Millisecond)
	for _, tc := range []struct {
		name, op string
		call     func(context.Context) error
	}{
		{"stat", "stat", func(ctx context.Context) error { _, err := timedRemote.Stat(ctx, "a/b.bin"); return err }},
		{"open", "get", func(ctx context.Context) error { _, _, err := timedRemote.Open(ctx, "a/b.bin", 0, ""); return err }},
	} {
		t.Run("store_timeout/"+tc.name, func(t *testing.T) {
			canceled := counterValue(t, storeRequests.WithLabelValues(timeoutLoc, tc.op, "canceled"))
			failed := counterValue(t, storeRequests.WithLabelValues(timeoutLoc, tc.op, "failed"))
			timeoutFail := counterValue(t, storeFailures.WithLabelValues(timeoutLoc, tc.op, "timeout"))
			if err := tc.call(context.Background()); !errors.Is(err, ErrTimeout) {
				t.Fatalf("%s returned %v, want ErrTimeout", tc.name, err)
			}
			if got := counterValue(t, storeRequests.WithLabelValues(timeoutLoc, tc.op, "failed")) - failed; got != 1 {
				t.Errorf("failed %s requests rose by %v, want 1", tc.op, got)
			}
			if got := counterValue(t, storeFailures.WithLabelValues(timeoutLoc, tc.op, "timeout")) - timeoutFail; got != 1 {
				t.Errorf("storeFailures %s/timeout rose by %v, want 1", tc.op, got)
			}
			if got := counterValue(t, storeRequests.WithLabelValues(timeoutLoc, tc.op, "canceled")) - canceled; got != 0 {
				t.Errorf("canceled %s requests rose by %v, want 0", tc.op, got)
			}
		})
	}
}

func allStoreFailures(t *testing.T, loc, op string) float64 {
	t.Helper()
	var total float64
	for _, cause := range []string{"bad_key", "unreachable", "timeout", "refused", "interrupted", "changed", "canceled", "failed"} {
		total += counterValue(t, storeFailures.WithLabelValues(loc, op, cause))
	}
	return total
}
