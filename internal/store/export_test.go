package store

import "time"

// shortenS3Bounds sets an object store's request and stall bounds for a unit
// check. The store holds both as fields, with the production defaults of 10 and
// 30 seconds; only the unit tier shortens them, and the integration tier runs
// the defaults.
func shortenS3Bounds(objectStore *S3, request, stall time.Duration) *S3 {
	objectStore.requestBound = request
	objectStore.stallBound = stall
	return objectStore
}
