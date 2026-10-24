# BUILD-PLAN — Sprint 1: Vertical Spine + Test Inbox

> v1.6 · Oct 2026 · Companion to `CONCEPT.md` (v0.6), `AUDIT.md` (§10 addendum, §11 plan audit, §12 repo-state audit, §13–§14 T2 audits).
> Changelog: **v1.6** — sprint restructured by the human (2026-10-16: "get the backend and an inbox integration for an eval or demo … with a wired inventory and some configuration for the agent"): Sprint 1 now ends in a **test inbox + admin console** (§1, §2, §3, §5) driven by DeepSeek with the fake provider for tests; agent config v1 defined (§7.4) and new tables `tenant_config_versions`, `agent_turns` (§6); conversations pin their config version (CONCEPT §15); the console is served by the **core** binary (CONCEPT §10, no third instance); `checkout_collect` gains an additive `quote` response (§7.2); new cards T15–T18, T7/T9/T14 amended; T10–T13 moved to Sprint 2 with a new T19 (real Messenger) (§8b); dispatch order and checkpoints (§8, §9); env (§11). Task ids are never reused or renumbered. **v1.5** — T3 (PR #3): claim function returns ids and claim metadata only (never payload); global default-privileges revoke in `0003`; `jobs.lease_until`; dedupe per tenant (`unique(tenant_id, dedupe_key)` replaces `unique(dedupe_key)`); `(kind, status, run_at, id)` + partial `(kind, lease_until, id) WHERE status='running'` replace `(status, run_at)`; claim leases capped at 1 day server-side; claims fenced by `claim_token` + handler row lock + handler timeout; data-migration rule under FORCE RLS. **v1.4** — pre-T3 refinements (PR #2): `orphis_system` provisioning + definer `search_path` (§6); T3/T4 cards name their definer functions; §7.1 `message.out` payload + per-type dedupe keys; §7.2 idempotency key `order:<conversation_id>` + LLM-visible tool set; §7.3 `payment_route` branches; T10 resized [M]. **v1.3** — `c238d6c` (A3-1 Option A: §7.3 order, T9/T10; step-7 items A3-4/A3-6/A3-8/A3-9/A3-11 in §6/§7.1/§7.2/T5/T12/T13) was applied by another agent without a ruling, then **ratified by the human on 2026-10-15 after review** ("go with your recommendation"); `orhis_` role-name typos in §6 fixed; §6 definer-ownership sentence aligned with the A3-4 spec. **v1.2** — retro-bump for the unversioned access-model edits in `0d0c510` and `d520257`, plus R1 (AUDIT §13/§14): §4.6 rule wording, §5 tool count + Makefile targets, §6 constraints back-documented and access model updated, T2 acceptance "0 rows", §7.2 tool-name mapping, §11 `ADMIN_TOKEN`.
> **This document is written to be executed by AI coding agents under 1 human reviewer.** Task cards are independent units of work with explicit acceptance tests. Frozen interfaces may not be changed without human approval.
> Target: **1–2 focused human-days** (agents generate; human reviews invariants + runs acceptance). Realistic elapsed: 2–3 days (see AUDIT §11).

---

## 1. Mission

Build the **vertical spine** of Orphis — the real code path (HTTP webhook → gateway → queue → orchestrator → agent → tools → Postgres) on a **mock channel** — exercised end-to-end through a **test inbox** in Sprint 1 and by a **simulator** (a flash-sale scenario with hundreds of synthetic customers) in Sprint 2. Tests and CI use a **fake LLM provider**.

**Sprint 1 target (v1.6):** the spine plus a **test inbox** a person can use to talk to the agent as a customer, with the **inventory wired** (editable products, variants and stock that the agent's tools read) and a **per-tenant agent configuration** (persona, language, business info, payment and delivery rules, handover) that shapes every reply. Replies come from DeepSeek in the demo and from the fake provider in tests.

**What success looks like at the end of Sprint 1:** `make demo` starts the stack; in the console a person picks a tenant, edits its config and stock (the stock through the T16 API if the T18 inventory page is cut, §9), opens the test inbox, chats as a new customer (a new conversation uses the config saved last; a running one keeps the version it started with), gets replies in the configured persona and language, is quoted the right total, completes a COD order, and sees the stock drop in the inventory page (through the T16 API if the T18 page is cut, §9) and the agent's prompt and tool calls in the debug pane. `make burst` still proves the stock race. No real Meta and no real money yet — those are Sprint 2 (§8b).

The simulator mission (hundreds of synthetic customers through the full path, JSON report) moves to Sprint 2 (T11).

## 2. Non-goals (explicit — agents must NOT build these)

- UI/dashboards beyond the **test console** (T17/T18: test inbox, inventory page, agent-config form — rendered by the core service per CONCEPT §10: Tabler + Go templates + HTMX, SSE for the live inbox, no build step). No analytics, staff inbox/takeover, verification queue or tenant dashboard — v1 later. The test inbox is a dev/eval tool, not CONCEPT §4.6's staff inbox.
- Real channel integrations in Sprint 1 — mock channel only; **real Messenger is Sprint 2's first card (T19)**; WhatsApp/Telegram later. App Review happens in parallel off-code
- Auth/login/sessions — a single static admin token (`ADMIN_TOKEN`) guards the console and admin API; the one carve-out is the console login (T17), which exchanges that token for a short-lived session — no users, passwords or roles. The console listens on loopback unless explicitly overridden
- Credits/billing/metering dashboards — schema hooks only (`usage_events` table may be omitted entirely in sprint)
- ASR, voice notes (text-only sprint), vision/image SKU lookup (text SKU only)
- Negotiation/bargaining flow (tool-level price floor placeholder only)
- Returns flow, notifications bots (Telegram/email), receipts as PDF (structured JSON receipt only)
- k8s, multi-region, HA, backups (separate ops track)

## 3. Definition of Done (sprint acceptance)

All commands run from repo root, `make test` green:

1. **Burst stock test**: `make burst` → 100 parallel checkout commits vs stock 20 → **exactly 20 successes, 80 clean `sold_out` rejections, 0 errors, commit p99 < 1s**.
2. **Test inbox demo** (CP3, §9). *Scripted* (`make demo-check`, fake provider, CI) — everything code controls: a message sent from the inbox goes through the signed webhook and a reply comes back; the recorded system prompt carries the configured persona, language and greeting, and after a config edit a **new** conversation's prompt carries the new values while the running one keeps its pinned version; the quote's total matches price × qty + delivery charge; a COD order reaches `confirmed`; stock decrements; the debug pane shows the turn's prompt, tool calls and config version. *Manual, once* (`LLM_PROVIDER=deepseek`, transcript or screenshots in the T14 PR note): the replies actually follow the configured persona and language. *(Full 300-customer simulation moved to Sprint 2, T11.)*
3. **Webhook ACK**: at a 300 req/s webhook smoke (CP1), webhook ACK p99 **< 500 ms** (measured at gateway HTTP layer).
4. **Dedupe**: replayed webhook (same message id) → single processing, single reply (test asserts).
5. **Idempotent commit**: replaying `order_commit` with the same idempotency key → exactly one order.
6. ~~Crash-resume~~ — moved to Sprint 2 (T12).
7. **Isolation**: cross-tenant test — tenant B's customer query can never see tenant A's products/stock/orders (RLS smoke test must fail closed); the same holds for every console/admin endpoint (T9, T15–T17).
8. `README.md`: how to `make up`, migrate, seed, run the stack and console (`make demo`), burst; `.env.example` complete.

## 4. Ground rules for agents (read before any task)

1. **Frozen interfaces** (§7): event schema, tool JSON contracts, state-machine names, table/column names for `tenant_id`-scoped tables. Change requires human approval — propose, don't patch.
2. **One task = one commit** (or one PR). No drive-by refactors. No new dependencies without listing them in the PR note.
3. **Tests are the deliverable, not the afterthought.** Every task ships with its acceptance test; `make test` must stay green.
4. **Dumb pipes rule**: the gateway contains NO domain logic, NO LLM calls.
5. **State machine owns commerce state**; the LLM never decides order state. Facts (stock/price/order) may only come from tool results.
6. **Everything tenant-scoped**: every query runs under `store.WithTenant` (RLS), and queries also name their `tenant_id` explicitly; the only cross-tenant path is the named SECURITY DEFINER functions of §6.
7. **Sequential dispatch**: agents work one task at a time (single-writer to the repo). Parallelism only via human splitting docs/tests.
8. If ambiguous: **ask the human**, do not invent. Log the question in the PR note.

## 5. Repo layout (create exactly this)

```
orhis-agent-v2-backend/     # repo root (= working directory)
├─ cmd/
│  ├─ gateway/main.go        # HTTP webhook in + outbound sender
│  ├─ core/main.go           # workers + agent runtime + orchestrator + console HTTP (T15–T18)
│  └─ sim/main.go            # simulator driver (MAKE targets call this)
├─ internal/
│  ├─ events/                # versioned event schema + codec (FROZEN)
│  ├─ queue/                 # jobs table: enqueue-in-tx, SKIP LOCKED consumers
│  ├─ store/                 # sqlc output + repos + RLS session helper
│  ├─ orchestrator/          # state machine, per-conversation serialization, debounce
│  ├─ agent/                 # runtime loop, guardrails, prompt from agent config
│  │  └─ providers/          # fake/ (tests, CI), deepseek/ (demo; LLM_PROVIDER=deepseek)
│  ├─ agentcfg/              # agent config v1 (§7.4): types, defaults, validation, versioned store
│  ├─ console/               # admin API + test inbox UI, served by core: templates/static embedded (Tabler, HTMX vendored)
│  ├─ tools/                 # tool registry + 5 sprint tools (§7.2)
│  ├─ gateway/               # channel adapters: mock/ first; hmac, dedupe, throttle
│  ├─ sim/                   # scenarios, personas, driver, metrics, transcripts
│  └─ obs/                   # slog setup (tenant_id, conversation_id fields), metrics registry
├─ migrations/               # 0001_init.sql (+ RLS), 0002_queue.sql ...
├─ fixtures/                 # scenarios/*.yaml, personas.yaml, catalog_seed.json, bangla_strings.yaml
├─ artifacts/                # gitignored: transcripts/, report.json
├─ docs/                     # this doc set (CONCEPT, AUDIT, BUILD-PLAN, COMPETITORS, FRONTEND)
├─ docker-compose.yml        # postgres:16, redis:7
├─ Makefile                  # up/down/migrate/seed/sqlc/test/run-*/burst/demo/demo-check/simulate/smoke-live
└─ .env.example
```

## 6. Minimal schema (migrations/0001_init.sql + 0002_queue.sql)

All tenant-scoped tables: `tenant_id uuid NOT NULL` + **RLS enabled and forced**, policy in the nullif form `tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid` (unset setting → 0 rows, never a cast error); the `tenants` table policy compares `id`. The harness sets the GUC per transaction via `WithTenant`.

| Table | Key columns (beyond tenant_id) | Constraints |
|---|---|---|
| tenants | id pk, name | |
| channel_accounts | id pk, channel ('mock'), external_id, secret_ref | unique(channel, external_id) |
| tenant_settings | tenant_id pk, config jsonb, version int | |
| customers | id pk, channel_account_id, external_id, display_name | unique(tenant_id, channel_account_id, external_id) |
| conversations | id pk, customer_id, state_name text, state jsonb, version int, last_msg_at | state_name CHECK (the 15 §7.3 names) |
| messages | id pk, conversation_id, direction(in/out), channel_msg_id, content_type, text, media_ref | unique(channel_account_id, channel_msg_id) — **dedupe** |
| jobs | id bigserial pk, kind, payload jsonb, dedupe_key text, run_at, status, attempts, locked_by, locked_at, lease_until, claim_token | unique(tenant_id, dedupe_key); idx(kind, status, run_at, id); partial idx(kind, lease_until, id) WHERE status='running'; status CHECK (queued/running/done/dead); running ⇒ lease_until set |
| products | id pk, title, description, specs jsonb | |
| variants | id pk, product_id, sku, attrs jsonb, price numeric, sale_price, sale_window tstzrange | unique(tenant_id, sku); price >= 0, sale_price >= 0 |
| stock_levels | variant_id pk, qty int | check(qty >= 0) — **the invariant** |
| stock_movements | id pk, variant_id, delta int, reason, ref_id | append-only |
| orders | id pk, order_no, customer_id, conversation_id, fulfillment_state, payment_state, payment_method, totals jsonb, address jsonb, phone, idempotency_key | unique(tenant_id, idempotency_key); unique(tenant_id, order_no); fulfillment_state / payment_state CHECK (CONCEPT §4.3 tracks) |
| order_items | order_id, variant_id, qty, unit_price | pk(order_id, variant_id); qty > 0; unit_price >= 0 |
| payment_verifications | id pk, order_id, txn_id, amount, proof_ref, status(pending/confirmed/rejected) | amount >= 0 |
| pending_news | id pk, customer_id, channel_account_id, kind, payload jsonb, status(armed/delivered) | P0-2 safeguard stub |
| tenant_config_versions *(v1.6, T15)* | version int, config jsonb, created_at, created_by text | pk(tenant_id, version); append-only — enforced: an explicit `REVOKE UPDATE, DELETE` from `orphis_app` (0001's default privileges grant them on every new table), tested in T15; `tenant_settings.version` = the active (latest) version |
| agent_turns *(v1.6, T7)* | id pk, conversation_id, in_message_ids uuid[] (the batch the turn answered; empty until T9 persists inbound messages), config_version, provider, model, system_prompt_sha256, request jsonb (the messages sent to the provider, system prompt included), state_before, state_after, tool_calls jsonb `[{name,args,result,ms}]`, guardrail jsonb, reply_text, latency_ms, prompt_tokens, completion_tokens, created_at | idx(tenant_id, conversation_id, created_at); one row per agent turn — the debug pane and eval record; holds customer text (same retention as `messages`) |

**Access model (decided, T2):**
- The compose DSN user is a superuser → it bypasses RLS entirely. Therefore: migration 0001 creates a **`NOLOGIN NOBYPASSRLS` role `orphis_app`** with table/sequence grants plus `ALTER DEFAULT PRIVILEGES` (so future tables/sequences are covered); the app pool does **`SET ROLE orphis_app` on connect**. `make migrate` / `make seed` (admin ops) connect as the owner without the role switch — seeding tenant bootstrap rows needs owner rights.
- `orphis_app` creation is race-safe (concurrent first migrations on a fresh cluster) and its attributes are enforced on a pre-existing role (`NOLOGIN NOSUPERUSER NOBYPASSRLS`, altered only when wrong). In the production model a DBA pre-creates `orphis_app`; the non-superuser owner needs no CREATEROLE.
- `store.WithTenant` sets `app.tenant_id` **and** re-asserts `role = orphis_app` transaction-locally (one round trip) — a second layer on top of the connect-time `SET ROLE`. sqlc queries also carry an explicit `tenant_id` predicate (defence in depth on connections that bypass RLS). Ops: never front the app pool with a pooler whose reset query is `DISCARD ALL` (it resets the session role; only the per-transaction re-assertion would remain).
- RLS policies use the **nullif form**: `tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid` — unset setting yields 0 rows (the literal cast form errors instead).
- Parent tables expose `unique(tenant_id, id)`; children use composite FKs — cross-tenant links are impossible even for the owner.
- **Cross-tenant system access** (queue claim, channel-account resolution; T3/T4; *v1.6:* the console's tenant list, T15 — `orphis_list_tenant_ids()`, ids only, for which `orphis_system` also gets `SELECT (id)` on `tenants`, extending the A3-4 privilege list below) only via narrow **SECURITY DEFINER** functions (ownership, grants and `search_path` per the A3-4 spec below); after they return a `tenant_id`, all work runs under `WithTenant`. No **tenant** table is RLS-exempt; infrastructure metadata (`goose_db_version`) is owner-only — a documented carve-out, not tenant data. 0001 **explicitly revokes** it (and its sequence) from `orphis_app`: goose creates that table before 0001's `ALTER DEFAULT PRIVILEGES`, so today it gets no grants only by ordering; the revoke makes the carve-out independent of that.
- **SECURITY DEFINER spec (A3-4 — required before T3/T4):** each cross-tenant function gets `REVOKE ALL ON FUNCTION … FROM PUBLIC` **and** `GRANT EXECUTE … TO orphis_app`; `SET search_path = pg_catalog, pg_temp` with every table reference schema-qualified (`public.jobs`); is owned by a dedicated **`orphis_system`** role (`NOLOGIN NOSUPERUSER BYPASSRLS`) with table privileges only on `jobs` and `channel_accounts` (plus `CREATE` on schema `public`, below); and returns only identifiers and claim metadata (ids, `tenant_id`, for the queue the attempt count and claim token, for channel resolution the account's `secret_ref` — a reference name such as `env:HMAC_MOCK_SECRET`, never the secret) — never tenant payload, which is read afterwards under `WithTenant`. **Provisioning** mirrors `orphis_app`: the migration creates `orphis_system` only when it is missing (race-guarded; creating a BYPASSRLS role needs a superuser/BYPASSRLS migrator, i.e. dev/CI), otherwise a DBA pre-creates it. `ALTER FUNCTION … OWNER TO orphis_system` requires the migrating owner to be able to `SET ROLE orphis_system` and `orphis_system` to hold `CREATE` on schema `public` — so the migration grants `CREATE ON SCHEMA public` to it, and in the production model the DBA grants `orphis_system` to the owner (the test harness does the same for its non-superuser owner). `0003` adds a **global** `ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC` for the migrating owner (before the first function; a per-schema `IN SCHEMA` revoke cannot override the built-in PUBLIC default). A catalog test asserts every `prosecdef` function is owned by `orphis_system`, has a pinned `search_path`, and is not executable by PUBLIC. Rationale: Postgres defaults grant EXECUTE to PUBLIC, and in dev the migration owner is a superuser — both must be pinned down explicitly, since these functions are the only cross-tenant path.
- **Functions are deny-by-default:** `0003`'s global default-privileges revoke means any function a migration adds is not executable by PUBLIC. It does **not** reliably cover `CREATE EXTENSION`: a trusted extension's install script runs as the bootstrap superuser, so its functions keep PUBLIC EXECUTE under a non-superuser owner — a migration adding an extension must REVOKE/GRANT its functions explicitly (and `TestSecurityDefinerFunctions` will flag any it leaves executable by the app). A function `orphis_app` must call needs an explicit `GRANT EXECUTE`, and `TestSecurityDefinerFunctions` lists what the app role may execute — so adding one is a reviewed change.
- **Data migrations under FORCE RLS:** a migration that reads or rewrites tenant rows runs as the owner, which (when non-superuser) is bound by FORCE and has no tenant set — it would silently see/update nothing. Such a migration lifts FORCE on the table (`NO FORCE` … `FORCE`) around the statement; goose runs each migration in one transaction, so FORCE is never off outside it.
- Two schema notes settled (A3-8): the **waitlist has no table** — it lives in `conversations.state`; the **customer name lives in `orders.address.name`**, not a separate column.
- Command homes (decided): `make migrate` → `go run ./cmd/core migrate`; `make seed` → `go run ./cmd/sim seed` (fixtures never ship in deployed binaries).
- Open item: production should use a non-superuser login role — a session that authenticates as superuser can always `RESET ROLE`. If the prod owner is itself non-superuser, it also needs `GRANT orphis_app TO <owner>` so the pool can `SET ROLE`. The app pool should ultimately log in as a role that is neither the table owner (an owner can lift FORCE RLS) nor a member of `orphis_system` (it could `SET ROLE` to a BYPASSRLS role): until then RLS on the pool is a fence against mistakes, not against code running on it.

**Queue**: no external broker. `jobs` table + consumers claiming through `orphis_claim_jobs` (`FOR UPDATE SKIP LOCKED`), liveness via `lease_until` + `claim_token` (see T3), `attempts` with backoff via `run_at`, dedupe via a `(tenant_id, dedupe_key)` unique index. **Enqueue happens inside the same transaction as the business write** (see T8 order_commit).

## 7. Frozen interfaces

### 7.1 Internal message event (v1) — `internal/events`

```json
{
  "event_id": "uuid",
  "schema_version": 1,
  "type": "message.in | message.out | staff.action | delivery.update",
  "tenant_id": "uuid",
  "channel_account_id": "uuid",
  "dedupe_key": "<channel>:<channel_account_id>:msg:<channel_msg_id>",
  "received_at": "RFC3339",
  "payload": { "conversation_ref": "psid:<id>", "text": "...", "media_ref": null }
}
```

`dedupe_key` is **channel- and account-scoped** (A3-8): platform message ids are only unique within an account, so a bare `<id>` could collide across tenants. Per type: `message.in` → `<channel>:<channel_account_id>:msg:<channel_msg_id>` · `message.out` → `out:<message_id>` (the outbound `messages` row) · `staff.action` → `staff:<verification_id>` (first tap wins, CONCEPT §4.8 — a later confirm/reject for the same verification is a duplicate) · `delivery.update` → `delivery:<order_id>:<fulfillment_state>`. Payloads: `message.in` as above; `message.out` `{conversation_ref, text}` (the gateway's send task, T4); `staff.action` (T10) `{action: "confirm"|"reject", verification_id, staff_ref}`.

### 7.2 Tool contracts (JSON; tenant-scoped server-side) — `internal/tools`

| Tool | Request | Response | Invariants |
|---|---|---|---|
| `catalog_lookup` | `{query_type: "sku"\|"text", sku?, text?}` | `{found, product:{id,title,specs}, variants:[{id,sku,attrs,price,sale_price}]}` | read-only |
| `stock_check` | `{variant_id}` | `{qty_available}` | read-only; returns live count |
| `checkout_collect` | `{name, phone, address, qty, payment_method}` | `{ok, errors[], quote?}` (`currency` is the constant `BDT` in Sprint 1) | validates BD phone `01[3-9]\d{8}`; qty 1–N cap; *v1.6 (additive):* when `ok`, `quote: {currency, unit_price, qty, subtotal, delivery_charge, total, prepay_amount, payment_instructions}` computed server-side from the price in `conversations.state` and the conversation's pinned config — so totals the agent states come from a tool result; T9's turn outcome stores the latest quote in `conversations.state.quote` |
| `order_commit` | `{conversation_id, variant_id, qty, contact, payment_method}` | `{order_id, order_no, fulfillment_state, receipt_json}` | **orchestrator-invoked, never LLM-invoked** (A3-6): price is read from `conversations.state` (written when the catalog/quote tool returned), never from the request; `idempotency_key` is derived server-side as `order:<conversation_id>` — one order per conversation in the sprint (Flow B opens a new conversation after a terminal state), so a retry after a crash or a version bump maps to the same key; atomic decrement (§8.2 CONCEPT) |
| `escalate` | `{reason, summary}` | `{ok}` | stub: sets conversation state |

**LLM-visible tool set:** `catalog_lookup`, `stock_check`, `checkout_collect`, `escalate`. `order_commit` is never offered to the model (T7 must not register it with the provider).

Naming: tool names are snake_case because function-calling APIs do not allow `.` in names. Mapping from CONCEPT §9: `catalog.lookup` → `catalog_lookup` · `stock.check` → `stock_check` · `checkout.collect` → `checkout_collect` · `order.create` → `order_commit` · `human.escalate` → `escalate`. The other CONCEPT §9 tools are not in the sprint.

### 7.3 Conversation state machine — `internal/orchestrator` (FROZEN names)

`new → greeting → product_lookup → variant_select → availability → checkout_collect → order_committed → payment_route → awaiting_verification → confirmed`
Branches: `sold_out → waitlist_offer → closed_soldout` · `escalated` (any state) · `closed_timeout` (TTL).
Terminal set (for simulator reporting, T11): `{confirmed, closed_soldout, escalated, closed_timeout}`.
`payment_route` branches on the tenant config for the chosen method: **no prepayment required** (plain COD) → `confirmed`; **prepayment required** (prepay, or COD with a prepaid delivery charge) → `awaiting_verification`.

> **A3-1 ruling (Option A, applied):** the order is created and **stock committed at `order_committed`** — i.e. at checkout completion, before payment verification. This follows CONCEPT locked decision #11 and §8.2 (burst FCFS: "first commit wins"), matches the shipped DDL (`payment_verifications.order_id NOT NULL`), and is the only ordering under which FCFS is meaningful. Verification then runs *against* the existing order; an expiry/rejection path releases stock to the waitlist (T3+ expiry job). Names unchanged from the original freeze — only the order moved.

Transitions are **explicit code** (table-driven), triggered by (a) tool results, (b) classified customer intents (greeting/affirm/deny/variant_answer/checkout_field/order_status…), (c) staff actions, (d) timers. The LLM proposes phrasing and tool calls; it never moves states.

### 7.4 Agent configuration v1 — `internal/agentcfg` (frozen from T15)

`tenant_settings.config` holds the tenant's **active** agent config; every save writes a new `tenant_config_versions` row and bumps `tenant_settings.version` in the same transaction (optimistic: the save names the version it edited; a stale one → 409). **Versions pin per conversation** (CONCEPT §15): a conversation records the active version when it is created (in `conversations.state`; T15 adds this write to conversation creation) and every turn uses that version from `tenant_config_versions`, so rules never change mid-checkout; new conversations get the latest. A conversation without a pin (created before T15) gets one on its next turn: the turn resolves the version **once, at its start**, uses it for the prompt and the rules, and its outcome transaction writes that same version. The seed ships one default per tenant. Decoding is strict (unknown fields rejected), the document ≤ 64 KiB, each text field length-capped.

```json
{
  "schema": 1,
  "agent":    { "name": "Rina", "disclosure": "ami Dhaka Threads er AI assistant", "tone": "friendly|formal|playful",
                "emoji": "none|light|rich", "language": "auto|bn|banglish|en", "greeting": "...", "max_reply_chars": 600 },
  "business": { "store_name": "...", "about": "...", "hours": "...", "service_area": "...", "delivery_time": "..." },
  "commerce": { "payment_methods": [ { "method": "cod|bkash|nagad|bank", "prepay": "none|delivery_charge|full", "instructions": "..." } ],
                "delivery_charge": { "flat": 60 }, "max_qty_per_order": 5, "required_fields": ["name", "phone", "address"] },
  "knowledge":{ "policies": { "returns": "...", "exchange": "...", "warranty": "..." }, "faq": [ { "q": "...", "a": "..." } ] },
  "handover": { "keywords": ["manager", "human"], "message": "...", "quiet_minutes": 60 },
  "guardrails": { "banned_topics": ["politics"], "unknown_answer": "say_not_listed|escalate" }
}
```

**Who enforces what** (§4 rule 5 — config never lets the LLM decide commerce state): `commerce.*` and `handover.keywords` are enforced **in code** — `checkout_collect` accepts only listed methods, caps qty at `max_qty_per_order`, requires `required_fields` (a subset of the contract's `name`/`phone`/`address` that must include `phone` and `address` — delivery needs them) and returns the `quote`; `payment_route` branches on the chosen method's `prepay` (`none` → `confirmed`, otherwise → `awaiting_verification`); `order_commit` adds `delivery_charge` to `orders.totals`; a keyword match moves the conversation to `escalated` and sends `handover.message`; on **every** entry into `escalated` (keyword or the `escalate` tool), for `quiet_minutes` from the escalation the customer's further messages are recorded on the escalated conversation **without an agent reply** (a person is meant to take over — staff takeover itself is v1.5), and only then does T9's Flow B rule open a new conversation. `agent.*`, `business.*`, `knowledge.*` and `guardrails.*` shape the **system prompt** only; tenant text is placed in the prompt as data, customer text is never merged into it. The guardrail of T7 (numeric stock/price claims must come from a tool result) applies whatever the config says. The one config value it also accepts is `commerce.delivery_charge.flat` (so the agent can answer "delivery charge koto?" before checkout); totals and the chosen method's payment instructions come from the `checkout_collect` quote, and the qty cap from its `errors`. No other config number is whitelisted — prices belong in the catalog, not in FAQ text. Delivery charge is **flat** in Sprint 1; zone-based charges need the address zone from `checkout_collect`, which is a §7.2 contract change (Sprint 2, human approval).

## 8. Task cards (dispatch in order)

**Sprint 1 dispatch order (v1.6):** T1 → T2 → T3 → T4 → T5 (CP1) → T6 → **T15** → T7 → T8 (CP2) → T9 → **T16** → **T17** → **T18** → T14 (CP3). Cards are listed by id below; the order above wins. T10–T13 and T19 are Sprint 2 (§8b). Ids are never reused or renumbered (audit records cite them).

| Size weight (progress tracking) | S = 1 · M = 2 · L = 3 — Sprint 1 total 27 |
|---|---|

**T1 · Repo scaffold, CI, compose** — [S]
Deliverable: layout §5, **on top of the existing git repo — already initialized with remote `origin` (`wari-sul/orhis-agent-v2-backend`) and commit `97f69e4`; do NOT re-init.** Keep existing `AGENTS.md`, `CLAUDE.md`, `docs/`, `.gitignore`, `README.md`; `docker-compose.yml` (postgres:16, redis:7); Makefile — full command surface from §5 (layout) + `AGENTS.md`, with `migrate`/`simulate`/`burst`/`smoke-live` as stubs (each prints "not implemented — lands in T<n>" and **exits 1**; a stub must never look like success); `.env.example`; extend README with run instructions.
Acceptance: `make up` works from a clean clone; `make test` passes (may be trivial); CI workflow runs `make test` on push.

**T2 · Schema + RLS + sqlc** — [M]
Deliverable: migrations §6; RLS policies; sqlc config + generated store; `store.WithTenant(ctx, tx, tenantID)` helper; seeds (2 tenants, catalog fixture).
Acceptance: `make migrate` idempotent; RLS test: query without tenant set returns 0 rows.

**T3 · Job queue module** — [M]
Deliverable: `internal/queue` — `Enqueue(tx, tenantID, kind, payload, dedupeKey, runAt)`, `Consume(ctx, kind, handler)` with SKIP LOCKED, heartbeat, retry/backoff, dead-letter after N attempts.
- **Enqueue** names the job's tenant and runs inside a `WithTenant` transaction for that tenant (RLS rejects any other); the job commits with the caller's business write. `dedupe_key` is unique **per tenant**.
- **Claim:** consumers claim across tenants **only** through the SECURITY DEFINER function `orphis_claim_jobs(kind, worker, max_jobs, lease)` (§6 A3-4; lease ≤ 1 day, max_jobs ≤ 1000), which returns `(job_id, job_tenant_id, job_attempts, job_claim_token)` only. Leases are stored on the job (`lease_until`), so expiry is judged by the holder's lease. Each claim issues a fresh `claim_token` (**fencing token**) that every later statement on the job must present. `jobs.status` CHECK: `queued / running / done / dead`.
- **Run:** a committed, token-fenced update first sets the **run lease**, sized as start's window + the connection wait + the run transaction (lock wait, handler timeout, abandonment margin, finish window) + a rollback + the fallback window (named once in code, shared by the sizing and the reservations). If shutdown is seen before the handler starts (one landing at that very moment reaches the handler as a cancelled context), the handler is not run and the job is released with the attempt refunded (best-effort: if no release can be written before the run lease passes, a later reclaim counts the attempt); if the steps before the handler left it less than min(Timeout, 1s) of the lease, it is not run either and the one outcome rule applies (as for any pre-handler problem). Every later step of an on-time run — the connection wait, the run transaction, the handler (its Timeout is clamped to leave the finish window inside the lease), the watchdog and the fallback — derives its deadline from that lease, so none can outlive it (correct by construction, not by the sum; `start` acquires its connection before the lease clock starts); a fallback that would start past it is skipped rather than racing a reclaim. The exception is an abandoned run that returns late (below): its outcome writes are not lease-bounded and rely on the row lock and the token fence alone. The handler then runs in a savepoint of a transaction that **row-locks the job** (`FOR NO KEY UPDATE`), so no claim can take a job whose handler is alive. The queue's `lock_timeout` covers its own statements only; handlers run with the session default (the login role's / database's setting). The outcome — completion, failure with backoff (dead-letter at MaxAttempts), or release — is written in that same transaction, or, if it cannot be, in a fresh token-fenced transaction (safe under the run lease; for an abandoned run that returns late the lease has usually expired, so that fallback is best-effort — a reclaim may win and the late error then goes uncounted).
- **One outcome rule:** during shutdown the job is released and the attempt refunded; otherwise any error (including the handler timeout) is a counted failure with backoff, so no persistent error can loop a job. The one exception a handler can ask for is `queue.Snooze(d)` (added in T4 for the outbound rate limit): its writes roll back and the job is requeued after `d` with the attempt refunded — a wait, not a failure. Only claimed-but-unstarted batch jobs are heartbeated; a heartbeat never shortens a lease or waits on a handler's row.
- **Batches** run in `run_at` order (BatchSize ≤ 1000, the claim's cap; default 1). With BatchSize > 1, unstarted jobs depend on heartbeats getting pool connections — size the pool accordingly, or a lapsed lease costs a reclaim and an attempt.
- **Shutdown:** `Consume` returns once in-flight handlers have returned or had a short grace (`min(Lease, 5s)`) and the queue's own bookkeeping (start and release are bounded by their windows, tens of seconds against a slow database; a run already past `start` finishes its setup and outcome write under the run lease, not cut short at shutdown — cutting a successful handler's commit would re-run it — so against a very slow database this can take up to the run lease) has ended — give the process a stop timeout above that; call `Consumer.Wait(ctx)` before closing the pool so slower handlers still finish and record their own outcome (counted in `AbandonedAtShutdown()`, not a bug).
- **Misbehaving handlers:** a handler that ignores its context is abandoned by a watchdog after Timeout+Lease or at its run transaction's lease-derived deadline, whichever is first, so the consumer moves on. Its transaction keeps the job's row lock for as long as its session lives — no server idle timeout, on purpose — so the job is not run again while the stray handler may still be executing (if one of its own queries was cut off by its deadline, pgx closed the connection and only the run lease then protects the job — a handler that ignores that error and carries on is out of contract); when it finally returns, its goroutine records the outcome as usual. A handler that never returns holds its job, its pool connection and **every lock its transaction took** (business rows included; it also holds back vacuum), and `pool.Close` waits for that connection — handlers must honour their context; `Consumer.Abandoned()` is the alert. The last-resort bound is operational: an **`idle_in_transaction_session_timeout`** (far above Timeout, e.g. 1h) set on the **login role** of the app pool (`ALTER ROLE <login> SET …` or `ALTER DATABASE … SET`) — not on `orphis_app`, which the pool reaches via `SET ROLE`, so its role settings never apply. The queue deliberately does not override it; once it ends a stray session, that job can be re-run while the stray handler still executes, so handlers' external effects must be idempotent.
- Consecutive claim failures back off (capped at max(30s, Poll)). Adds the A3-4 catalog test.
Acceptance: 1000 jobs / 8 consumers / each exactly-once; duplicate `dedupe_key` inserts one row; consumer crash without completion → retried.

**T4 · Gateway: mock channel + ACK timing** — [M]
Deliverable: `cmd/gateway` HTTP server; `POST /webhooks/mock` resolving the channel account (and so the tenant) **only** through the SECURITY DEFINER function `orphis_resolve_channel_account(channel, external_id)` → `(channel_account_id, tenant_id, secret_ref)`, then verifying HMAC-SHA256 header; dedupe by `dedupe_key`; normalize → `message.in` event → `queue.Enqueue` in one tx; respond 200 in minimal time. Outbound: consumer for `message.out` jobs posting to a mock sink file, per-second rate limiter per channel account.
Acceptance: signed/unsigned tests; duplicate POST → one queued event; ACK histogram exported (`obs`); outbound rate limiter test.

**T5 · Events package** — [S]
Deliverable: `internal/events` types + JSON codec + version guard (reject unknown `schema_version`). Covers all four §7.1 types including `message.out` and the `staff.action` payload `{action, verification_id, staff_ref}`; `dedupe_key` uses the account-scoped format.
Acceptance: round-trip tests; version-reject test; dedupe_key format test. **Checkpoint CP1** after T5: run a 300 req/s webhook smoke → ACK p99 measured.

**T6 · Orchestrator: serialization + debounce** — [M]
Deliverable: per-conversation serialization (advisory lock `pg_try_advisory_xact_lock(hash(conversation_id))` or per-conversation partition worker); debounce timer via Redis ZSET with **injectable clock**; state-machine table (§7.3); persistence of `state_name/state/version` with optimistic version check.
*v1.6 note:* T6 owns creating the customer and conversation on a first inbound message — the hook T15 adds the config pin to.
Acceptance: burst of 5 messages → single batched turn; interleaved messages across 2 conversations never cross; debounce fires on injected clock; illegal transition test.

**T7 · Agent runtime + fake provider** — [M]
Deliverable: provider interface `Complete(ctx, msgs, tools) -> (text, toolcalls)`; `providers/fake` scripted deterministically from scenario directives; `providers/deepseek` (OpenAI-compatible, env-gated); tool-call loop with max-steps; **guardrail hook**: any numeric stock/price claim must appear in a tool result (*v1.6:* the sources are listed below — this turn's tool results, the stored quote and the flat delivery charge; this supersedes v1.5's "the last tool result"), else replace with safe fallback text.
Acceptance: fake-provider conversation unit tests; guardrail blocks fabricated price test; max-steps cutoff test.
*v1.6 additions:* `providers/deepseek` is the **demo provider**, not only the live smoke: OpenAI-compatible chat completions with tools, `DEEPSEEK_MODEL`, a per-call timeout and one retry on timeout/5xx; `LLM_PROVIDER=deepseek` without a key fails at startup. The fake provider stays the default for tests and CI — no test touches the network. The system prompt is built per turn from the conversation's **pinned agent config** (§7.4) and the turn records its `config_version` and `system_prompt_sha256`. The guardrail's sources are this turn's tool results — including orchestrator-invoked ones such as `order_commit`'s receipt — plus the A3-6 price snapshot and the current quote held in `conversations.state` (the quote cleared when `checkout_collect` fails) and the pinned config's flat delivery charge, nothing else from config (§7.4). The **fake provider** has two modes: *scripted* — a test supplies the exact sequence of replies and tool calls, in code or as a file core loads at startup (`FAKE_MODE=scripted`, `FAKE_SCRIPT=`; unit tests, T17's integration test, `make demo-check`) — and *rules* for free text typed into the test inbox without a DeepSeek key: a small deterministic table in `fixtures/fake_rules.yaml` (SKU or product words → `catalog_lookup`; order intent → ask for checkout fields; phone/address present → `checkout_collect`) good enough to walk Flow A by hand. T11's scenario directives (Sprint 2) build on the scripted mode. Every turn writes an **`agent_turns`** row (§6; migration in this task) as part of the turn's outcome transaction (T9). Acceptance adds: prompt-builder golden tests for two configs (persona, language, greeting present; tenant text quoted as data, never as instructions); an `agent_turns` row with the turn's request, prompt hash and tool calls; the deepseek provider tested against an `httptest` server (tool-call parsing, error and timeout mapping).

**T8 · Core tools** — [L]
Deliverable: registry + the five tools (§7.2). `order_commit` = **one micro-transaction**: atomic conditional decrement `UPDATE stock_levels SET qty = qty - $n WHERE variant_id=$v AND qty >= $n` (0-or-1 row) + `stock_movements` insert + `orders`/`order_items` insert + `jobs` enqueue (follow-up) + idempotency unique check. Multi-SKU: sprint supports single-variant orders only (assert).
Acceptance: **`make burst` passes** (§3.1); idempotency replay test; sold_out path test; price-snapshot test. **Checkpoint CP2** after T8.

**T9 · Minimal flows through the machine** — [M]
Deliverable: wire tools into the state machine for Flow A (inquiry → variant → checkout → **`order_committed` (stock committed)** → payment_route → `confirmed` for plain COD, or → `awaiting_verification` for prepay routes — the verification step itself is T10, Sprint 2), Flow B status inquiry (read-only), sold-out → waitlist stub. Flow B: a new message after a terminal state opens a **new conversation** (*v1.6:* except during an `escalated` conversation's `handover.quiet_minutes`, §7.4).
Acceptance: scripted end-to-end tests per flow; transcript JSONL written per conversation.
*v1.6 additions:* core persists every inbound and outbound message in `messages` (the test inbox reads them); a turn's outcome — the state transition, its `agent_turns` row, the outbound `messages` row and the `message.out` enqueue (dedupe `out:<message_id>`) — commits in **one** transaction (CONCEPT §8.1). Tool-committed effects (the A3-6 snapshots, `order_commit`'s own micro-transaction) commit earlier by design; a retried turn replays them idempotently (`order:<conversation_id>`). Within a turn, tools see the turn's working state (results from earlier in the same turn, e.g. the price `catalog_lookup` just returned), not only what is persisted. The price snapshot and the latest `checkout_collect` quote are persisted when the tool returns (A3-6: `order_commit` reads the price from `conversations.state`) — a failed `checkout_collect` clears the stored quote, so a stale total is never a guardrail source. The §7.4 code-enforced config lands here, from the conversation's pinned version: allowed payment methods, qty cap, required fields, the `checkout_collect` quote, `prepay` branch at `payment_route`, flat delivery charge in totals, handover keywords → `escalated` + handover message. `agent_turns.in_message_ids` is filled from here on. The **isolation scenario moves here from T11**: tenant B's customer asking for tenant A's SKU gets not-found, and a direct RLS smoke fails closed. Acceptance adds: a failure injected before the outcome commit leaves no state transition, turn row, outbound message or `message.out` job, and the retried turn completes with exactly one order (tool-committed effects replayed idempotently); COD `prepay:none` → `confirmed`; bKash `prepay:full` → `awaiting_verification` (verification itself is Sprint 2, T10); handover keyword → `escalated`, then no agent reply within `quiet_minutes` and a new conversation after it (injected clock); isolation scenario.

**T15 · Agent config v1 + console skeleton** — [M]
Deliverable: migration `tenant_config_versions` (§6); `internal/agentcfg` — the §7.4 types, defaults, strict validation with field-level errors, `Load` / `Save(expectedVersion)` under `WithTenant` (save = history row + `tenant_settings` update in one tx; stale version → conflict); the seed rewritten to v1 configs (the two tenants get visibly different personas/languages), writing each tenant's `tenant_config_versions` row for its seeded version too (idempotent), **and** a data migration (FORCE lifted around it, §6) that converts any existing pre-v1 `tenant_settings.config` to v1 (`agent.disclosure` ← the platform's default disclosure copy; `persona_tone` → `agent.tone`; `language` → `agent.language` where it is already a v1 value, otherwise `auto` — the seed's `bn-en` becomes `auto`; method list → `payment_methods` with `cod` = `prepay:none` and others `full`, `inside_dhaka` → `flat`, `required_fields` kept) and writes the matching `tenant_config_versions` row for every existing version, so no row is left that strict decoding rejects and every active version has history; the console HTTP server in **`cmd/core`** (CONCEPT §10 — no third binary) on `CONSOLE_ADDR` (default `127.0.0.1:8082`; loopback means a loopback IP literal or `localhost` — an empty host such as `:8082`, `0.0.0.0` or `::` is remote; a remote address is refused unless the operator sets `CONSOLE_ALLOW_REMOTE=1`, which logs a warning — core serves no TLS itself, so remote use belongs behind a TLS-terminating proxy, with `CONSOLE_COOKIE_SECURE=1` to mark the session cookie `Secure`), `Authorization: Bearer ADMIN_TOKEN` (constant-time compare; core refuses to start the console if the token is empty, shorter than 32 characters or the `.env.example` placeholder) on all `/api/*` — in T15 the API takes only the header; T17 lets the same endpoints accept the session cookie too, and **any state-changing request authenticated by the cookie must pass the CSRF checks** (header-authenticated requests need none) — `GET /api/tenants`, `GET`/`PUT /api/tenants/{tenant}/config`, `GET /api/tenants/{tenant}/config/versions`, `/healthz`. Every tenant request runs under `WithTenant` for the path tenant. Listing tenants is cross-tenant, so it goes through a new definer function **`orphis_list_tenant_ids()`** returning ids only (names read afterwards under `WithTenant`) — A3-4 hygiene as in `0003`/`0004`; `orphis_system` gains column-level `SELECT (id)` on `tenants`, extending §6's privilege list; `TestSecurityDefinerFunctions` lists it.
Acceptance: config round-trip; pre-v1 rows converted by the migration and loadable; on a fresh DB, migrate + seed leaves every tenant's active version present in `tenant_config_versions`; a new conversation records its pin; an empty `agent.disclosure` rejected (a deliberate tightening of CONCEPT §4.4's "named persona and/or disclosure", on CONCEPT §12's no deceptive personas — new configs start from the platform's default disclosure copy); UPDATE/DELETE on `tenant_config_versions` refused for the app role; unknown field / over-long text / bad enum rejected with the field named; stale version → 409 and nothing written; one history row per save; missing or wrong token → 401; a path tenant never reads or writes another tenant's config (RLS test); catalog test covers the new function.

**T16 · Inventory admin API + CSV import** — [M]
Deliverable: console endpoints under `/api/tenants/{tenant}/`: list/create/update **products**; create/update **variants** (sku, attrs, price, sale_price, sale_window) — a new variant gets its `stock_levels` row at qty 0; **stock adjustments** `{delta, kind}` (`kind` ∈ `receive` / `adjust` / `return`, the manual CONCEPT §4.2 movement kinds, stored as `stock_movements.reason`); **CSV import** with a forced schema (`product_title, description, sku, attrs, price, sale_price, opening_stock, receive, specs`). No deletes in Sprint 1 (qty 0 = out of stock). The card fixes the **guarantees**; the mechanism is this task's to design and its PR's audit to check:
- **Stock is never set, only moved** (CONCEPT §4.2): every change is a conditional update plus a `stock_movements` row in one short transaction; a change that would go below 0 is refused and writes nothing. The import's `opening_stock` applies only to a variant the import creates; `receive` adds a delta. A sale committed after the file was exported is never undone.
- **Exactly once:** a manual adjustment carries a client idempotency key and the import is identified by its file content, so a retried request, a double click or a re-run of the same file (also after an interruption part-way) applies each stock change once. Re-uploading a file whose import was interrupted resumes it (only the missing steps apply); re-uploading one already fully applied is refused with "already applied on <date>" unless the merchant confirms it as a new receipt, which gives that upload its own identity. Lookups behind that check are indexed (a migration here if needed).
- **No long locks during a sale** (CONCEPT §8.2): no transaction holds stock row locks across more than one SKU's step.
- **Validation first, all-or-nothing:** a file with any bad row writes nothing and reports row, column and message; all of the file's catalog writes go in **one** transaction that takes no stock locks (stock moves follow in per-SKU steps) and re-checks its rows, so a conflict that appears between validation and apply (e.g. a sku created meanwhile) aborts that transaction — nothing written, the row named — rather than leaving a partial import. A row for an existing sku never moves the variant to another product (a title that doesn't match its product is a row error) and blank cells leave fields unchanged (the CSV never clears a value in Sprint 1); a title matching several products is a row error.
Acceptance: CRUD tests; negative adjust → 409 with stock unchanged; the same adjustment sent twice (same key) moves stock once; an import racing committed orders adds exactly its deltas; a fully applied file re-uploaded is refused, and applied again only when confirmed as a new receipt; re-running a file, also after a simulated interruption, changes nothing more; a bad row → nothing written, row and column named; tenant B's path gets 404 for tenant A's ids.

**T17 · Test inbox (console UI)** — [L]
Deliverable: pages rendered by the core service (`html/template` + `embed`) with **Tabler CSS and HTMX vendored** at pinned versions (both MIT — listed as dependencies in the PR note), no build step (CONCEPT §10; in dev core serves the static files itself, nginx/CDN is the production front). Login: the page takes `ADMIN_TOKEN` and issues a **random server-side session id** (never the token) in an `HttpOnly; SameSite=Strict` cookie that expires after 12 h (`Secure` when `CONSOLE_COOKIE_SECURE=1`); pages and HTMX call the T15/T16 API endpoints with that cookie, and every state-changing request authenticated by it needs the `HX-Request` header and a same-origin `Origin` (CSRF). Tenant picker. **Inbox:** conversation list (customer, state, last message, time); "new test customer" (`psid` `test-<random>`); chat pane from `messages`, kept live over **SSE** (the server re-reads the conversation each second in Sprint 1); the composer posts to the console, which builds the mock webhook for the tenant's mock channel account, **signs it with that account's secret (`secret_ref`, so core needs `HMAC_MOCK_SECRET`) and POSTs it to `GATEWAY_URL/webhooks/mock`** — the real path, never a shortcut into the queue or the DB. **Debug pane** per turn from `agent_turns`: config version and system prompt, state before → after, tool calls (args, result, ms), guardrail trips, model, latency, tokens; plus the conversation's order and totals if one exists.
Acceptance: every page and API needs the token or a live session (redirect / 401); an expired session is refused; POST without the CSRF header or with a foreign `Origin` rejected; an integration test (gateway + core + console in-process, fake provider) sends from the inbox and sees the signed webhook accepted and the reply listed; the debug endpoint returns the turn's tool calls; tenant B's conversation ids 404 under tenant A; customer text is HTML-escaped (a `<script>` message renders inert).

**T18 · Console pages: inventory + agent config** — [M]
Deliverable: pages on the T15/T16 APIs: product/variant/stock table with edit and stock adjust (movement kind required), CSV upload with the per-row error report, the **agent-config form** (every §7.4 field; repeatable payment-method and FAQ rows) showing validation errors per field, and the version history list. A saved config applies to **new** conversations; running ones keep their pinned version (§7.4) — the page says so.
Acceptance: form round-trip (render → submit → stored config equals input); stale-version save shows the conflict without losing the edits; CSV error report rendered; after a config edit a new conversation's recorded prompt (`agent_turns.request` / `system_prompt_sha256`) carries the new values and a running conversation's does not.

**T14 · README + demo script** — [S]
Deliverable: README (run book) + **`make demo`** = migrate + seed + start gateway and core — core serves the console — and print the console URL and the token to log in with. Provider: an explicit `LLM_PROVIDER` always wins; when it is unset, `deepseek` if `DEEPSEEK_API_KEY` is set, else `fake` (T14 changes `.env.example` to leave `LLM_PROVIDER` empty; a `.env` copied earlier still says `fake` — the README says to clear it). Token: if `ADMIN_TOKEN` is unset or the placeholder, `make demo` generates a random one for the run and prints it (T15 refuses the placeholder, so a fresh `cp .env.example .env && make demo` still works); `make demo-check` sets its own token and **forces** `LLM_PROVIDER=fake` with `FAKE_MODE=scripted` and `FAKE_SCRIPT=fixtures/demo_script.yaml` (core loads the script at startup), so it never calls the network whatever `.env` holds; **`make demo-check`** = the scripted §3.2 walk-through with the fake provider (CI runs it). This is the **management/agent demo artifact**. *(v1.6: was burst + simulate; the simulator report is Sprint 2.)*
Acceptance: `make demo-check` green in CI; the manual DeepSeek walk-through recorded in the PR note (screenshots or transcript). **Checkpoint CP3.**

## 8b. Sprint 2 (planned — cards re-reviewed when Sprint 2 is dispatched)

Carried over from v1.5 unchanged (ids kept); nothing in Sprint 1 depends on them. Sprint 2 order (draft): **T19** → T10 → T11 → T12 → T13. T11's isolation scenario already ran in T9; T11 keeps it in its report.

**T19 · Messenger channel (dev-mode Meta app)** — [L]
Deliverable: a `messenger` adapter in the gateway: webhook verification (`GET` `hub.challenge` with a verify token), `X-Hub-Signature-256` with the Meta **app** secret (one per app, so a gateway-wide env key `MESSENGER_APP_SECRET`, not per account), normalisation to `message.in` (dedupe `messenger:<channel_account_id>:msg:<mid>`), outbound through the Send API with the account's **Page token** via its `secret_ref` (the one per-account secret, so the frozen `channel_accounts` shape is unchanged), the channel's messaging window respected (CONCEPT §12; outside it → the `pending_news` path) — the window is **24 h from the customer's last action**; the 7-day window is the human-agent tag, which an automated agent may not use (CONCEPT §12 corrected in v0.8, AUDIT §15). So any confirmation that lands after 24 h takes the `pending_news` path (and the SMS fallback, CONCEPT §4.8) on Messenger too. Re-verify the template/opt-in paths and the retired message tags against current Meta terms when T19 starts. Development mode only (page admins/testers; no App Review). The test inbox keeps working on the mock channel.
Acceptance: recorded-fixture tests for verification, signature, normalisation and send; a manual run against a dev-mode Page recorded in the PR note.

**T10 · Payment verification stub + pending_news** — [M]
Deliverable: `payment_verifications` created **against the existing order** (A3-1 Option A — the order already exists at `order_committed`) on the prepay/COD-deposit route; add partial `unique(tenant_id, txn_id) WHERE txn_id IS NOT NULL` (CONCEPT §8.3 txn-ID uniqueness); `staff.action` event confirms/rejects (simulator injects); on confirm → `payment_state = payment_confirmed` → resume conversation → `confirmed`; on reject or expiry → **release the committed stock to the waitlist** (expiry = a queue job enqueued when the conversation enters `awaiting_verification` — plain-COD orders never expire — with `run_at` = now + the tenant's payment TTL, sprint default 30 min); if the customer's window is closed (mock flag) → arm `pending_news`, deliver on next inbound message.
Acceptance: confirm resumes conversation; replay/reject paths; stock released on reject; duplicate `txn_id` rejected; `pending_news` delivery-on-next-message test.

**T11 · Simulator** — [L]
Deliverable: `cmd/sim` + `internal/sim`: scenario YAML (steps: customer messages w/ delays, staff actions, expectations) + personas (`fixtures/personas.yaml`: fast buyer, haggler, confused, spammer, bulk-asker) + Bangla/Banglish fixtures + seeded RNG; driver runs N concurrent customers **against the gateway HTTP endpoint** (full path, signed requests); writes transcripts + `artifacts/report.json` (latencies: ack/first-reply; counts per terminal state; oversell violation counter that must stay 0).
Acceptance: `make simulate` with 300 customers completes; report generated; **isolation scenario** included (tenant B cannot see tenant A data — fails closed). **Checkpoint CP4** (Sprint 2; v1.5 called it CP3).

**T12 · Crash-resume (stretch)** — [M]
Deliverable: kill core (subprocess/context) mid-conversation; restart; conversation resumes from persisted state and completes.
Acceptance: scripted kill **in state** `checkout_collect` → resume → confirmed. (Cut first if time pressure per §10.)

**T13 · Live smoke (optional, env-gated)** — [S]
Deliverable: `make smoke-live` runs 20–30 simulator conversations against `providers/deepseek` with a tiny real catalog (mix: ~25 text + **~5 image-SKU cases** from `fixtures/product_posts/*.png` — vision is on the flagship path); writes a quality snapshot (tool-call correctness count, guardrail trips, latency). **A3-11 routing:** image cases go provider-vision → extracted SKU → `catalog_lookup{query_type:"sku"}`. That is **no contract change** and no exception to the §2 non-goal, which covers the *tool contract* (text/SKU in), not the provider's vision step. Create `fixtures/product_posts/` for these.
Acceptance: runs to completion; snapshot saved. (This is the only **model validation** artifact of the sprint — see AUDIT §11. *v1.6:* now Sprint 2's; Sprint 1 has only T14's one manual DeepSeek walk-through.)

## 9. Checkpoints & cut list

| Checkpoint | After | Gate |
|---|---|---|
| CP1 | T5 | ACK p99 < 500ms at 300/s smoke |
| CP2 | T8 | burst test passes exactly-20 |
| CP3 | T14 | `make demo-check` green + manual DeepSeek walk-through (§3.2) |
| CP4 *(Sprint 2)* | T11 | full simulation + report vs §3 (v1.5's CP3) |

**Pre-agreed cut order if time blows out** (human decides, at checkpoints): T18 inventory page (keep the T16 API) → T16 CSV import. Never cut: T9 Flow B (the inbox and the handover rule depend on it), T8 burst test, T9 isolation scenario, T3 queue correctness tests, T17 test inbox, §7.4 code-enforced config.

## 10. Review protocol (human)

- Human reviews **in full**: migrations, `order_commit` SQL, queue locking, RLS policies, state-machine table, event schema (the invariants).
- Human samples elsewhere; **behavioral acceptance (§3) outranks line review** — tests + simulator are the contract (Sprint 1: tests + `make demo-check`; the simulator joins in Sprint 2).
- Every task PR note: what changed, tests added, what to look at, questions.

## 11. Env

`.env.example`: `DATABASE_URL`, `REDIS_URL`, `GATEWAY_PORT=8081`, `OUTBOUND_RATE_PER_SEC=10` (mock channel sends per account per second, T4), `MOCK_SINK_PATH=artifacts/mock_sink.jsonl` (T4), `CORE_METRICS_PORT=9090`, `HMAC_MOCK_SECRET`, `LLM_PROVIDER=` (`fake`|`deepseek`; empty → T14 precedence), `DEEPSEEK_API_KEY=`, `DEEPSEEK_BASE_URL=`, `SIM_CONCURRENCY=300`, `SIM_SEED=42`, `ADMIN_TOKEN` (the single static admin token for the console, the admin API and simulator endpoints, §2).

*v1.6 (T7, T15–T18):* `CONSOLE_ADDR=127.0.0.1:8082` (core; loopback unless `CONSOLE_ALLOW_REMOTE=1`), `CONSOLE_COOKIE_SECURE=` (set to 1 behind a TLS proxy), `GATEWAY_URL=http://localhost:8081`, `DEEPSEEK_MODEL=`, `MESSENGER_APP_SECRET=` (Sprint 2, T19); `LLM_PROVIDER` empty by default — an explicit value wins; unset, core uses `deepseek` when `DEEPSEEK_API_KEY` is set, else `fake` (T14); `FAKE_MODE=rules|scripted` (default `rules`) and `FAKE_SCRIPT=` select the fake provider's mode (T7); `ADMIN_TOKEN` guards the console and admin API (§2, T15) — it is no longer only for simulator endpoints; core also needs `HMAC_MOCK_SECRET` (T17 signs test-inbox webhooks).
