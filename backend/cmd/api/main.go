package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/raghavdoda/flash-sale-engine/backend/internal/config"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/httpapi"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/metrics"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/service"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/sse"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/pg"
	"github.com/raghavdoda/flash-sale-engine/backend/internal/store/redisstore"
)

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	log := newLogger(cfg.LogLevel)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	switch cmd {
	case "serve":
		err = serve(ctx, cfg, log)
	case "migrate":
		err = migrate(ctx, cfg)
	default:
		err = fmt.Errorf("unknown command %q (use serve|migrate)", cmd)
	}
	if err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func newLogger(level string) *slog.Logger {
	var l slog.Level
	_ = l.UnmarshalText([]byte(strings.ToUpper(level)))
	return slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: l}))
}

func migrate(ctx context.Context, cfg config.Config) error {
	store, err := pg.Connect(ctx, cfg.DatabaseURL, 2)
	if err != nil {
		return err
	}
	defer store.Close()
	return store.Migrate(ctx)
}

func serve(ctx context.Context, cfg config.Config, log *slog.Logger) error {
	store, err := pg.Connect(ctx, cfg.DatabaseURL, cfg.PGMaxConns)
	if err != nil {
		return err
	}
	defer store.Close()
	if cfg.AutoMigrate {
		if err := store.Migrate(ctx); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}

	ropts, err := redis.ParseURL(cfg.RedisURL)
	if err != nil {
		return fmt.Errorf("parse REDIS_URL: %w", err)
	}
	if cfg.RedisPoolSize > 0 {
		ropts.PoolSize = cfg.RedisPoolSize
	}
	ropts.MinIdleConns = cfg.RedisMinIdle
	ropts.ReadTimeout = time.Second
	ropts.WriteTimeout = time.Second
	rdb := redis.NewClient(ropts)
	defer rdb.Close()
	pctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = rdb.Ping(pctx).Err()
	cancel()
	if err != nil {
		return fmt.Errorf("ping redis: %w", err)
	}

	m := metrics.New(store.Pool, rdb)
	rs := redisstore.NewWithOptions(rdb, redisstore.Options{PipelineWorkers: cfg.PipelineWorkers, MaxBatch: 256})
	defer rs.Close()
	if err := rs.LoadScripts(ctx); err != nil {
		return fmt.Errorf("load lua scripts: %w", err)
	}
	eng := service.New(cfg, store, rs, m, log)
	if err := eng.Bootstrap(ctx); err != nil {
		return fmt.Errorf("bootstrap: %w", err)
	}

	hub := sse.NewHub(func(ctx context.Context) (map[string]int64, error) {
		return eng.Redis.StockMany(ctx, eng.ProductIDs())
	}, 500*time.Millisecond, log)
	api := httpapi.New(eng, hub, log)

	bg, cancelBG := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	for _, run := range []func(context.Context){eng.RunWorkers, hub.Run, api.SweepLimiters} {
		wg.Add(1)
		go func() { defer wg.Done(); run(bg) }()
	}

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           api.Router(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 16,
	}
	if cfg.PprofAddr != "" {
		// Debug-only listener (e.g. 127.0.0.1:6060); never expose publicly.
		go func() {
			log.Info("pprof listening", "addr", cfg.PprofAddr)
			_ = http.ListenAndServe(cfg.PprofAddr, http.DefaultServeMux)
		}()
	}
	errCh := make(chan error, 1)
	go func() {
		log.Info("api listening", "addr", srv.Addr, "instance", cfg.InstanceID)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
	case err := <-errCh:
		cancelBG()
		wg.Wait()
		return err
	}
	log.Info("shutting down")
	// Stop SSE streams first so Shutdown doesn't wait on them.
	cancelBG()
	sctx, scancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer scancel()
	err = srv.Shutdown(sctx)
	wg.Wait()
	return err
}
