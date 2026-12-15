// Test inbox (T17; BUILD-PLAN §8 card T17, CONCEPT §10): pages rendered by
// core with html/template (auto-escaping ON) + Tabler/HTMX vendored under
// /static/. The inbox lists conversations, shows the chat pane (kept live
// over SSE in Sprint 1: the server re-reads the conversation each second),
// and the composer POSTs to the console, which builds the mock webhook for
// the tenant's mock channel account, signs it with that account's secret
// and POSTs it to GATEWAY_URL/webhooks/mock — the real path, never a
// shortcut into the queue or the DB. The debug pane renders the latest
// agent_turns rows plus the conversation's order, if one exists.
//
// Everything is tenant-scoped: every page probes the path tenant under
// WithTenant first (unknown → a 404 page that never leaks), and every
// conversation id is validated against the path tenant (foreign → 404).
package console

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/wari-sul/orphis-agent-v2-backend/internal/gateway"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store"
	"github.com/wari-sul/orphis-agent-v2-backend/internal/store/db"
)

// defaultGatewayURL is GATEWAY_URL's default (BUILD-PLAN §11): the gateway
// on the loopback interface next to core.
const defaultGatewayURL = "http://localhost:8081"

// sendTimeout bounds the console's POST to the gateway (the inbox must not
// hang on a sick gateway).
const sendTimeout = 5 * time.Second

// convPageSize caps the conversation list and the chat pane (Sprint 1: a
// dev/eval tool, not a staff inbox — no pagination yet).
const convPageSize = 200

// enrichServer fills the T17 construction fields from the environment:
// GATEWAY_URL (default the loopback gateway) and HMAC_MOCK_SECRET (the
// secret the mock channel accounts reference; empty means inbox sends
// answer 500 at request time with a clear log). Called from New.
func enrichServer(s *Server, log *slog.Logger) {
	if v := strings.TrimSpace(envGet("GATEWAY_URL")); v != "" {
		s.GatewayURL = v
	} else {
		s.GatewayURL = defaultGatewayURL
	}
	s.MockSecret = []byte(envGet("HMAC_MOCK_SECRET"))
	if len(s.MockSecret) == 0 && log != nil {
		log.Warn("console: HMAC_MOCK_SECRET is not set; the test inbox composer will answer 500 until it is")
	}
}

// --- page data ---

// convSummary is one conversation-list row.
type convSummary struct {
	TenantID         string
	ID               string
	StateName        string
	CustomerName     string
	CustomerExternal string
	LastText         string
	LastAt           time.Time
	Active           bool
}

// chatMessage is one chat-pane row.
type chatMessage struct {
	Direction string
	Text      string
	CreatedAt time.Time
}

// convDetail is the selected conversation's header.
type convDetail struct {
	ID               string
	StateName        string
	CustomerName     string
	CustomerExternal string
}

// turnDebug is one debug-pane turn.
type turnDebug struct {
	ConfigVersion    int
	Provider         string
	Model            string
	PromptSHA        string
	SystemPrompt     string
	StateBefore      string
	StateAfter       string
	ToolCalls        []toolCallDebug
	Guardrail        string
	Reply            string
	LatencyMs        int
	PromptTokens     int
	CompletionTokens int
	CreatedAt        time.Time
}

// toolCallDebug is one recorded tool call (name/args/result/ms).
type toolCallDebug struct {
	Name   string
	Args   string
	Result string
	Ms     int
}

// orderDebug is the conversation's latest order, if one exists.
// PendingVerificationID (T10) names the order's open payment verification:
// the debug pane's confirm/reject buttons ride it, empty when none pends.
type orderDebug struct {
	ID                    string
	OrderNo               string
	FulfillmentState      string
	PaymentState          string
	PaymentMethod         string
	Totals                string
	PendingVerificationID string
}

// probeTenant loads the path tenant's name under WithTenant (or the query
// error — an RLS'd empty read IS the not-found). Callers map ErrNoRows to
// their 404 shape (an HTML page for browsers, JSON for the API).
func (s *Server) probeTenant(ctx context.Context, tenant uuid.UUID) (string, error) {
	var name string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		row, err := db.New(tx).GetTenant(ctx, tenant)
		if err != nil {
			return err
		}
		name = row.Name
		return nil
	})
	return name, err
}

