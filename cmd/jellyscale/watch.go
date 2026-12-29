package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"

	"jellyscale/internal/config"
	"jellyscale/internal/metrics"
	"jellyscale/internal/watch"
	"jellyscale/internal/watchclient"
)

var watchLocationName = regexp.MustCompile(`^[a-z][a-z0-9]{0,15}$`)

type mapFlags []watchclient.Mapping

func (m *mapFlags) String() string { return "" }

func (m *mapFlags) Set(raw string) error {
	loc, dir, ok := strings.Cut(raw, "=")
	if !ok || loc == "" || dir == "" {
		return errors.New("each --map must be <location>=<absolute-path>")
	}
	if !watchLocationName.MatchString(loc) {
		return fmt.Errorf("location name %q must be 1 to 16 lowercase letters and digits, starting with a letter", loc)
	}
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return fmt.Errorf("path for location %q must be an absolute path with no empty, . or .. part and no trailing /", loc)
	}
	for _, existing := range *m {
		if existing.Location == loc {
			return fmt.Errorf("location %q is mapped more than once", loc)
		}
	}
	*m = append(*m, watchclient.Mapping{Location: loc, Path: dir})
	return nil
}

// runWatch monitors local directories and posts discovery hints, catch-up
// requests, and health heartbeats to Jellyscale api. It opens no database and
// reads no media file contents.
func runWatch(args []string) {
	defer reportCrash()

	flags := flag.NewFlagSet("watch", flag.ContinueOnError)
	flags.SetOutput(io.Discard)

	serverRaw := flags.String("server", "", "")
	var mappings mapFlags
	flags.Var(&mappings, "map", "")
	allowInsecureHTTP := flags.Bool("allow-insecure-http", false, "")
	metricsListen := flags.String("metrics-listen", "", "")
	heartbeatInterval := flags.Duration("heartbeat-interval", watchclient.DefaultHeartbeatInterval, "")
	maxBacklog := flags.Int("max-backlog", watchclient.DefaultMaxBacklog, "")
	flushWindow := flags.Duration("flush-window", watch.DefaultFlushWindow, "")
	watchRetryInterval := flags.Duration("watch-retry-interval", watchclient.DefaultWatchRetryInterval, "")

	if err := flags.Parse(args); err != nil || flags.NArg() > 0 {
		if err != nil && !errors.Is(err, flag.ErrHelp) {
			refuse(fmt.Sprintf("Not started: %s. Usage: jellyscale watch --server <url> --map <location>=<path> [--map ...] [--allow-insecure-http] [--metrics-listen <addr>].", err))
		}
		refuse("Not started: usage: jellyscale watch --server <url> --map <location>=<path> [--map ...] [--allow-insecure-http] [--metrics-listen <addr>].")
	}
	if *serverRaw == "" {
		refuse("Not started: name the Jellyscale api server with --server <url>.")
	}
	if len(mappings) == 0 {
		refuse("Not started: map at least one directory with --map <location>=<absolute-path>.")
	}
	if *heartbeatInterval <= 0 {
		refuse("Not started: --heartbeat-interval must be positive.")
	}
	if *maxBacklog <= 0 {
		refuse("Not started: --max-backlog must be positive.")
	}
	if *flushWindow <= 0 {
		refuse("Not started: --flush-window must be positive.")
	}
	if *watchRetryInterval <= 0 {
		refuse("Not started: --watch-retry-interval must be positive.")
	}

	serverURL, err := watchclient.ParseServerURL(*serverRaw, *allowInsecureHTTP)
	if err != nil {
		refuse(fmt.Sprintf("Not started: %s.", err))
	}
	token, err := config.DiscoveryHintToken()
	if err != nil {
		refuse(err.Error())
	}
	if token == "" {
		refuse("Not started: set JELLYSCALE_DISCOVERY_HINT_TOKEN in the environment (at least 32 visible ASCII characters, no whitespace).")
	}

	client, err := watchclient.NewClient(watchclient.ClientConfig{
		BaseURL:           serverURL,
		Token:             token,
		AllowInsecureHTTP: *allowInsecureHTTP,
	})
	if err != nil {
		refuse(fmt.Sprintf("Not started: %s.", err))
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	runner := watchclient.NewRunner(watchclient.RunnerConfig{
		Client:            client,
		Mappings:          mappings,
		MaxBacklog:        *maxBacklog,
		FlushWindow:       *flushWindow,
		HeartbeatInterval: *heartbeatInterval,
		RetryInterval:     *watchRetryInterval,
		Log:               slog.Default(),
	})

	var stopMetrics func(context.Context)
	if *metricsListen != "" {
		var err error
		if _, stopMetrics, err = metrics.Serve(context.Background(), *metricsListen, slog.Default(), runner); err != nil {
			refuse(fmt.Sprintf("Not started: cannot listen on %s: %s.", *metricsListen, config.PlainReason(err)))
		}
	}

	fmt.Printf("Watching %d location(s) for %s.\n", len(mappings), serverURL.String())
	if *allowInsecureHTTP && strings.EqualFold(serverURL.Scheme, "http") {
		slog.Warn("sending JELLYSCALE_DISCOVERY_HINT_TOKEN over plain HTTP because --allow-insecure-http was set")
	}

	runner.Run(ctx)
	if stopMetrics != nil {
		cleanupCtx, cancelCleanup := context.WithTimeout(context.Background(), removeBound)
		defer cancelCleanup()
		stopMetrics(cleanupCtx)
	}
	slog.Info("remote watcher stopped cleanly")
}
