package main

// demo-check: the scripted §3.2 walk-through (BUILD-PLAN §8 T14, checkpoint
// CP3). It exercises the REAL binaries — the gateway and the core (which
// serves the console) built from this checkout and run as subprocesses —
// with the fake provider forced to the scripted mode, so the run never
// touches the network whatever .env holds (the Makefile target forces
// LLM_PROVIDER=fake, FAKE_MODE=scripted and FAKE_SCRIPT in the environment).
//
// The walk is Flow A on the Dhaka Threads seed: log in with the admin token
// (a session cookie, like a person), create a test customer through the
// console API, feed the four scripted customer lines through the inbox
// composer — each POST builds and signs the real mock webhook and goes
// through the gateway queue — and assert the §3.2 outcomes the code
// controls: exactly one COD order in state confirmed, totals 1350
// (1290 × 1 + 60 flat delivery), the receipt reply naming the order number,
// one stock decrement, the recorded system prompt carrying the configured
// persona/greeting, and a debug pane showing the turns' prompt, tool calls
// and config version.
//
// Exit 0 on success, non-zero with a "demo-check: <phase>: <detail>" message
// on the first failure. The subprocesses are killed on exit.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/console"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
)

// demoLines are the four customer messages of the scripted Flow A walk (the
// provider side lives in fixtures/demo_script.yaml: lines 1–3 consume its
// six tool-loop steps, line 4 affirms and the orchestrator commits
// deterministically). Each line is chosen to classify exactly as the flow
// needs: no status/deny/handover token, and only the affirm on the last.
var demoLines = []string{
	"apne ki panjabi ache?",
	"blue M please",
	"Rahim Uddin, 01712345678, House 12, Road 3, Dhanmondi, Dhaka",
	"yes, please confirm",
}

// demoTenant is the seed tenant the script's prices describe.
const demoTenant = "Dhaka Threads"

// demoVariant is the bought variant (PJB-BLU-M, seeded stock 20).
const demoVariant = "a0000000-0000-4000-8000-000000000e01"

