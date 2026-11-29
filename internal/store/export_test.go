package store

import "time"

// ShortenBounds gives an object store the bounds a unit check can afford, for
// the store_test package. The store holds the four bounds as fields with the
// production defaults; only the unit tier shortens them.
func ShortenBounds(objectStore *S3, request, firstByte, wait, stall time.Duration) *S3 {
	objectStore.requestBound = request
	objectStore.firstByteBound = firstByte
	objectStore.waitBound = wait
	objectStore.stallBound = stall
	return objectStore
}
