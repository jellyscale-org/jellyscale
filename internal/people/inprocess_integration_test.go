//go:build integration

package people_test

import (
	"cmp"
	"context"
	"crypto/x509"
	"encoding/base64"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/people"
	"jellyscale/internal/testenv/servertest"
)

// apiServer is a running API replica, either an in-process instance or an OS
// process (used when a test must send OS signals such as SIGSTOP).
type apiServer interface {
	Kill()
	Out() *servertest.Output
}

type inProcessServer struct {
	out        *servertest.Output
	cancel     context.CancelFunc
	httpServer *http.Server
	alive      atomic.Bool
	checkDone  chan struct{}
	serveDone  chan struct{}
	closePool  func()
	once       sync.Once
}

func (s *inProcessServer) Out() *servertest.Output { return s.out }

func (s *inProcessServer) Kill() {
	s.once.Do(func() {
		s.alive.Store(false)
		s.cancel()
		_ = s.httpServer.Close()
		<-s.checkDone
		<-s.serveDone
		s.closePool()
	})
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for i := len(env) - 1; i >= 0; i-- {
		if value, ok := strings.CutPrefix(env[i], prefix); ok {
			return value
		}
	}
	return ""
}

// serveInProcess runs one API replica in-process with normal Go configuration
// options instead of spawning a subprocess or reading test env variables.
func (deploy *deployment) serveInProcess(cfgPath string, public bool) (string, apiServer) {
	deploy.t.Helper()
	cfg, err := config.Read(cfgPath)
	if err != nil {
		deploy.t.Fatalf("read config: %v", err)
	}
	password := envValue(deploy.env, "JELLYSCALE_DATABASE_PASSWORD")
	clientSecret := envValue(deploy.env, "JELLYSCALE_IDENTITY_CLIENT_SECRET")
	encodedSeal := envValue(deploy.env, "JELLYSCALE_IDENTITY_SEAL_KEY")
	sealKey, err := base64.RawURLEncoding.DecodeString(encodedSeal)
	if err != nil || len(sealKey) != 32 {
		deploy.t.Fatalf("decode seal key: len=%d err=%v", len(sealKey), err)
	}

	out := &servertest.Output{}
	logger := slog.New(slog.NewJSONHandler(out, nil))

	deps := &contract.Dependencies{
		PublicAddress: cfg.PublicAddress,
		CountWindow:   200 * time.Millisecond,
		Log:           logger,
	}
	server, err := contract.New(deps)
	if err != nil {
		deploy.t.Fatalf("contract.New: %v", err)
	}

	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		deploy.t.Fatalf("listen %s: %v", cfg.Listen, err)
	}
	httpServer, connPool := contract.NewHTTPServer(server, contract.ServerLimits{})
	httpServer.ErrorLog = log.New(io.Discard, "", 0)

	ctx, cancel := context.WithCancel(context.Background())
	pool, err := db.Open(ctx, db.Settings{
		Host:     cfg.Database.Host,
		Port:     cfg.Database.Port,
		Name:     cfg.Database.Name,
		User:     cfg.Database.User,
		Password: password,
		TLS:      cfg.Database.TLS,
		CAFile:   cfg.Database.CAFile,
	})
	if err != nil {
		cancel()
		_ = listener.Close()
		deploy.t.Fatalf("db.Open: %v", err)
	}
	db.Of(pool).SetLog(logger)
	deps.DB = pool

	var rootCAs *x509.CertPool
	if certFile := envValue(deploy.env, "SSL_CERT_FILE"); certFile != "" {
		pemData, err := os.ReadFile(certFile)
		if err != nil {
			cancel()
			pool.Close()
			_ = listener.Close()
			deploy.t.Fatalf("read SSL_CERT_FILE %s: %v", certFile, err)
		}
		rootCAs = x509.NewCertPool()
		if !rootCAs.AppendCertsFromPEM(pemData) {
			cancel()
			pool.Close()
			_ = listener.Close()
			deploy.t.Fatalf("parse SSL_CERT_FILE %s", certFile)
		}
	}

	signIns, err := people.New(pool, people.Settings{
		Identity:      cfg.Identity,
		PublicAddress: cfg.PublicAddress,
		ClientSecret:  clientSecret,
		SealKey:       sealKey,
		CheckInterval: cmp.Or(deploy.checkInterval, 100*time.Millisecond),
		RetryPause:    50 * time.Millisecond,
		AnswerGrace:   cmp.Or(deploy.answerGrace, 300*time.Millisecond),
		StorePause:    50 * time.Millisecond,
		RootCAs:       rootCAs,
		Log:           logger,
	})
	if err != nil {
		cancel()
		pool.Close()
		_ = listener.Close()
		deploy.t.Fatalf("people.New: %v", err)
	}
	deps.People = signIns
	server.Ready()

	rep := &inProcessServer{
		out:        out,
		cancel:     cancel,
		httpServer: httpServer,
		checkDone:  make(chan struct{}),
		serveDone:  make(chan struct{}),
		closePool:  pool.Close,
	}
	rep.alive.Store(true)
	go func() {
		defer close(rep.serveDone)
		_ = httpServer.Serve(connPool.Wrap(listener))
	}()
	go func() {
		defer close(rep.checkDone)
		signIns.CheckSignIns(ctx)
	}()
	deploy.t.Cleanup(rep.Kill)

	listenAddr := listener.Addr().String()
	if public {
		deploy.public.Point(listenAddr, rep.alive.Load)
		return deploy.public.URL, rep
	}
	return "http://" + listenAddr, rep
}
