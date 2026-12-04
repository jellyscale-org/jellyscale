package collection

import (
	"errors"
	"fmt"
	"path/filepath"
	"runtime"

	"github.com/jackc/pgx/v5/pgconn"

	"jellyscale/internal/db"
	"jellyscale/internal/library"
	"jellyscale/internal/safelog"
	"jellyscale/internal/store"
)

var storeSentinels = []error{
	store.ErrNotFound,
	store.ErrBadKey,
	store.ErrUnreachable,
	store.ErrTimeout,
	store.ErrRefused,
	store.ErrInterrupted,
	store.ErrChanged,
	store.ErrFailed,
}

// causeOf names a collection failure in fixed words for the always-on "error"
// field, never carrying a film title, path or library error text.
func causeOf(err error) string {
	if err == nil {
		return ""
	}
	for _, sentinel := range storeSentinels {
		if errors.Is(err, sentinel) {
			return sentinel.Error()
		}
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) || db.IsAway(err) {
		return db.Cause(err, callerLocation())
	}
	var limit *library.Limit
	if errors.As(err, &limit) {
		return "limit on " + limit.What
	}
	return "an unexpected error at " + callerLocation()
}

func callerLocation() string {
	_, file, line, ok := runtime.Caller(2)
	if !ok {
		return "an unknown location"
	}
	return fmt.Sprintf("%s:%d", filepath.Base(file), line)
}

func panicDetail(recovered any) string {
	if err, ok := recovered.(error); ok {
		return safelog.Detail(err)
	}
	return fmt.Sprint(recovered)
}
