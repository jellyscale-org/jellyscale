package store

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

// The store's traffic, counted in each backend's own calls: one request per call
// of the interface, and the bytes a get reads or a put writes. The location's
// name is the one media_sources.location and library.Sources.Made use, so one
// scrape tells the film's locations from the made one.
var (
	storeRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_store_requests_total",
		Help: "Calls of a store: one per get (Open or ReadRange), put, stat, list or delete, by location and result."}, []string{"location", "operation", "result"})
	storeBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_store_bytes_total",
		Help: "Bytes a store read for gets and wrote for puts, by location and operation, counted as the body moves."}, []string{"location", "operation"})
)

// Collectors are the store's metrics, for a role that serves /metrics.
func Collectors() []prometheus.Collector {
	return []prometheus.Collector{storeRequests, storeBytes}
}

// countRequest records one store call. A key that is not there is not_found; any other error is failed.
func countRequest(location, operation string, err error) {
	result := "ok"
	switch {
	case errors.Is(err, ErrNotFound):
		result = "not_found"
	case err != nil:
		result = "failed"
	}
	storeRequests.WithLabelValues(location, operation, result).Inc()
}

// countBytes records what a body moved for a get or a put.
func countBytes(location, operation string, n int) {
	if n > 0 {
		storeBytes.WithLabelValues(location, operation).Add(float64(n))
	}
}
