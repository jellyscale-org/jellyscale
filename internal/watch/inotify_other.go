//go:build !linux

package watch

import (
	"context"
	"log/slog"
	"time"
)

type unsupportedWatcher struct{}

func (unsupportedWatcher) Run(ctx context.Context, _ func(context.Context, []Hint) error, _ Hooks) error {
	return ErrUnsupported
}

// NewInotifyWatcher returns a no-op stub returning ErrUnsupported on non-Linux hosts.
func NewInotifyWatcher(_, _ string, _ bool, _ time.Duration, _ *slog.Logger) Watcher {
	return unsupportedWatcher{}
}
