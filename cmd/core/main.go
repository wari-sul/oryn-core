// Command core is the Orphis core binary: workers + agent runtime + orchestrator.
// It owns the message.in consumer (T6): per-conversation serialization, the
// debounce timer and the T6 hardcoded turn. The console HTTP server (T15) and
// the agent runtime (T7) land here later; core serves no HTTP but /metrics.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/wari-sul/orhis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/obs"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/orchestrator"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orhis-agent-v2-backend/internal/store"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		if err := migrate(); err != nil {
			log.Error("core migrate:", "err", err)
			os.Exit(1)
		}
		return
	}
	if len(os.Args) > 1 {
		log.Error("core: unknown argument", "arg", os.Args[1])
		os.Exit(2)
	}
	if err := run(log); err != nil {
		log.Error("core: exiting", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is not set")
	}
	redisURL := envOr("REDIS_URL", "redis://localhost:6379")
	port := envOr("CORE_METRICS_PORT", "9090")
	if _, err := strconv.Atoi(port); err != nil {
		return fmt.Errorf("CORE_METRICS_PORT %q is not a port number", port)
	}
	debounceWindow, err := strconv.Atoi(envOr("DEBOUNCE_WINDOW_MS", "300"))
	if err != nil || debounceWindow <= 0 {
		return fmt.Errorf("DEBOUNCE_WINDOW_MS must be a positive integer of milliseconds")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := store.NewPool(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()

	ropts, err := redis.ParseURL(redisURL)
	if err != nil {
		return fmt.Errorf("parse REDIS_URL: %w", err)
	}
	rdb := redis.NewClient(ropts)
	defer rdb.Close()
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := rdb.Ping(pingCtx).Err(); err != nil {
		return fmt.Errorf("redis at %s: %w", redisURL, err)
	}

	reg := obs.NewRegistry()
	debouncer := orchestrator.NewDebouncer(rdb, time.Duration(debounceWindow)*time.Millisecond, orchestrator.RealClock{})
	handler := orchestrator.NewHandler(debouncer, log, reg)

	host, _ := os.Hostname()
	consumer, err := queue.NewConsumer(pool, queue.Config{
		Worker: fmt.Sprintf("core-%s-%d", host, os.Getpid()),
		Logger: log,
	})
	if err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.Handle("GET /metrics", reg.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		hctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if pool.Ping(hctx) != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{
		Addr:              net.JoinHostPort("", port),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	consumed := make(chan error, 1)
	go func() {
		log.Info("core: consuming", "kind", events.TypeMessageIn, "debounce_window_ms", debounceWindow, "redis", redisURL)
		consumed <- consumer.Consume(ctx, events.TypeMessageIn, handler.HandleMessageIn)
	}()
	served := make(chan error, 1)
	go func() {
		log.Info("core: listening", "addr", srv.Addr)
		served <- srv.ListenAndServe()
	}()

	// waitHandlers lets runs cut short at shutdown finish and record their own
	// outcome before the deferred pool.Close (T3 shutdown contract).
	waitHandlers := func() {
		waitCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := consumer.Wait(waitCtx); err != nil {
			log.Warn("core: handlers still running at exit", "err", err)
		}
	}
	select {
	case err := <-served:
		stop()
		<-consumed
		waitHandlers()
		return err
	case <-ctx.Done():
	}
	log.Info("core: shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srvErr := srv.Shutdown(shutdownCtx)
	<-consumed
	waitHandlers()
	return srvErr
}

func migrate() error {
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		return fmt.Errorf("DATABASE_URL is not set")
	}
	results, err := store.Migrate(context.Background(), url)
	if err != nil {
		return err
	}
	if len(results) == 0 {
		fmt.Println("core migrate: no pending migrations")
	}
	for _, r := range results {
		fmt.Printf("core migrate: applied %s (%s)\n", r.Source.Path, r.Duration)
	}
	return nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
