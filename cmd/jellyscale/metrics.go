package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"jellyscale/internal/config"
	"jellyscale/internal/metrics"
	"jellyscale/internal/playback"
)

// serveMetrics serves /metrics on cfg.MetricsListen until the returned stop
// function is called or ctx ends, with the Postgres pool's state and the
// collectors the role hands it; the Go runtime and process collectors come with
// it. Unset, nothing is served and stop is a no-op. An address that cannot be
// listened on refuses the role, like any start-up address.
func serveMetrics(ctx context.Context, cfg config.Config, pool *pgxpool.Pool, extra ...prometheus.Collector) func(context.Context) {
	if cfg.MetricsListen == "" {
		return func(context.Context) {}
	}
	collectors := append([]prometheus.Collector{metrics.Pool{Pool: pool}}, playback.Collectors(pool, playback.Silence)...)
	collectors = append(collectors, extra...)
	_, stop, err := metrics.Serve(ctx, cfg.MetricsListen, slog.Default(), collectors...)
	if err != nil {
		refuse(fmt.Sprintf("Not started: cannot listen on %s: %s.", cfg.MetricsListen, config.PlainReason(err)))
	}
	return stop
}