// pageNotFound renders the unknown-tenant / unknown-conversation page (404,
// never leaks — the body names nothing but the missing path kind).
func (s *Server) pageNotFound(w http.ResponseWriter) {
	s.renderPage(w, "page-404", http.StatusNotFound, map[string]any{})
}

// listConvs reads the tenant's conversations (newest activity first) with
// the customer's display identity and the latest message text.
func (s *Server) listConvs(ctx context.Context, tenant uuid.UUID, active uuid.UUID) ([]convSummary, error) {
	var out []convSummary
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT c.id, c.state_name, c.last_msg_at,
			       COALESCE(cu.display_name, ''), cu.external_id,
			       (SELECT m.text FROM messages m
			         WHERE m.tenant_id = $1 AND m.conversation_id = c.id
			         ORDER BY m.created_at DESC, m.id DESC LIMIT 1),
			       (SELECT m.created_at FROM messages m
			         WHERE m.tenant_id = $1 AND m.conversation_id = c.id
			         ORDER BY m.created_at DESC, m.id DESC LIMIT 1)
			FROM conversations c
			JOIN customers cu ON cu.tenant_id = c.tenant_id AND cu.id = c.customer_id
			WHERE c.tenant_id = $1
			ORDER BY c.last_msg_at DESC NULLS LAST, c.created_at DESC, c.id DESC
			LIMIT $2`, tenant, convPageSize)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				state, name, ext string
				lastAt           *time.Time
				lastText         *string
			)
			var cid uuid.UUID
			if err := rows.Scan(&cid, &state, &lastAt, &name, &ext, &lastText, &lastAt); err != nil {
				return err
			}
			text := ""
			if lastText != nil {
				text = truncateRunes(*lastText, 80)
			}
			at := time.Time{}
			if lastAt != nil {
				at = *lastAt
			}
			if name == "" {
				name = ext
			}
			out = append(out, convSummary{
				TenantID: tenant.String(), ID: cid.String(), StateName: state,
				CustomerName: name, CustomerExternal: ext,
				LastText: text, LastAt: at, Active: cid == active,
			})
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []convSummary{}
	}
	return out, nil
}

// loadConv validates that conv belongs to tenant and returns its detail
// with the customer identity. Foreign ids answer pgx.ErrNoRows → the 404.
func (s *Server) loadConv(ctx context.Context, tenant, conv uuid.UUID) (convDetail, uuid.UUID, error) {
	var d convDetail
	var customerID uuid.UUID
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		var (
			name, ext, state string
			cid              uuid.UUID
		)
		err := tx.QueryRow(ctx, `
			SELECT c.id, c.state_name, cu.id, COALESCE(cu.display_name, ''), cu.external_id
			FROM conversations c
			JOIN customers cu ON cu.tenant_id = c.tenant_id AND cu.id = c.customer_id
			WHERE c.tenant_id = $1 AND c.id = $2`, tenant, conv).
			Scan(&cid, &state, &customerID, &name, &ext)
		if err != nil {
			return err
		}
		if name == "" {
			name = ext
		}
		d = convDetail{ID: cid.String(), StateName: state, CustomerName: name, CustomerExternal: ext}
		return nil
	})
	return d, customerID, err
}

// loadMessages reads the chat pane rows (oldest first).
func (s *Server) loadMessages(ctx context.Context, tenant, conv uuid.UUID) ([]chatMessage, error) {
	var out []chatMessage
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT direction, COALESCE(text, ''), created_at
			FROM messages
			WHERE tenant_id = $1 AND conversation_id = $2
			ORDER BY created_at, id LIMIT $3`, tenant, conv, convPageSize)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m chatMessage
			if err := rows.Scan(&m.Direction, &m.Text, &m.CreatedAt); err != nil {
				return err
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []chatMessage{}
	}
	return out, nil
}

// mockAccount is the tenant's mock channel account (the composer signs for
// it; the "no account" notice covers the path where seeding left none).
type mockAccount struct {
	ID         uuid.UUID
	ExternalID string
	SecretRef  string
}

