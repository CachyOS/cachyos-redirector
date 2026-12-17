package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type App struct {
	cfg       *Config
	geo       *Geo
	client    *http.Client
	started   time.Time
	state     atomic.Pointer[State]
	mu        sync.Mutex
	dbKick    chan struct{}
	locations locationCache
	probes    probeResults
}

func main() {
	configPath := flag.String("config", "/etc/cachyos-redirector/config.yaml", "path to the config file")
	flag.Parse()
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	if err := run(*configPath); err != nil {
		slog.Error("exiting", "err", err)
		os.Exit(1)
	}
}

func newApp(ctx context.Context, cfg *Config) (*App, error) {
	geo, err := openGeo(cfg.GeoIPDB)
	if err != nil {
		return nil, fmt.Errorf("geoip: %w", err)
	}
	a := &App{
		cfg:       cfg,
		geo:       geo,
		client:    &http.Client{Timeout: 2 * time.Minute, CheckRedirect: checkRedirect},
		started:   time.Now(),
		dbKick:    make(chan struct{}, 1),
		locations: locationCache{hosts: map[string]hostLocation{}},
		probes:    probeResults{fails: map[string]int{}, down: map[string]bool{}},
	}
	a.state.Store(a.buildState(ctx, nil, time.Time{}))
	return a, nil
}

func run(configPath string) error {
	cfg, err := loadConfig(configPath)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	a, err := newApp(ctx, cfg)
	if err != nil {
		return err
	}
	registerMetrics(func() float64 {
		if fetched := a.state.Load().Fetched; !fetched.IsZero() {
			return time.Since(fetched).Seconds()
		}
		return time.Since(a.started).Seconds()
	})

	apiInterval := func() time.Duration {
		if a.state.Load().Fetched.IsZero() {
			return min(10*time.Second, cfg.APIRefresh.Duration)
		}
		return cfg.APIRefresh.Duration
	}
	go loop(ctx, "mirror api", apiInterval, nil, func(ctx context.Context) {
		if err := a.refreshMirrors(ctx); err != nil {
			slog.Warn("mirror api refresh failed", "err", err)
		}
	})
	go loop(ctx, "mirror probe", fixed(cfg.ProbeInterval.Duration), nil, a.probeMirrors)
	go loop(ctx, "repo db", fixed(cfg.DBRefresh.Duration), a.dbKick, a.refreshDBs)
	go loop(ctx, "geoip", fixed(cfg.GeoIPReload.Duration), nil, func(context.Context) {
		if err := a.geo.reload(); err != nil {
			slog.Warn("geoip reload failed, keeping the old database", "err", err)
		}
	})

	servers := []*http.Server{newServer(cfg.Listen, a.routes()), newServer(cfg.MetricsListen, metricsHandler)}
	errc := make(chan error, len(servers))
	for _, srv := range servers {
		go func() { errc <- srv.ListenAndServe() }()
		slog.Info("listening", "addr", srv.Addr)
	}
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, srv := range servers {
		if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	return nil
}

func newServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}
}

func checkRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 {
		return errors.New("too many redirects")
	}
	if via[0].URL.Scheme == "https" && req.URL.Scheme != "https" {
		return fmt.Errorf("refusing redirect from https to %s", req.URL.Scheme)
	}
	return nil
}

func (a *App) kickDB() {
	select {
	case a.dbKick <- struct{}{}:
	default:
	}
}

func fixed(d time.Duration) func() time.Duration {
	return func() time.Duration { return d }
}

func loop(ctx context.Context, name string, interval func() time.Duration, kick <-chan struct{}, fn func(context.Context)) {
	for {
		runSafely(ctx, name, fn)
		wait := interval()
		timer := time.NewTimer(wait + rand.N(wait/10+1))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-kick:
			timer.Stop()
		}
	}
}

func runSafely(ctx context.Context, name string, fn func(context.Context)) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("refresh loop panicked", "loop", name, "panic", r)
		}
	}()
	fn(ctx)
}