func demoCheck(_ []string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("demo-check: DATABASE_URL is not set")
	}
	token := os.Getenv("ADMIN_TOKEN")
	if err := console.ValidateToken(token); err != nil {
		return fmt.Errorf("demo-check: ADMIN_TOKEN invalid: %w (the make target generates one)", err)
	}
	if got := os.Getenv("LLM_PROVIDER"); got != "fake" {
		return fmt.Errorf("demo-check: LLM_PROVIDER=%q, want \"fake\" (the make target forces the scripted fake provider)", got)
	}
	if got := os.Getenv("FAKE_MODE"); got != "scripted" {
		return fmt.Errorf("demo-check: FAKE_MODE=%q, want \"scripted\"", got)
	}
	script := os.Getenv("FAKE_SCRIPT")
	if script == "" {
		return errors.New("demo-check: FAKE_SCRIPT is not set (want fixtures/demo_script.yaml)")
	}
	if _, err := os.Stat(script); err != nil {
		return fmt.Errorf("demo-check: FAKE_SCRIPT %s: %w", script, err)
	}
	secret := os.Getenv("HMAC_MOCK_SECRET")
	if secret == "" {
		return errors.New("demo-check: HMAC_MOCK_SECRET is not set (gateway and console sign the inbox webhooks with it)")
	}
	if _, err := os.Stat("go.mod"); err != nil {
		return fmt.Errorf("demo-check: run from the repo root (no go.mod in %s): %w", mustCwd(), err)
	}

	gwPort := envOr("GATEWAY_PORT", "18081")
	consoleAddr := envOr("CONSOLE_ADDR", "127.0.0.1:18082")
	metricsPort := envOr("CORE_METRICS_PORT", "18090")
	gwURL := envOr("GATEWAY_URL", "http://127.0.0.1:"+gwPort)
	consoleBase := "http://" + consoleAddr
	coreMetrics := "http://127.0.0.1:" + metricsPort

	tmp, err := os.MkdirTemp("", "demo-check-")
	if err != nil {
		return fmt.Errorf("demo-check: temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)
	gwBin, coreBin := filepath.Join(tmp, "gateway"), filepath.Join(tmp, "core")
	gwLog, coreLog := filepath.Join(tmp, "gateway.log"), filepath.Join(tmp, "core.log")
	fail := func(format string, args ...any) error {
		return fmt.Errorf("demo-check: "+format+"\n--- gateway.log tail ---\n%s\n--- core.log tail ---\n%s",
			append(args, tailLog(gwLog), tailLog(coreLog))...)
	}

	childEnv := append(os.Environ(),
		"GATEWAY_PORT="+gwPort,
		"CONSOLE_ADDR="+consoleAddr,
		"CORE_METRICS_PORT="+metricsPort,
		"GATEWAY_URL="+gwURL,
		"MOCK_SINK_PATH="+filepath.Join(tmp, "mock_sink.jsonl"),
		"TRANSCRIPT_DIR="+filepath.Join(tmp, "transcripts"),
	)

	fmt.Fprintf(os.Stderr, "demo-check: building gateway + core…\n")
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", gwBin, "./cmd/gateway").CombinedOutput(); err != nil {
		return fmt.Errorf("demo-check: build gateway: %w\n%s", err, out)
	}
	if out, err := exec.CommandContext(ctx, "go", "build", "-o", coreBin, "./cmd/core").CombinedOutput(); err != nil {
		return fmt.Errorf("demo-check: build core: %w\n%s", err, out)
	}

	fmt.Fprintf(os.Stderr, "demo-check: migrate + seed…\n")
	mig := exec.CommandContext(ctx, coreBin, "migrate")
	mig.Env = childEnv
	if out, err := mig.CombinedOutput(); err != nil {
		return fmt.Errorf("demo-check: migrate: %w\n%s", err, out)
	}
	if err := seed(); err != nil {
		return fmt.Errorf("demo-check: seed: %w", err)
	}

	pool, err := store.NewPool(ctx, dsn)
	if err != nil {
		return fmt.Errorf("demo-check: connect: %w", err)
	}
	defer pool.Close()

	var tenantID = uuid.MustParse("a0000000-0000-4000-8000-000000000001")
	var tenantName string
	if err := scoped(ctx, pool, tenantID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT name FROM tenants WHERE id = $1`,
			tenantID).Scan(&tenantName)
	}); err != nil {
		return fmt.Errorf("demo-check: tenant %s: %w (run make seed first)", tenantID, err)
	}
	if tenantName != demoTenant {
		return fmt.Errorf("demo-check: tenant %s is named %q, want %q (unexpected seed)", tenantID, tenantName, demoTenant)
	}
	stockBefore, err := readStock(ctx, pool, tenantID)
	if err != nil {
		return fmt.Errorf("demo-check: read stock before: %w", err)
	}

	fmt.Fprintf(os.Stderr, "demo-check: starting gateway (%s) + core (console %s)…\n", gwURL, consoleBase)
	gwProc, err := startChild(gwBin, nil, childEnv, gwLog)
	if err != nil {
		return err
	}
	defer stopChild(gwProc)
	coreProc, err := startChild(coreBin, nil, childEnv, coreLog)
	if err != nil {
		return err
	}
	defer stopChild(coreProc)

	for _, h := range []string{gwURL + "/healthz", coreMetrics + "/healthz", consoleBase + "/healthz"} {
		if err := waitHTTP(ctx, h, 60*time.Second); err != nil {
			return fail("waiting for %s: %v", h, err)
		}
	}

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar, Timeout: 15 * time.Second}

	if err := demoLogin(ctx, client, consoleBase, token); err != nil {
		return fail("login: %v", err)
	}
	convID, err := demoNewCustomer(ctx, client, consoleBase, tenantID)
	if err != nil {
		return fail("new test customer: %v", err)
	}
	fmt.Fprintf(os.Stderr, "demo-check: conversation %s\n", convID)

	for i, line := range demoLines {
		if err := demoSend(ctx, client, consoleBase, tenantID, convID, line); err != nil {
			return fail("send line %d: %v", i+1, err)
		}
		if err := waitOutbound(ctx, pool, tenantID, convID, i+1, 60*time.Second); err != nil {
			return fail("line %d %q: %v", i+1, line, err)
		}
		fmt.Fprintf(os.Stderr, "demo-check: line %d answered (%q)\n", i+1, line)
	}

	if err := demoAssert(ctx, pool, tenantID, convID, stockBefore); err != nil {
		return fail("assert: %v", err)
	}
	if err := demoDebugPane(ctx, client, pool, consoleBase, tenantID, convID); err != nil {
		return fail("debug pane: %v", err)
	}

	fmt.Printf("demo-check: PASS — Flow A on %s: 4 lines, 1 COD order confirmed, total 1350, stock -1\n", demoTenant)
	return nil
}

func mustCwd() string {
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}

// startChild runs bin as a subprocess with env, appending its output to log.
func startChild(bin string, args, env []string, log string) (*exec.Cmd, error) {
	f, err := os.Create(log)
	if err != nil {
		return nil, fmt.Errorf("demo-check: log file %s: %w", log, err)
	}
	cmd := exec.Command(bin, args...)
	cmd.Env = env
	cmd.Stdout = f
	cmd.Stderr = f
	if err := cmd.Start(); err != nil {
		f.Close()
		return nil, fmt.Errorf("demo-check: start %s: %w", bin, err)
	}
	return cmd, nil
}

func stopChild(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
}

// waitHTTP polls url until it answers 200 or ctx ends (bounded by limit).
func waitHTTP(ctx context.Context, url string, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	client := &http.Client{Timeout: 5 * time.Second}
	for {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if resp, err := client.Do(req); err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no 200 from %s within %s", url, limit)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// csrfHeaders are the headers a cookie-authenticated composer request needs
// (the same CSRF rule as the browser: HX-Request + same-origin Origin).
func csrfHeaders(base string) map[string]string {
	return map[string]string{"HX-Request": "true", "Origin": base}
}

func demoLogin(_ context.Context, client *http.Client, base, token string) error {
	body, _ := json.Marshal(map[string]string{"token": token})
	req, err := http.NewRequest(http.MethodPost, base+"/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("POST /login: status %d", resp.StatusCode)
	}
	u := resp.Request.URL
	var found bool
	for _, c := range client.Jar.Cookies(u) {
		if c.Name == console.SessionCookie && c.Value != "" {
			found = true
		}
	}
	if !found {
		return fmt.Errorf("POST /login: no %s cookie set", console.SessionCookie)
	}
	return nil
}

func demoNewCustomer(_ context.Context, client *http.Client, base string, tenant uuid.UUID) (uuid.UUID, error) {
	req, err := http.NewRequest(http.MethodPost, base+"/t/"+tenant.String()+"/customers", nil)
	if err != nil {
		return uuid.Nil, err
	}
	for k, v := range csrfHeaders(base) {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return uuid.Nil, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return uuid.Nil, fmt.Errorf("POST /t/<tenant>/customers: status %d: %.200s", resp.StatusCode, raw)
	}
	var out struct {
		ConversationID string `json:"conversation_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return uuid.Nil, fmt.Errorf("new customer response: %w (%.200s)", err, raw)
	}
	conv, err := uuid.Parse(out.ConversationID)
	if err != nil || conv == uuid.Nil {
		return uuid.Nil, fmt.Errorf("new customer conversation_id %q is not a uuid", out.ConversationID)
	}
	return conv, nil
}