// loadMockAccount returns the tenant's mock channel account (the oldest,
// Sprint 1: one per tenant).
func (s *Server) loadMockAccount(ctx context.Context, tenant uuid.UUID) (mockAccount, error) {
	var a mockAccount
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT id, external_id, secret_ref FROM channel_accounts
			WHERE tenant_id = $1 AND channel = 'mock'
			ORDER BY created_at LIMIT 1`, tenant).Scan(&a.ID, &a.ExternalID, &a.SecretRef)
	})
	return a, err
}

// --- pages ---

// serveTenantPicker renders GET / (the tenant list).
func (s *Server) serveTenantPicker(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	var tenants []tenantOut
	err := pgx.BeginFunc(r.Context(), s.pool, func(tx pgx.Tx) error {
		ids, err := db.New(tx).ListTenantIDs(r.Context())
		if err != nil {
			return err
		}
		for _, id := range ids {
			if !id.Valid || id.UUID == uuid.Nil {
				continue
			}
			err := pgx.BeginFunc(r.Context(), s.pool, func(ttx pgx.Tx) error {
				if err := store.WithTenant(r.Context(), ttx, id.UUID); err != nil {
					return err
				}
				row, err := db.New(ttx).GetTenant(r.Context(), id.UUID)
				if err != nil {
					return err
				}
				tenants = append(tenants, tenantOut{ID: id.UUID, Name: row.Name})
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	if tenants == nil {
		tenants = []tenantOut{}
	}
	rows := make([]map[string]string, 0, len(tenants))
	for _, t := range tenants {
		rows = append(rows, map[string]string{"ID": t.ID.String(), "Name": t.Name})
	}
	s.renderPage(w, "page-tenants", http.StatusOK, map[string]any{"Tenants": rows})
}

// inboxData assembles GET /t/{tenant}[?notice=] and GET /t/{tenant}/c/{conv}.
func (s *Server) inboxData(w http.ResponseWriter, r *http.Request, tenant uuid.UUID, name string, sel uuid.UUID) (map[string]any, bool) {
	data := map[string]any{"TenantID": tenant.String(), "TenantName": name}
	if n := r.URL.Query().Get("notice"); n != "" {
		data["Notice"] = inboxNotice(n)
	}
	convs, err := s.listConvs(r.Context(), tenant, sel)
	if err != nil {
		s.fail(w, err)
		return nil, false
	}
	frag := map[string]any{"Convs": convs}
	data["ConvList"] = frag
	if sel == uuid.Nil {
		return data, true
	}
	d, _, err := s.loadConv(r.Context(), tenant, sel)
	if err != nil {
		s.dbErr(w, err)
		return nil, false
	}
	msgs, err := s.loadMessages(r.Context(), tenant, sel)
	if err != nil {
		s.fail(w, err)
		return nil, false
	}
	data["Conv"] = map[string]string{
		"ID": d.ID, "StateName": d.StateName,
		"CustomerName": d.CustomerName, "CustomerExternal": d.CustomerExternal,
	}
	data["Messages"] = map[string]any{"Messages": msgs}
	return data, true
}

// inboxNotice maps the ?notice= key to merchant-readable text (unknown keys
// render nothing — the value never reaches the page raw).
func inboxNotice(key string) string {
	switch key {
	case "no-mock-account":
		return "This tenant has no mock channel account, so test customers cannot be created."
	case "created":
		return "Test customer created — send the first message below."
	}
	return ""
}

// serveInbox renders GET /t/{tenant} (no conversation selected).
func (s *Server) serveInbox(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	name, err := s.probeTenant(r.Context(), tenant)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.pageNotFound(w)
			return
		}
		s.fail(w, err)
		return
	}
	data, ok := s.inboxData(w, r, tenant, name, uuid.Nil)
	if !ok {
		return
	}
	s.renderPage(w, "page-inbox", http.StatusOK, data)
}

// serveConversation renders GET /t/{tenant}/c/{conv} (the inbox with this
// conversation selected, including the debug pane shell).
func (s *Server) serveConversation(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	conv, err := uuid.Parse(r.PathValue("conv"))
	if err != nil || conv == uuid.Nil {
		writeErr(w, http.StatusBadRequest, "path conversation is not a uuid", nil)
		return
	}
	name, err := s.probeTenant(r.Context(), tenant)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			s.pageNotFound(w)
			return
		}
		s.fail(w, err)
		return
	}
	data, ok := s.inboxData(w, r, tenant, name, conv)
	if !ok {
		return
	}
	s.renderPage(w, "page-inbox", http.StatusOK, data)
}

// serveConvList renders the conversation-list fragment (polled every 2s).
func (s *Server) serveConvList(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	if _, err := s.probeTenant(r.Context(), tenant); err != nil {
		s.dbErr(w, err)
		return
	}
	var active uuid.UUID
	if raw := r.URL.Query().Get("active"); raw != "" {
		active, _ = uuid.Parse(raw)
	}
	convs, err := s.listConvs(r.Context(), tenant, active)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.renderFragment(w, "convs", map[string]any{"Convs": convs})
}

// serveDebug renders the debug pane fragment: the latest agent_turns rows
// (config version, system prompt = request[0], state before → after, tool
// calls with args/result/ms, guardrail, model, latency, tokens) plus the
// conversation's latest order and totals, if one exists.
func (s *Server) serveDebug(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	conv, err := uuid.Parse(r.PathValue("conv"))
	if err != nil || conv == uuid.Nil {
		writeErr(w, http.StatusBadRequest, "path conversation is not a uuid", nil)
		return
	}
	if _, err := s.probeTenant(r.Context(), tenant); err != nil {
		s.dbErr(w, err)
		return
	}
	if _, _, err := s.loadConv(r.Context(), tenant, conv); err != nil {
		s.dbErr(w, err)
		return
	}
	turns, err := s.loadTurns(r.Context(), tenant, conv)
	if err != nil {
		s.fail(w, err)
		return
	}
	order, err := s.loadOrder(r.Context(), tenant, conv)
	if err != nil {
		s.fail(w, err)
		return
	}
	data := map[string]any{"Turns": turns, "TenantID": tenant.String(), "ConvID": conv.String()}
	if order != nil {
		data["Order"] = order
	}
	s.renderFragment(w, "debug", data)
}

// loadTurns reads the latest agent_turns rows (newest first) with the tool
// calls decoded for the template.
func (s *Server) loadTurns(ctx context.Context, tenant, conv uuid.UUID) ([]turnDebug, error) {
	var out []turnDebug
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT config_version, COALESCE(provider,''), COALESCE(model,''),
			       COALESCE(system_prompt_sha256,''), request,
			       COALESCE(state_before,''), COALESCE(state_after,''),
			       COALESCE(tool_calls, '[]'::jsonb), COALESCE(guardrail, '{}'::jsonb),
			       COALESCE(reply_text,''), COALESCE(latency_ms,0),
			       COALESCE(prompt_tokens,0), COALESCE(completion_tokens,0), created_at
			FROM agent_turns
			WHERE tenant_id = $1 AND conversation_id = $2
			ORDER BY created_at DESC LIMIT 10`, tenant, conv)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var (
				t                         turnDebug
				request, toolCalls, guard []byte
				version                   *int
			)
			if err := rows.Scan(&version, &t.Provider, &t.Model, &t.PromptSHA,
				&request, &t.StateBefore, &t.StateAfter, &toolCalls, &guard,
				&t.Reply, &t.LatencyMs, &t.PromptTokens, &t.CompletionTokens, &t.CreatedAt); err != nil {
				return err
			}
			if version != nil {
				t.ConfigVersion = *version
			}
			t.SystemPrompt = systemPromptOf(request)
			t.ToolCalls = toolCallsOf(toolCalls)
			t.Guardrail = string(guard)
			out = append(out, t)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []turnDebug{}
	}
	return out, nil
}

