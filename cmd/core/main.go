// Command core is the Orphis core binary: workers + agent runtime + orchestrator.
// It owns the message.in consumer (T6): per-conversation serialization, the
// debounce timer, and — since T15 — the JSON console API (internal/console):
// a static bearer token, loopback by default. The console UI and the agent
// runtime (T7) land here later.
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
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers/deepseek"
	fake "github.com/wari-sul/orphis-agent-v2-backend/internal/agent/providers/fake"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/console"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/events"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/obs"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/orchestrator"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/queue"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/tools"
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
	// T9: the pool wraps the order_commit micro-transaction, and the
	// transcript root (artifacts/transcripts unless TRANSCRIPT_DIR is set)
	// holds one JSONL per conversation — best-effort demo/eval records.
	handler.Pool = pool
	handler.TranscriptDir = envOr("TRANSCRIPT_DIR", "artifacts/transcripts")

	// Payment verification (T10): the TTL after which an
	// awaiting_verification order expires (PAYMENT_TTL_MINUTES, default
	// the sprint 30) and the messaging window a reply must fall inside
	// (MESSAGE_WINDOW_HOURS, default Messenger's 24). Misconfiguration
	// fails at startup, like the provider selection below.
	paymentTTL, err := envScaledInt("PAYMENT_TTL_MINUTES", 30, time.Minute)
	if err != nil {
		return err
	}
	handler.PaymentTTL = paymentTTL
	windowHours, err := envScaledInt("MESSAGE_WINDOW_HOURS", 24, time.Hour)
	if err != nil {
		return err
	}
	handler.Window = windowHours

	// The agent runtime (T7): provider selection at startup — an explicit
	// LLM_PROVIDER always wins; empty means deepseek when DEEPSEEK_API_KEY is
	// set, else the fake provider. A misconfiguration fails here, not on the
	// first message.
	provider, providerName, model, err := selectProvider(log)
	if err != nil {
		return err
	}
	handler.TurnRunner = &agent.Runner{
		Provider:     provider,
		Tools:        tools.VisibleTools(), // the four LLM-visible tools — order_commit is never offered to the model (A3-6)
		MaxSteps:     agent.DefaultMaxSteps,
		ProviderName: providerName,
		Model:        model,
	}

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
	servers := []*http.Server{srv}

	// Console (CONSOLE_ADDR, default the loopback 127.0.0.1:8082): the token
	// and address guards are the console's own safety gates — an invalid
	// token, or a non-loopback address without CONSOLE_ALLOW_REMOTE=1,
	// disables the console routes but never the consumer (the message.in
	// turns keep running). A broken CONSOLE_ADDR is a configuration error:
	// core exits.
	consoleAddr, consoleHandler, err := startConsole(log, pool)
	if err != nil {
		return err
	}
	if consoleHandler != nil {
		servers = append(servers, &http.Server{
			Addr:              consoleAddr,
			Handler:           consoleHandler,
			ReadHeaderTimeout: 5 * time.Second,
		})
	}

	// Three consumers share one queue.Consumer: message.in turns,
	// staff.action payment decisions (T10 — the simulator/console emit
	// them) and payment.expire verification timeouts (T10).
	consumed := make(chan error, 3)
	consume := func(kind string, h queue.Handler) {
		go func() {
			log.Info("core: consuming", "kind", kind)
			consumed <- consumer.Consume(ctx, kind, h)
		}()
	}
	log.Info("core: consuming message.in", "debounce_window_ms", debounceWindow, "redis", redisURL)
	consume(events.TypeMessageIn, handler.HandleMessageIn)
	consume(events.TypeStaffAction, handler.HandleStaffAction)
	consume(orchestrator.KindPaymentExpire, handler.HandlePaymentExpire)
	drainConsumers := func() {
		for range 3 {
			<-consumed
		}
	}
	served := make(chan error, len(servers))
	for _, s := range servers {
		server := s
		go func() {
			log.Info("core: listening", "addr", server.Addr)
			served <- server.ListenAndServe()
		}()
	}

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
		drainConsumers()
		waitHandlers()
		return err
	case <-ctx.Done():
	}
	log.Info("core: shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var srvErr error
	for _, s := range servers {
		if err := s.Shutdown(shutdownCtx); err != nil && srvErr == nil {
			srvErr = err
		}
	}
	drainConsumers()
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

// envScaledInt reads a positive integer count from the env and scales it
// by unit (PAYMENT_TTL_MINUTES in minutes, MESSAGE_WINDOW_HOURS in
// hours): empty takes def (already in unit), anything else must be a
// positive integer.
func envScaledInt(key string, def int, unit time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return time.Duration(def) * unit, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer, got %q", key, v)
	}
	return time.Duration(n) * unit, nil
}

