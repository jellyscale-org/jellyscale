package store

import (
	"context"
	"time"
)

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

// NoPause makes a disk location's reads that are made again do so at once, for
// the store_test package: what they answer is under test there, not the wait.
func NoPause(location *Posix) *Posix {
	location.pause = func(context.Context, time.Duration) {}
	return location
}