// systemPromptOf extracts request[0] (the system prompt, §8 T17) from the
// recorded provider request (a JSON array of messages).
func systemPromptOf(request []byte) string {
	var msgs []struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(request, &msgs); err != nil || len(msgs) == 0 {
		return ""
	}
	return msgs[0].Content
}

// toolCallsOf decodes the recorded tool calls [{name,args,result,ms}].
func toolCallsOf(raw []byte) []toolCallDebug {
	var calls []struct {
		Name   string          `json:"name"`
		Args   json.RawMessage `json:"args"`
		Result json.RawMessage `json:"result"`
		Ms     int             `json:"ms"`
	}
	if err := json.Unmarshal(raw, &calls); err != nil {
		return nil
	}
	out := make([]toolCallDebug, 0, len(calls))
	for _, c := range calls {
		out = append(out, toolCallDebug{
			Name: c.Name, Args: string(c.Args), Result: string(c.Result), Ms: c.Ms,
		})
	}
	return out
}

// loadOrder reads the conversation's latest order, if one exists.
func (s *Server) loadOrder(ctx context.Context, tenant, conv uuid.UUID) (*orderDebug, error) {
	var o *orderDebug
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		var (
			id             uuid.UUID
			no, fs, ps, pm string
			totals         []byte
			pendingVer     *uuid.UUID
		)
		err := tx.QueryRow(ctx, `
			SELECT o.id, o.order_no, o.fulfillment_state, o.payment_state, o.payment_method, o.totals,
			       (SELECT pv.id FROM payment_verifications pv
			         WHERE pv.tenant_id = o.tenant_id AND pv.order_id = o.id AND pv.status = 'pending'
			         ORDER BY pv.created_at DESC, pv.id DESC LIMIT 1)
			FROM orders o
			WHERE o.tenant_id = $1 AND o.conversation_id = $2
			ORDER BY o.created_at DESC LIMIT 1`, tenant, conv).
			Scan(&id, &no, &fs, &ps, &pm, &totals, &pendingVer)
		if err != nil {
			return err
		}
		o = &orderDebug{ID: id.String(), OrderNo: no, FulfillmentState: fs, PaymentState: ps, PaymentMethod: pm, Totals: string(totals)}
		if pendingVer != nil {
			o.PendingVerificationID = pendingVer.String()
		}
		return nil
	})
	if err == pgx.ErrNoRows {
		return nil, nil
	}
	return o, err
}