// startConsole validates the console's env (§11) and wires its handler:
//   - a token failing console.ValidateToken (empty, < 32 chars, the
//     .env.example placeholder) disables the console with a warning;
//   - a non-loopback CONSOLE_ADDR is refused unless CONSOLE_ALLOW_REMOTE=1,
//     which then logs the remote warning itself (core serves no TLS);
//   - CONSOLE_COOKIE_SECURE=1 is carried into the server for T17's session
//     cookie (the T15 API still takes the bearer header only);
//   - an unparseable CONSOLE_ADDR is treated as disabled with a warning,
//     consistent with the other guards (the consumer keeps running).
//
// Returns ("", nil) when the console is disabled, or the listen address and
// handler when it is wired.
func startConsole(log *slog.Logger, pool *pgxpool.Pool) (string, http.Handler, error) {
	token := os.Getenv("ADMIN_TOKEN")
	if err := console.ValidateToken(token); err != nil {
		log.Warn("core: console disabled", "reason", err)
		return "", nil, nil
	}
	addr := envOr("CONSOLE_ADDR", "127.0.0.1:8082")
	allowRemote := os.Getenv("CONSOLE_ALLOW_REMOTE") == "1"
	secureCookies := os.Getenv("CONSOLE_COOKIE_SECURE") == "1"
	handler, err := console.Handler(pool, addr, token, log, secureCookies, allowRemote)
	if err != nil {
		log.Warn("core: console disabled", "addr", addr, "reason", err)
		return "", nil, nil
	}
	return addr, handler, nil
}

// defaultRulesFile is the rules-mode deck the fake provider ships with
// (fixtures never ship in deployed binaries — core loads it from disk at
// startup, and a missing file is a startup error, not an empty deck).
const defaultRulesFile = "fixtures/fake_rules.yaml"

// selectProvider reads the provider env (§8 T7, §8 T14 precedence):
//
//	LLM_PROVIDER explicit ("fake" | "deepseek") wins;
//	empty        → "deepseek" when DEEPSEEK_API_KEY is set, else "fake".
//
// The selected provider and its model are returned for the startup log and
// for the agent_turns rows. `Providers fake` is the default for tests and CI;
// deepseek is the demo provider — a missing key/model fails here, never
// mid-conversation.
func selectProvider(log *slog.Logger) (providers.Provider, string, string, error) {
	chosen := strings.ToLower(strings.TrimSpace(os.Getenv("LLM_PROVIDER")))
	if chosen == "" {
		if os.Getenv("DEEPSEEK_API_KEY") != "" {
			chosen = "deepseek"
		} else {
			chosen = "fake"
		}
	}
	switch chosen {
	case "deepseek":
		client, err := deepseek.New(
			envOr("DEEPSEEK_BASE_URL", ""),
			os.Getenv("DEEPSEEK_API_KEY"),
			os.Getenv("DEEPSEEK_MODEL"),
		)
		if err != nil {
			return nil, "", "", fmt.Errorf("provider deepseek: %w", err)
		}
		log.Info("core: LLM provider selected", "provider", "deepseek", "model", client.Model, "base_url", client.BaseURL)
		return client, "deepseek", client.Model, nil

	case "fake":
		mode := strings.ToLower(strings.TrimSpace(envOr("FAKE_MODE", "rules")))
		switch mode {
		case "scripted":
			script := os.Getenv("FAKE_SCRIPT")
			if script == "" {
				return nil, "", "", errors.New("provider fake: FAKE_MODE=scripted needs FAKE_SCRIPT (the path of the script to load, e.g. fixtures/demo_script.yaml)")
			}
			data, err := os.ReadFile(script)
			if err != nil {
				return nil, "", "", fmt.Errorf("provider fake: read FAKE_SCRIPT %s: %w", script, err)
			}
			prov, err := fake.NewScriptedFromYAML(data)
			if err != nil {
				return nil, "", "", fmt.Errorf("provider fake: scripted %s: %w", script, err)
			}
			log.Info("core: LLM provider selected", "provider", "fake", "mode", "scripted", "script", script)
			return prov, "fake", "fake-scripted", nil

		case "rules":
			rules := os.Getenv("FAKE_SCRIPT")
			if rules == "" {
				rules = defaultRulesFile
			}
			data, err := os.ReadFile(rules)
			if err != nil {
				return nil, "", "", fmt.Errorf("provider fake: rules file %s not found (run core from the repo root or set FAKE_SCRIPT): %w", rules, err)
			}
			prov, err := fake.LoadRules(data)
			if err != nil {
				return nil, "", "", fmt.Errorf("provider fake: rules %s: %w", rules, err)
			}
			log.Info("core: LLM provider selected", "provider", "fake", "mode", "rules", "rules", rules)
			return prov, "fake", "fake-rules", nil

		default:
			return nil, "", "", fmt.Errorf("provider fake: FAKE_MODE %q is not one of \"rules\" or \"scripted\"", mode)
		}

	default:
		return nil, "", "", fmt.Errorf("provider %q is not one of \"fake\" or \"deepseek\" (LLM_PROVIDER)", chosen)
	}
}