func demoSend(_ context.Context, client *http.Client, base string, tenant, conv uuid.UUID, text string) error {
	body, _ := json.Marshal(map[string]string{"text": text})
	req, err := http.NewRequest(http.MethodPost,
		base+"/t/"+tenant.String()+"/c/"+conv.String()+"/send", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range csrfHeaders(base) {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("POST send: status %d: %.200s", resp.StatusCode, raw)
	}
	return nil
}

// tailLog returns the last ~40 lines of a child log for failure reports.
func tailLog(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "(unreadable: " + err.Error() + ")"
	}
	lines := strings.Split(string(raw), "\n")
	if len(lines) > 40 {
		lines = lines[len(lines)-40:]
	}
	return strings.Join(lines, "\n")
}

// scoped runs fn in one tenant-scoped transaction (the driver connects as the
// owner, so the tenant is named explicitly and the RLS setting asserted).
func scoped(ctx context.Context, pool *pgxpool.Pool, tenant uuid.UUID, fn func(tx pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		return fn(tx)
	})
}

// readStock reads the bought variant's live stock.
func readStock(ctx context.Context, pool *pgxpool.Pool, tenant uuid.UUID) (int, error) {
	var qty int
	err := scoped(ctx, pool, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT qty FROM stock_levels WHERE tenant_id = $1 AND variant_id = $2::uuid`,
			tenant, demoVariant).Scan(&qty)
	})
	return qty, err
}

// outboundCount counts the conversation's agent (outbound) replies.
func outboundCount(ctx context.Context, pool *pgxpool.Pool, tenant, conv uuid.UUID) (int, error) {
	var n int
	err := scoped(ctx, pool, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'out'`,
			tenant, conv).Scan(&n)
	})
	return n, err
}