// --- new test customer ---

// serveNewCustomer creates a test customer (external psid test-<8 hex
// random>) on the tenant's mock channel account plus a bare 'new'
// conversation for it, then redirects into the conversation view. The bare
// row carries no config pin — the documented pre-T15 path: the next turn
// resolves the active version and its outcome writes the pin. A tenant
// without a mock account gets the inbox back with a notice (nothing is
// written).
func (s *Server) serveNewCustomer(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	if _, err := s.probeTenant(r.Context(), tenant); err != nil {
		s.dbErr(w, err)
		return
	}
	acct, err := s.loadMockAccount(r.Context(), tenant)
	if err != nil {
		if err == pgx.ErrNoRows {
			http.Redirect(w, r, "/t/"+tenant.String()+"?notice=no-mock-account", http.StatusSeeOther)
			return
		}
		s.fail(w, err)
		return
	}
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		s.fail(w, err)
		return
	}
	ext := "test-" + hex.EncodeToString(raw[:])
	var convID uuid.UUID
	tx, err := s.pool.Begin(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	defer tx.Rollback(r.Context())
	if err := store.WithTenant(r.Context(), tx, tenant); err != nil {
		s.fail(w, err)
		return
	}
	var customerID uuid.UUID
	if err := tx.QueryRow(r.Context(), `
		INSERT INTO customers (tenant_id, channel_account_id, external_id, display_name)
		VALUES ($1, $2, $3, $4) RETURNING id`,
		tenant, acct.ID, ext, "Test "+ext).Scan(&customerID); err != nil {
		s.fail(w, err)
		return
	}
	if err := tx.QueryRow(r.Context(), `
		INSERT INTO conversations (tenant_id, customer_id, state_name, state)
		VALUES ($1, $2, 'new', '{}') RETURNING id`,
		tenant, customerID).Scan(&convID); err != nil {
		s.fail(w, err)
		return
	}
	if err := tx.Commit(r.Context()); err != nil {
		s.fail(w, err)
		return
	}
	s.log.Info("console: test customer created", "tenant_id", tenant, "external_id", ext, "conversation_id", convID)
	loc := "/t/" + tenant.String() + "/c/" + convID.String()
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", loc)
		writeJSON(w, http.StatusOK, struct {
			ConversationID string `json:"conversation_id"`
		}{convID.String()})
		return
	}
	http.Redirect(w, r, loc, http.StatusSeeOther)
}

// --- composer: the real path ---

// sendRequest is POST .../send's body: a form (the composer) or JSON.
type sendRequest struct {
	Text string `json:"text"`
}

// sendText reads the customer text from a form field or a JSON body.
func sendText(r *http.Request) (string, bool) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var req sendRequest
		if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 64<<10)).Decode(&req); err != nil {
			return "", false
		}
		return req.Text, true
	}
	if err := r.ParseForm(); err != nil {
		return "", false
	}
	return r.FormValue("text"), true
}

