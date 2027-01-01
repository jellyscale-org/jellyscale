package mediatool

import "context"

type holdKey struct{}

// WithHold tells the stall watch of every run under ctx that the tools' reading
// is held on purpose while held says so, which is not a stall.
func WithHold(ctx context.Context, held func() bool) context.Context {
	return context.WithValue(ctx, holdKey{}, held)
}
