package store

import (
	"context"
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

// Store traffic counters: one request per Store call and the bytes moved by get
// and put, labelled by location name so source and made locations read apart in
// one scrape.
var (
	storeRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_store_requests_total",
		Help: "Calls to a store location by operation (get, put, stat, list, delete) and result (ok, not_found, failed, or canceled when the caller gave up).",
	}, []string{"location", "operation", "result"})
	storeBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_store_bytes_total",
		Help: "Bytes read by get and written by put on a store location.",
	}, []string{"location", "operation"})
	storeFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_store_failures_total",
		Help: "Failed store calls by location, operation (get, put, stat, list, delete) and published cause: bad_key, unreachable, timeout, refused, interrupted, changed, canceled (the caller's deadline passed) or failed. Calls a caller canceled are not included.",
	}, []string{"location", "operation", "cause"})
	storeUploadFailures = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_store_upload_failures_total",
		Help: "Failed Put calls by store location and published cause: bad_key, unreachable, timeout, refused, interrupted, changed, canceled (the caller's deadline passed) or failed. A Put its caller canceled is not one.",
	}, []string{"location", "cause"})
	storeRetries = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_store_retries_total",
		Help: "Times a store location's request was sent again after a fault that may pass, by location.",
	}, []string{"location"})
)

// Collectors returns the store traffic counters for /metrics.
func Collectors() []prometheus.Collector {
	return []prometheus.Collector{storeRequests, storeBytes, storeFailures, storeUploadFailures, storeRetries}
}

func countRetry(location string) { storeRetries.WithLabelValues(location).Inc() }

func countRequest(location, operation string, err error) {
	result := "ok"
	switch {
	case err == nil:
	case errors.Is(err, ErrNotFound) && operation != "put":
		result = "not_found"
	case errors.Is(err, context.Canceled):
		result = "canceled" // The caller gave up, as a replaced job's upload does: the store did not fail.
	default:
		result = "failed"
	}
	storeRequests.WithLabelValues(location, operation, result).Inc()
	if result == "failed" {
		cause := storeCause(err)
		storeFailures.WithLabelValues(location, operation, cause).Inc()
		if operation == "put" {
			storeUploadFailures.WithLabelValues(location, cause).Inc()
		}
	}
}

// storeCause is why a store call failed, in a bounded vocabulary for /metrics.
func storeCause(err error) string {
	switch {
	case errors.Is(err, ErrTimeout):
		return "timeout"
	case errors.Is(err, context.DeadlineExceeded):
		return "canceled" // The caller's own deadline passed: it did not wait for the store.
	case errors.Is(err, ErrBadKey):
		return "bad_key"
	case errors.Is(err, ErrUnreachable):
		return "unreachable"
	case errors.Is(err, ErrRefused):
		return "refused"
	case errors.Is(err, ErrInterrupted):
		return "interrupted"
	case errors.Is(err, ErrChanged):
		return "changed"
	}
	return "failed"
}

func countBytes(location, operation string, n int64) {
	if n > 0 {
		storeBytes.WithLabelValues(location, operation).Add(float64(n))
	}
}