// serveSend builds the mock webhook for the tenant's mock channel account,
// signs it with that account's secret and POSTs it to GATEWAY_URL — the
// real path, never a shortcut into the queue or the DB. It answers the
// re-read chat fragment; a gateway 4xx/5xx becomes a 502 showing the body.
func (s *Server) serveSend(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	conv, err := uuid.Parse(r.PathValue("conv"))
	if err != nil || conv == uuid.Nil {
		writeErr(w, http.StatusBadRequest, "path conversation is not a uuid", nil)
		return
	}
	if _, err := s.probeTenant(r.Context(), tenant); err != nil {
		s.dbErr(w, err)
		return
	}
	if _, _, err := s.loadConv(r.Context(), tenant, conv); err != nil {
		s.dbErr(w, err)
		return
	}
	text, ok := sendText(r)
	if !ok || strings.TrimSpace(text) == "" {
		writeErr(w, http.StatusBadRequest, "body must carry the customer text as form field or JSON {\"text\": ...}", nil)
		return
	}
	if len(text) > 2000 {
		writeErr(w, http.StatusBadRequest, "text exceeds 2000 characters", nil)
		return
	}
	acct, err := s.loadMockAccount(r.Context(), tenant)
	if err != nil {
		if err == pgx.ErrNoRows {
			writeErr(w, http.StatusConflict, "this tenant has no mock channel account", nil)
			return
		}
		s.fail(w, err)
		return
	}
	secret, err := s.mockSecret(acct.SecretRef)
	if err != nil {
		s.log.Error("console: inbox send has no secret", "tenant_id", tenant, "secret_ref", acct.SecretRef, "err", err)
		writeErr(w, http.StatusInternalServerError, "HMAC_MOCK_SECRET is not set (the mock channel account's secret cannot be resolved)", nil)
		return
	}
	sender, err := s.convSender(r.Context(), tenant, conv)
	if err != nil {
		s.dbErr(w, err)
		return
	}
	body, err := json.Marshal(gateway.MockWebhook{
		AccountID: acct.ExternalID, SenderID: sender,
		MessageID: "console-" + uuid.NewString(), Text: text,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	url := strings.TrimSuffix(s.GatewayURL, "/") + "/webhooks/mock"
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		s.fail(w, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(gateway.SignatureHeader, gateway.Sign(secret, body))
	client := &http.Client{Timeout: sendTimeout}
	resp, err := client.Do(req)
	if err != nil {
		s.log.Error("console: inbox send to gateway failed", "tenant_id", tenant, "gateway_url", s.GatewayURL, "err", err)
		writeErr(w, http.StatusBadGateway, "the gateway did not answer: "+err.Error(), nil)
		return
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		s.log.Error("console: gateway refused the inbox webhook", "tenant_id", tenant, "status", resp.StatusCode, "body", string(respBody))
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusBadGateway)
		_, _ = fmt.Fprintf(w, `<div class="alert alert-danger" role="alert">The gateway refused the message (status %d): %s</div>`,
			resp.StatusCode, templateEscape(string(respBody)))
		return
	}
	s.log.Info("console: inbox message accepted by gateway", "tenant_id", tenant, "conversation_id", conv)
	msgs, err := s.loadMessages(r.Context(), tenant, conv)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.renderFragment(w, "messages", map[string]any{"Messages": msgs})
}

// mockSecret resolves the account's secret_ref with the gateway's
// SecretLookup semantics (core holds HMAC_MOCK_SECRET, never per-account
// Page tokens — Sprint 1 is mock-channel only).
func (s *Server) mockSecret(ref string) ([]byte, error) {
	if ref == "env:HMAC_MOCK_SECRET" {
		if len(s.MockSecret) == 0 {
			return nil, fmt.Errorf("HMAC_MOCK_SECRET is not set")
		}
		return s.MockSecret, nil
	}
	return gateway.EnvSecrets(ref)
}

// convSender returns the conversation's customer external id (the webhook's
// sender).
func (s *Server) convSender(ctx context.Context, tenant, conv uuid.UUID) (string, error) {
	var sender string
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if err := store.WithTenant(ctx, tx, tenant); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `
			SELECT cu.external_id FROM conversations c
			JOIN customers cu ON cu.tenant_id = c.tenant_id AND cu.id = c.customer_id
			WHERE c.tenant_id = $1 AND c.id = $2`, tenant, conv).Scan(&sender)
	})
	return sender, err
}

