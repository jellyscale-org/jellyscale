// Package metrics serves the Prometheus text exposition on a listener of its
// own, so it stays off the client-facing port.
package metrics

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"jellyscale/internal/db"
)

// Handler answers with the Go runtime, the process and what the collectors
// report. The registry is private: a process may build several (as tests do)
// and none of them shares counters or panics on a duplicate.
func Handler(extra ...prometheus.Collector) http.Handler {
	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	registry.MustRegister(extra...)
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{})
}

// Serve answers /metrics on addr until shutdown is called or ctx ends, and
// returns the address it listens on (which differs from addr when the port is
// 0) together with a shutdown function that drains in-flight scrapes and waits
// for the listener to close. It listens before it returns, so a bad address is
// an error at startup. There is no authentication: the address is for the
// operator's network.
func Serve(ctx context.Context, addr string, log *slog.Logger, extra ...prometheus.Collector) (string, func(context.Context), error) {
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return "", nil, err
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", Handler(extra...))
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	done := make(chan struct{})
	var stopOnce sync.Once
	shutdown := func(drainCtx context.Context) {
		stopOnce.Do(func() {
			if err := server.Shutdown(drainCtx); err != nil {
				_ = server.Close()
			}
		})
		<-done
	}
	go func() {
		select {
		case <-ctx.Done():
			stopOnce.Do(func() {
				drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := server.Shutdown(drainCtx); err != nil {
					_ = server.Close()
				}
			})
		case <-done:
		}
	}()
	log.Info("serving metrics", "addr", listener.Addr().String())
	go func() {
		defer close(done)
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			log.Error("the metrics listener stopped", "error", err)
		}
	}()
	return listener.Addr().String(), shutdown, nil
}

// Pool reports a Postgres pool's state at scrape time.
type Pool struct{ Pool *pgxpool.Pool }

var (
	poolConns = prometheus.NewDesc("jellyscale_db_pool_connections", "Connections in the pool by state.", []string{"state"}, nil)
	poolMax   = prometheus.NewDesc("jellyscale_db_pool_max_connections", "The pool's size limit.", nil, nil)
	poolAcq   = prometheus.NewDesc("jellyscale_db_pool_acquires_total", "Connections acquired from the pool.", nil, nil)
	poolWait  = prometheus.NewDesc("jellyscale_db_pool_acquire_wait_seconds_total", "Time spent waiting to acquire a connection.", nil, nil)
	// Outage state is a process's own: every replica sees when it loses Postgres
	// and counts it, not one shared total across the cluster.
	outageActive    = prometheus.NewDesc("jellyscale_db_outage_active", "1 while this process has found Postgres away, 0 while it has not.", nil, nil)
	outagesTotal    = prometheus.NewDesc("jellyscale_db_outages_total", "Times this process found Postgres away since it started.", nil, nil)
	recoveriesTotal = prometheus.NewDesc("jellyscale_db_recoveries_total", "Times this process saw Postgres back after being away, since it started.", nil, nil)
	outageSeconds   = prometheus.NewDesc("jellyscale_db_outage_seconds_total", "Seconds this process has known Postgres to be away since it started, the present outage included.", nil, nil)
	lastOutage      = prometheus.NewDesc("jellyscale_db_last_outage_seconds", "How long the last outage this process saw Postgres away lasted, in seconds; 0 before one has ended.", nil, nil)
)

func (Pool) Describe(chan<- *prometheus.Desc) {}

func (p Pool) Collect(ch chan<- prometheus.Metric) {
	stat := p.Pool.Stat()
	ch <- prometheus.MustNewConstMetric(poolConns, prometheus.GaugeValue, float64(stat.AcquiredConns()), "acquired")
	ch <- prometheus.MustNewConstMetric(poolConns, prometheus.GaugeValue, float64(stat.IdleConns()), "idle")
	ch <- prometheus.MustNewConstMetric(poolConns, prometheus.GaugeValue, float64(stat.TotalConns()), "total")
	ch <- prometheus.MustNewConstMetric(poolMax, prometheus.GaugeValue, float64(stat.MaxConns()))
	ch <- prometheus.MustNewConstMetric(poolAcq, prometheus.CounterValue, float64(stat.AcquireCount()))
	ch <- prometheus.MustNewConstMetric(poolWait, prometheus.CounterValue, stat.AcquireDuration().Seconds())
	away, outages, recoveries, total, last := db.Of(p.Pool).State()
	ch <- prometheus.MustNewConstMetric(outageActive, prometheus.GaugeValue, map[bool]float64{false: 0, true: 1}[away])
	ch <- prometheus.MustNewConstMetric(outagesTotal, prometheus.CounterValue, float64(outages))
	ch <- prometheus.MustNewConstMetric(recoveriesTotal, prometheus.CounterValue, float64(recoveries))
	ch <- prometheus.MustNewConstMetric(outageSeconds, prometheus.CounterValue, total.Seconds())
	ch <- prometheus.MustNewConstMetric(lastOutage, prometheus.GaugeValue, last.Seconds())
}
