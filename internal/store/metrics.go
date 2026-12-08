package store

import (
	"errors"

	"github.com/prometheus/client_golang/prometheus"
)

// Store traffic counters: one request per Store call and the bytes moved by get
// and put, labelled by location name so source and made locations read apart in
// one scrape.
var (
	storeRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_store_requests_total",
		Help: "Calls to a store location by operation (get, put, stat, list, delete) and result (ok, not_found, failed).",
	}, []string{"location", "operation", "result"})
	storeBytes = prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "jellyscale_store_bytes_total",
		Help: "Bytes read by get and written by put on a store location.",
	}, []string{"location", "operation"})
)

// Collectors returns the store traffic counters for /metrics.
func Collectors() []prometheus.Collector {
	return []prometheus.Collector{storeRequests, storeBytes}
}

func countRequest(location, operation string, err error) {
	result := "ok"
	switch {
	case err == nil:
	case errors.Is(err, ErrNotFound):
		result = "not_found"
	default:
		result = "failed"
	}
	storeRequests.WithLabelValues(location, operation, result).Inc()
}

func countBytes(location, operation string, n int64) {
	if n > 0 {
		storeBytes.WithLabelValues(location, operation).Add(float64(n))
	}
}
