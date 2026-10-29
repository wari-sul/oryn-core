// Command gateway is the Orphis gateway binary: HTTP webhook in + outbound sender.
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
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/gateway"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/obs"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("gateway: exiting", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is not set")
	}
	port := envOr("GATEWAY_PORT", "8081")
	rate, err := strconv.Atoi(envOr("OUTBOUND_RATE_PER_SEC", "10"))
	if err != nil || rate < 1 {
		return fmt.Errorf("OUTBOUND_RATE_PER_SEC must be a positive integer")
	}
	sinkPath := envOr("MOCK_SINK_PATH", "artifacts/mock_sink.jsonl")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := store.NewPool(ctx, dsn)
	if err != nil {
		return err
	}
	defer pool.Close()

	if err := os.MkdirAll(filepath.Dir(sinkPath), 0o755); err != nil {
		return err
	}
	sink, err := os.OpenFile(sinkPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer sink.Close()

	reg := obs.NewRegistry()
	in := gateway.NewInbound(pool, gateway.EnvSecrets, reg, log)
	mux := http.NewServeMux()
	mux.Handle("/webhooks/mock", in.MockHandler())
	messenger, err := mountMessenger(mux, in, log)
	if err != nil {
		return err
	}
	mux.Handle("GET /metrics", reg.Handler())
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()
		if err := pool.Ping(ctx); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	srv := &http.Server{
		Addr:              net.JoinHostPort("", port),
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	host, _ := os.Hostname()
	consumer, err := queue.NewConsumer(pool, queue.Config{
		Worker: fmt.Sprintf("gateway-%s-%d", host, os.Getpid()),
		Logger: log,
	})
	if err != nil {
		return err
	}
	out := gateway.NewOutbound(sink, gateway.NewRateLimiter(rate, gateway.RealClock), gateway.RealClock).WithLogger(log)
	if messenger != nil {
		out.WithSender(messenger, gateway.EnvSecrets)
	}

	// waitHandlers lets outbound handlers abandoned at shutdown finish and record
	// their outcome before the deferred pool.Close (T3 shutdown contract).
	waitHandlers := func() {
		waitCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := consumer.Wait(waitCtx); err != nil {
			log.Warn("gateway: outbound handlers still running at exit", "err", err)
		}
	}
	consumed := make(chan error, 1)
	go func() { consumed <- consumer.Consume(ctx, gateway.KindMessageOut, out.Handle) }()
	served := make(chan error, 1)
	go func() {
		log.Info("gateway: listening", "addr", srv.Addr, "outbound_rate_per_sec", rate, "sink", sinkPath)
		served <- srv.ListenAndServe()
	}()

	select {
	case err := <-served:
		stop()
		<-consumed
		waitHandlers()
		return err
	case <-ctx.Done():
	}
	log.Info("gateway: shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srvErr := srv.Shutdown(shutdownCtx)
	<-consumed
	waitHandlers()
	return srvErr
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// mountMessenger mounts GET and POST /webhooks/messenger when MESSENGER_APP_SECRET
// is set; without it the Messenger routes (and sends) are off and the mock channel
// runs alone. The secrets are read here and never logged.
func mountMessenger(mux *http.ServeMux, in *gateway.Inbound, log *slog.Logger) (*gateway.Messenger, error) {
	appSecret := os.Getenv("MESSENGER_APP_SECRET")
	if appSecret == "" {
		log.Warn("gateway: MESSENGER_APP_SECRET is not set; the Messenger channel is disabled (only /webhooks/mock is served)")
		return nil, nil
	}
	verifyToken := os.Getenv("MESSENGER_VERIFY_TOKEN")
	if verifyToken == "" {
		log.Warn("gateway: MESSENGER_VERIFY_TOKEN is not set; Meta's webhook handshake (GET /webhooks/messenger) will be refused")
	}
	base, version := envOr("GRAPH_API_BASE", gateway.DefaultGraphBase), envOr("GRAPH_API_VERSION", gateway.DefaultGraphVersion)
	m, err := gateway.NewMessenger(gateway.MessengerConfig{VerifyToken: verifyToken, BaseURL: base, Version: version})
	if err != nil {
		return nil, err
	}
	h, err := in.Handler(m, []byte(appSecret))
	if err != nil {
		return nil, err
	}
	mux.Handle("/webhooks/messenger", h)
	log.Info("gateway: Messenger channel enabled", "graph_api_base", base, "graph_api_version", version)
	return m, nil
}
