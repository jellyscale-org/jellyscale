package collection

import (
	"cmp"
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const collectionChannel = "jellyscale_collection"

// Notification payloads on jellyscale_collection. Notifications only accelerate
// wakeup; callers always poll as well so dropped notifications never lose work.
const (
	HintNotify = "hint"
	ReadNotify = "read"
	ScanNotify = "scan"
)

// Notify sends a notification after the data it announces has committed. It runs
// in its own transaction with synchronous_commit off so pg_notify never stalls
// data commits. Hints are lossy, so a failure only costs the next poll cycle.
func Notify(ctx context.Context, pool *pgxpool.Pool, payload string) {
	if pool == nil {
		return
	}
	notify(ctx, pool, collectionChannel, payload) //nolint:errcheck
}

func notify(ctx context.Context, pool *pgxpool.Pool, channel, payload string) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL synchronous_commit = off"); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, "SELECT pg_notify($1, $2)", channel, payload)
		return err
	})
}

// Hub fans jellyscale_collection notifications out to waiters in this process.
// A nil Hub is valid and delivers nothing, so callers fall back to polling.
type Hub struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
	// Channel is another channel to listen on, and Heard is given what arrives.
	Channel string
	Heard   func(payload string)

	mu   sync.Mutex
	subs map[string]map[chan struct{}]struct{}
}

// Subscribe returns a channel signaled whenever payload arrives, and a function
// to unsubscribe.
func (h *Hub) Subscribe(payload string) (<-chan struct{}, func()) {
	if h == nil {
		return nil, func() {}
	}
	ch := make(chan struct{}, 1)
	h.mu.Lock()
	if h.subs == nil {
		h.subs = map[string]map[chan struct{}]struct{}{}
	}
	if h.subs[payload] == nil {
		h.subs[payload] = map[chan struct{}]struct{}{}
	}
	h.subs[payload][ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs[payload], ch)
		if len(h.subs[payload]) == 0 {
			delete(h.subs, payload)
		}
		h.mu.Unlock()
	}
}

func (h *Hub) fire(payload string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs[payload] {
		select {
		case ch <- struct{}{}:
		default: // One pending wakeup is enough.
		}
	}
}

// Run listens on jellyscale_collection until ctx ends, reconnecting after
// failures while waiters continue polling.
func (h *Hub) Run(ctx context.Context) {
	if h == nil || h.Pool == nil {
		return
	}
	log := h.Log
	if log == nil {
		log = slog.Default()
	}
	for ctx.Err() == nil {
		if err := h.listen(ctx); err != nil && ctx.Err() == nil {
			log.Warn("collection hint listener lost its connection; waiters poll meanwhile", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
	}
}

func (h *Hub) listen(ctx context.Context) error {
	conn, err := h.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	channel := cmp.Or(h.Channel, collectionChannel)
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{channel}.Sanitize()); err != nil {
		return err
	}
	for {
		notification, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return err
		}
		h.fire(notification.Payload)
		if h.Heard != nil {
			h.Heard(notification.Payload)
		}
	}
}