// waitOutbound polls until the conversation has want agent replies.
func waitOutbound(ctx context.Context, pool *pgxpool.Pool, tenant, conv uuid.UUID, want int, limit time.Duration) error {
	deadline := time.Now().Add(limit)
	for {
		n, err := outboundCount(ctx, pool, tenant, conv)
		if err != nil {
			return fmt.Errorf("count outbound: %w", err)
		}
		if n >= want {
			if n > want {
				return fmt.Errorf("outbound replies = %d, want %d (an extra turn fired)", n, want)
			}
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("after %s still %d of %d agent replies (the turn never finished)", limit, n, want)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// demoAssert pins the §3.2 outcomes: one confirmed COD order with the right
// totals and receipt, one stock decrement, and the recorded turns carrying
// the prompt, the tool calls and the config version.
func demoAssert(ctx context.Context, pool *pgxpool.Pool, tenant, conv uuid.UUID, stockBefore int) error {
	var (
		orderNo     string
		fulfillment string
		payment     string
		phone       string
		total       float64
		nOrders     int
		stateName   string
	)
	err := scoped(ctx, pool, tenant, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM orders WHERE tenant_id = $1 AND conversation_id = $2`,
			tenant, conv).Scan(&nOrders); err != nil {
			return err
		}
		if nOrders != 1 {
			return nil
		}
		if err := tx.QueryRow(ctx, `
			SELECT order_no, fulfillment_state, payment_state, phone, (totals->>'total')::float8
			FROM orders WHERE tenant_id = $1 AND conversation_id = $2`,
			tenant, conv).Scan(&orderNo, &fulfillment, &payment, &phone, &total); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT state_name FROM conversations WHERE tenant_id = $1 AND id = $2`,
			tenant, conv).Scan(&stateName)
	})
	if err != nil {
		return fmt.Errorf("read order: %w", err)
	}
	if nOrders != 1 {
		return fmt.Errorf("orders for the conversation = %d, want exactly 1", nOrders)
	}
	if !strings.HasPrefix(orderNo, "ORD-") {
		return fmt.Errorf("order_no = %q, want ORD-…", orderNo)
	}
	if fulfillment != "processing" || payment != "awaiting_payment" {
		return fmt.Errorf("order = (%s, %s), want COD's (processing, awaiting_payment)", fulfillment, payment)
	}
	if phone != "01712345678" {
		return fmt.Errorf("order phone = %q, want the scripted checkout field", phone)
	}
	if total != 1350 {
		return fmt.Errorf("order total = %v, want 1350 (1290 × 1 + 60 flat delivery)", total)
	}
	if stateName != "confirmed" {
		return fmt.Errorf("conversation state = %q, want confirmed", stateName)
	}

	var lastReply string
	err = scoped(ctx, pool, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT text FROM messages WHERE tenant_id = $1 AND conversation_id = $2 AND direction = 'out'
			ORDER BY created_at DESC, id DESC LIMIT 1`, tenant, conv).Scan(&lastReply)
	})
	if err != nil {
		return fmt.Errorf("read receipt reply: %w", err)
	}
	if !strings.Contains(lastReply, orderNo) {
		return fmt.Errorf("receipt reply does not name the order (no %s in %q)", orderNo, lastReply)
	}

	stockAfter, err := readStock(ctx, pool, tenant)
	if err != nil {
		return fmt.Errorf("read stock after: %w", err)
	}
	if stockAfter != stockBefore-1 {
		return fmt.Errorf("stock PJB-BLU-M = %d after (was %d), want exactly one decrement", stockAfter, stockBefore)
	}

	var (
		nTurns     int
		firstReq   []byte
		firstSHA   string
		toolCalls  []byte
		emptySHA   int
		nWithCalls int
	)
	err = scoped(ctx, pool, tenant, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM agent_turns WHERE tenant_id = $1 AND conversation_id = $2`,
			tenant, conv).Scan(&nTurns); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT request, system_prompt_sha256 FROM agent_turns
			WHERE tenant_id = $1 AND conversation_id = $2 ORDER BY created_at, id LIMIT 1`,
			tenant, conv).Scan(&firstReq, &firstSHA); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT tool_calls, system_prompt_sha256, provider FROM agent_turns
			WHERE tenant_id = $1 AND conversation_id = $2`, tenant, conv)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var sha *string
			var provider string
			if err := rows.Scan(&toolCalls, &sha, &provider); err != nil {
				return err
			}
			// Only LLM turns record a prompt hash: deterministic turns
			// (the affirm commit) never ran a provider.
			if provider != "orchestrator" && (sha == nil || len(*sha) != 64) {
				emptySHA++
			}
			if string(toolCalls) != "" && string(toolCalls) != "[]" && string(toolCalls) != "null" {
				nWithCalls++
			}
		}
		return rows.Err()
	})
	if err != nil {
		return fmt.Errorf("read agent_turns: %w", err)
	}
	if nTurns != len(demoLines) {
		return fmt.Errorf("agent_turns = %d, want one per customer line (%d)", nTurns, len(demoLines))
	}
	if !strings.Contains(string(firstReq), "You are Rina") || !strings.Contains(string(firstReq), "Assalamu Alaikum") {
		return fmt.Errorf("first turn's recorded system prompt does not carry the configured persona/greeting")
	}
	if len(firstSHA) != 64 || emptySHA > 0 {
		return fmt.Errorf("agent_turns with a missing prompt hash: %d", emptySHA)
	}
	for _, want := range []string{"catalog_lookup", "stock_check", "checkout_collect", "order_commit"} {
		var found bool
		_ = scoped(ctx, pool, tenant, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT exists(SELECT 1 FROM agent_turns
				WHERE tenant_id = $1 AND conversation_id = $2 AND tool_calls::text LIKE $3)`,
				tenant, conv, "%"+want+"%").Scan(&found)
		})
		if !found {
			return fmt.Errorf("no recorded turn calls %s", want)
		}
	}
	if nWithCalls == 0 {
		return fmt.Errorf("no recorded turn carries tool calls")
	}
	return nil
}

// demoDebugPane proves the console's debug pane serves this conversation: the
// fragment carries the config version, the tool calls and the order.
func demoDebugPane(ctx context.Context, client *http.Client, pool *pgxpool.Pool, base string, tenant, conv uuid.UUID) error {
	var orderNo string
	_ = scoped(ctx, pool, tenant, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT order_no FROM orders WHERE tenant_id = $1 AND conversation_id = $2`,
			tenant, conv).Scan(&orderNo)
	})
	req, err := http.NewRequest(http.MethodGet,
		base+"/t/"+tenant.String()+"/c/"+conv.String()+"/debug", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET debug: status %d: %.200s", resp.StatusCode, raw)
	}
	for _, want := range []string{"Config version", "catalog_lookup", orderNo} {
		if !strings.Contains(string(raw), want) {
			return fmt.Errorf("debug pane misses %q", want)
		}
	}
	return nil
}