// templateEscape escapes one string for the hand-built 502 fragment (every
// template-rendered path auto-escapes; this Fprintf does not).
func templateEscape(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&#34;", "'", "&#39;")
	return r.Replace(s)
}

// --- live views over SSE ---

// serveEvents streams the chat pane over SSE (Sprint 1 liveness): each
// second the server re-reads the conversation and pushes the re-rendered
// message list when it changed. The stream ends when the browser goes away.
func (s *Server) serveEvents(w http.ResponseWriter, r *http.Request) {
	tenant, ok := tenantID(w, r)
	if !ok {
		return
	}
	conv, err := uuid.Parse(r.PathValue("conv"))
	if err != nil || conv == uuid.Nil {
		writeErr(w, http.StatusBadRequest, "path conversation is not a uuid", nil)
		return
	}
	if _, err := s.probeTenant(r.Context(), tenant); err != nil {
		s.dbErr(w, err)
		return
	}
	if _, _, err := s.loadConv(r.Context(), tenant, conv); err != nil {
		s.dbErr(w, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		s.fail(w, fmt.Errorf("console: SSE needs a flushing writer"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.WriteHeader(http.StatusOK)

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var last [32]byte
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			msgs, err := s.loadMessages(r.Context(), tenant, conv)
			if err != nil {
				s.log.Error("console: SSE re-read failed", "tenant_id", tenant, "conversation_id", conv, "err", err)
				return
			}
			var buf bytes.Buffer
			if err := s.tmpl.ExecuteTemplate(&buf, "messages", map[string]any{"Messages": msgs}); err != nil {
				s.log.Error("console: SSE render failed", "err", err)
				return
			}
			sum := sha256.Sum256(buf.Bytes())
			if hmac.Equal(sum[:], last[:]) {
				continue
			}
			last = sum
			html := strings.ReplaceAll(buf.String(), "\n", "")
			html = strings.ReplaceAll(html, "\r", "")
			_, _ = fmt.Fprintf(w, "event: message\ndata: %s\n\n", html)
			flusher.Flush()
		}
	}
}

// registerInboxRoutes wires the console pages, the fragments, the composer
// and the static files into the mux. Page GETs redirect unauthenticated
// browsers to /login; every other route answers 401 JSON.
func registerInboxRoutes(mux *http.ServeMux, s *Server) {
	mux.Handle("GET /static/", staticHandler())
	mux.HandleFunc("GET /login", s.serveLoginPage)
	mux.HandleFunc("POST /login", s.serveLogin)
	mux.HandleFunc("POST /logout", s.guard(s.serveLogout))
	mux.HandleFunc("GET /", s.pageGuard(s.serveTenantPicker))
	mux.HandleFunc("GET /t/{tenant}", s.pageGuard(s.serveInbox))
	mux.HandleFunc("POST /t/{tenant}/customers", s.guard(s.serveNewCustomer))
	mux.HandleFunc("GET /t/{tenant}/convs", s.pageGuard(s.serveConvList))
	mux.HandleFunc("GET /t/{tenant}/c/{conv}", s.pageGuard(s.serveConversation))
	mux.HandleFunc("GET /t/{tenant}/c/{conv}/debug", s.pageGuard(s.serveDebug))
	mux.HandleFunc("GET /t/{tenant}/c/{conv}/events", s.guard(s.serveEvents))
	mux.HandleFunc("POST /t/{tenant}/c/{conv}/send", s.guard(s.serveSend))
}

// pageGuard is the browser guard: bearer or live session cookie proceeds;
// anything else is sent to /login (HTMX fragments degrade to the login
// page — the operator logs in again).
func (s *Server) pageGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		kind := s.authenticate(r)
		if kind == authNone {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		if kind == authCookie && isStateChanging(r.Method) && !csrfOK(r) {
			writeErr(w, http.StatusForbidden, "CSRF check failed (the request needs the HX-Request header and a same-origin Origin)", nil)
			return
		}
		next(w, withAuthKind(r, kind))
	}
}

// envGet reads one env var (a variable so tests can stub it without
// touching the process environment).
var envGet = os.Getenv

// poolOf exposes the server's pool for tests in this package.
func (s *Server) poolOf() *pgxpool.Pool { return s.pool }
