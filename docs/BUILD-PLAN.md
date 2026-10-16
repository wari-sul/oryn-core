# BUILD-PLAN — Sprint 1: Vertical Spine + Simulator

> v1.5 · Oct 2026 · Companion to `CONCEPT.md` (v0.6), `AUDIT.md` (§10 addendum, §11 plan audit, §12 repo-state audit, §13–§14 T2 audits).
> Changelog: **v1.5** — T3 (PR #3): claim function returns ids and claim metadata only (never payload); global default-privileges revoke in `0003`; `jobs.lease_until`; dedupe per tenant (`unique(tenant_id, dedupe_key)` replaces `unique(dedupe_key)`); `(kind, status, run_at, id)` + partial `(kind, lease_until, id) WHERE status='running'` replace `(status, run_at)`; claim leases capped at 1 day server-side; claims fenced by `claim_token` + handler row lock + handler timeout; data-migration rule under FORCE RLS. **v1.4** — pre-T3 refinements (PR #2): `orphis_system` provisioning + definer `search_path` (§6); T3/T4 cards name their definer functions; §7.1 `message.out` payload + per-type dedupe keys; §7.2 idempotency key `order:<conversation_id>` + LLM-visible tool set; §7.3 `payment_route` branches; T10 resized [M]. **v1.3** — `c238d6c` (A3-1 Option A: §7.3 order, T9/T10; step-7 items A3-4/A3-6/A3-8/A3-9/A3-11 in §6/§7.1/§7.2/T5/T12/T13) was applied by another agent without a ruling, then **ratified by the human on 2026-10-15 after review** ("go with your recommendation"); `orhis_` role-name typos in §6 fixed; §6 definer-ownership sentence aligned with the A3-4 spec. **v1.2** — retro-bump for the unversioned access-model edits in `0d0c510` and `d520257`, plus R1 (AUDIT §13/§14): §4.6 rule wording, §5 tool count + Makefile targets, §6 constraints back-documented and access model updated, T2 acceptance "0 rows", §7.2 tool-name mapping, §11 `ADMIN_TOKEN`.
> **This document is written to be executed by AI coding agents under 1 human reviewer.** Task cards are independent units of work with explicit acceptance tests. Frozen interfaces may not be changed without human approval.
> Target: **1–2 focused human-days** (agents generate; human reviews invariants + runs acceptance). Realistic elapsed: 2–3 days (see AUDIT §11).

---

## 1. Mission

Build the **vertical spine** of Orphis, driven end-to-end by a **simulator**: a flash-sale scenario with hundreds of synthetic customers flowing through the real code path (HTTP webhook → gateway → queue → orchestrator → agent → tools → Postgres) with a **mock channel** and a **fake LLM provider** by default.

**What success looks like on day 2:** `make burst && make simulate` produce a JSON report showing the §8.7 pass lines met on the skeleton, with full conversation transcripts on disk. No UI. No real Meta. No real money. Just the spine, proven.

## 2. Non-goals (explicit — agents must NOT build these)

- UI/dashboards of any kind (no Tabler, no HTML) — v1 later
- Real channel integrations (Meta/WhatsApp/Telegram) — mock channel only; App Review happens in parallel off-code
- Auth/login/sessions — a single static admin token for simulator endpoints is enough
- Credits/billing/metering dashboards — schema hooks only (`usage_events` table may be omitted entirely in sprint)
- ASR, voice notes (text-only sprint), vision/image SKU lookup (text SKU only)
- Negotiation/bargaining flow (tool-level price floor placeholder only)
- Returns flow, notifications bots (Telegram/email), receipts as PDF (structured JSON receipt only)
- k8s, multi-region, HA, backups (separate ops track)

## 3. Definition of Done (sprint acceptance)

All commands run from repo root, `make test` green:

1. **Burst stock test**: `make burst` → 100 parallel checkout commits vs stock 20 → **exactly 20 successes, 80 clean `sold_out` rejections, 0 errors, commit p99 < 1s**.
2. **Full simulation**: `make simulate` → 300 concurrent synthetic customers, flash-sale scenario → 100% of conversations reach a terminal state (`confirmed` / `closed_soldout` / `escalated` / `closed_timeout` — the frozen set in §7.3), **oversell = 0**, transcripts in `artifacts/transcripts/`, metrics in `artifacts/report.json`.
3. **Webhook ACK**: under simulation load, webhook ACK p99 **< 500 ms** (measured at gateway HTTP layer).
4. **Dedupe**: replayed webhook (same message id) → single processing, single reply (test asserts).
5. **Idempotent commit**: replaying `order_commit` with the same idempotency key → exactly one order.
6. **Crash-resume** (stretch): kill core mid-conversation, restart → conversation resumes from DB and completes.
7. **Isolation**: cross-tenant test — tenant B's customer query can never see tenant A's products/stock/orders (RLS smoke test must fail closed).
8. `README.md`: how to `make up`, migrate, simulate, burst, and run live-smoke; `.env.example` complete.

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
│  ├─ core/main.go           # workers + agent runtime + orchestrator
│  └─ sim/main.go            # simulator driver (MAKE targets call this)
├─ internal/
│  ├─ events/                # versioned event schema + codec (FROZEN)
│  ├─ queue/                 # jobs table: enqueue-in-tx, SKIP LOCKED consumers
│  ├─ store/                 # sqlc output + repos + RLS session helper
│  ├─ orchestrator/          # state machine, per-conversation serialization, debounce
│  ├─ agent/                 # runtime loop, guardrails
│  │  └─ providers/          # fake/ (default), deepseek/ (flag: live smoke)
│  ├─ tools/                 # tool registry + 5 sprint tools (§7.2)
│  ├─ gateway/               # channel adapters: mock/ first; hmac, dedupe, throttle
│  ├─ sim/                   # scenarios, personas, driver, metrics, transcripts
│  └─ obs/                   # slog setup (tenant_id, conversation_id fields), metrics registry
├─ migrations/               # 0001_init.sql (+ RLS), 0002_queue.sql ...
├─ fixtures/                 # scenarios/*.yaml, personas.yaml, catalog_seed.json, bangla_strings.yaml
├─ artifacts/                # gitignored: transcripts/, report.json
├─ docs/                     # this doc set (CONCEPT, AUDIT, BUILD-PLAN, COMPETITORS, FRONTEND)
├─ docker-compose.yml        # postgres:16, redis:7
├─ Makefile                  # up/down/migrate/seed/sqlc/test/run-*/simulate/burst/smoke-live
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

**Access model (decided, T2):**
- The compose DSN user is a superuser → it bypasses RLS entirely. Therefore: migration 0001 creates a **`NOLOGIN NOBYPASSRLS` role `orphis_app`** with table/sequence grants plus `ALTER DEFAULT PRIVILEGES` (so future tables/sequences are covered); the app pool does **`SET ROLE orphis_app` on connect**. `make migrate` / `make seed` (admin ops) connect as the owner without the role switch — seeding tenant bootstrap rows needs owner rights.
- `orphis_app` creation is race-safe (concurrent first migrations on a fresh cluster) and its attributes are enforced on a pre-existing role (`NOLOGIN NOSUPERUSER NOBYPASSRLS`, altered only when wrong). In the production model a DBA pre-creates `orphis_app`; the non-superuser owner needs no CREATEROLE.
- `store.WithTenant` sets `app.tenant_id` **and** re-asserts `role = orphis_app` transaction-locally (one round trip) — a second layer on top of the connect-time `SET ROLE`. sqlc queries also carry an explicit `tenant_id` predicate (defence in depth on connections that bypass RLS). Ops: never front the app pool with a pooler whose reset query is `DISCARD ALL` (it resets the session role; only the per-transaction re-assertion would remain).
- RLS policies use the **nullif form**: `tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid` — unset setting yields 0 rows (the literal cast form errors instead).
- Parent tables expose `unique(tenant_id, id)`; children use composite FKs — cross-tenant links are impossible even for the owner.
- **Cross-tenant system access** (queue claim, channel-account resolution; T3/T4) only via narrow **SECURITY DEFINER** functions (ownership, grants and `search_path` per the A3-4 spec below); after they return a `tenant_id`, all work runs under `WithTenant`. No **tenant** table is RLS-exempt; infrastructure metadata (`goose_db_version`) is owner-only — a documented carve-out, not tenant data. 0001 **explicitly revokes** it (and its sequence) from `orphis_app`: goose creates that table before 0001's `ALTER DEFAULT PRIVILEGES`, so today it gets no grants only by ordering; the revoke makes the carve-out independent of that.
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
| `checkout_collect` | `{name, phone, address, qty, payment_method}` | `{ok, errors[]}` | validates BD phone `01[3-9]\d{8}`; qty 1–N cap |
| `order_commit` | `{conversation_id, variant_id, qty, contact, payment_method}` | `{order_id, order_no, fulfillment_state, receipt_json}` | **orchestrator-invoked, never LLM-invoked** (A3-6): price is read from `conversations.state` (written when the catalog/quote tool returned), never from the request; `idempotency_key` is derived server-side as `order:<conversation_id>` — one order per conversation in the sprint (Flow B opens a new conversation after a terminal state), so a retry after a crash or a version bump maps to the same key; atomic decrement (§8.2 CONCEPT) |
| `escalate` | `{reason, summary}` | `{ok}` | stub: sets conversation state |

**LLM-visible tool set:** `catalog_lookup`, `stock_check`, `checkout_collect`, `escalate`. `order_commit` is never offered to the model (T7 must not register it with the provider).

Naming: tool names are snake_case because function-calling APIs do not allow `.` in names. Mapping from CONCEPT §9: `catalog.lookup` → `catalog_lookup` · `stock.check` → `stock_check` · `checkout.collect` → `checkout_collect` · `order.create` → `order_commit` · `human.escalate` → `escalate`. The other CONCEPT §9 tools are not in the sprint.

### 7.3 Conversation state machine — `internal/orchestrator` (FROZEN names)

`new → greeting → product_lookup → variant_select → availability → checkout_collect → order_committed → payment_route → awaiting_verification → confirmed`
Branches: `sold_out → waitlist_offer → closed_soldout` · `escalated` (any state) · `closed_timeout` (TTL).
Terminal set (for simulator reporting, §3.2): `{confirmed, closed_soldout, escalated, closed_timeout}`.
`payment_route` branches on the tenant config for the chosen method: **no prepayment required** (plain COD) → `confirmed`; **prepayment required** (prepay, or COD with a prepaid delivery charge) → `awaiting_verification`.

> **A3-1 ruling (Option A, applied):** the order is created and **stock committed at `order_committed`** — i.e. at checkout completion, before payment verification. This follows CONCEPT locked decision #11 and §8.2 (burst FCFS: "first commit wins"), matches the shipped DDL (`payment_verifications.order_id NOT NULL`), and is the only ordering under which FCFS is meaningful. Verification then runs *against* the existing order; an expiry/rejection path releases stock to the waitlist (T3+ expiry job). Names unchanged from the original freeze — only the order moved.

Transitions are **explicit code** (table-driven), triggered by (a) tool results, (b) classified customer intents (greeting/affirm/deny/variant_answer/checkout_field/order_status…), (c) staff actions, (d) timers. The LLM proposes phrasing and tool calls; it never moves states.

### 7.4 Config hooks (used, not designed, in sprint)

`tenant_settings.config`: persona tone, language, payment methods, delivery charge, required fields. Sprint ships **one seeded default config per tenant**.

## 8. Task cards (dispatch in order)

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
Acceptance: burst of 5 messages → single batched turn; interleaved messages across 2 conversations never cross; debounce fires on injected clock; illegal transition test.

**T7 · Agent runtime + fake provider** — [M]
Deliverable: provider interface `Complete(ctx, msgs, tools) -> (text, toolcalls)`; `providers/fake` scripted deterministically from scenario directives; `providers/deepseek` (OpenAI-compatible, env-gated); tool-call loop with max-steps; **guardrail hook**: any numeric stock/price claim must appear in the last tool result, else replace with safe fallback text.
Acceptance: fake-provider conversation unit tests; guardrail blocks fabricated price test; max-steps cutoff test.

**T8 · Core tools** — [L]
Deliverable: registry + the five tools (§7.2). `order_commit` = **one micro-transaction**: atomic conditional decrement `UPDATE stock_levels SET qty = qty - $n WHERE variant_id=$v AND qty >= $n` (0-or-1 row) + `stock_movements` insert + `orders`/`order_items` insert + `jobs` enqueue (follow-up) + idempotency unique check. Multi-SKU: sprint supports single-variant orders only (assert).
Acceptance: **`make burst` passes** (§3.1); idempotency replay test; sold_out path test; price-snapshot test. **Checkpoint CP2** after T8.

**T9 · Minimal flows through the machine** — [M]
Deliverable: wire tools into the state machine for Flow A (inquiry → variant → checkout → **`order_committed` (stock committed)** → payment_route → verification → `confirmed`), Flow B status inquiry (read-only), sold-out → waitlist stub. Flow B: a new message after a terminal state opens a **new conversation**.
Acceptance: scripted end-to-end tests per flow; transcript JSONL written per conversation.

**T10 · Payment verification stub + pending_news** — [M]
Deliverable: `payment_verifications` created **against the existing order** (A3-1 Option A — the order already exists at `order_committed`) on the prepay/COD-deposit route; add partial `unique(tenant_id, txn_id) WHERE txn_id IS NOT NULL` (CONCEPT §8.3 txn-ID uniqueness); `staff.action` event confirms/rejects (simulator injects); on confirm → `payment_state = payment_confirmed` → resume conversation → `confirmed`; on reject or expiry → **release the committed stock to the waitlist** (expiry = a queue job enqueued when the conversation enters `awaiting_verification` — plain-COD orders never expire — with `run_at` = now + the tenant's payment TTL, sprint default 30 min); if the customer's window is closed (mock flag) → arm `pending_news`, deliver on next inbound message.
Acceptance: confirm resumes conversation; replay/reject paths; stock released on reject; duplicate `txn_id` rejected; `pending_news` delivery-on-next-message test.

**T11 · Simulator** — [L]
Deliverable: `cmd/sim` + `internal/sim`: scenario YAML (steps: customer messages w/ delays, staff actions, expectations) + personas (`fixtures/personas.yaml`: fast buyer, haggler, confused, spammer, bulk-asker) + Bangla/Banglish fixtures + seeded RNG; driver runs N concurrent customers **against the gateway HTTP endpoint** (full path, signed requests); writes transcripts + `artifacts/report.json` (latencies: ack/first-reply; counts per terminal state; oversell violation counter that must stay 0).
Acceptance: `make simulate` with 300 customers completes; report generated; **isolation scenario** included (tenant B cannot see tenant A data — fails closed). **Checkpoint CP3**.

**T12 · Crash-resume (stretch)** — [M]
Deliverable: kill core (subprocess/context) mid-conversation; restart; conversation resumes from persisted state and completes.
Acceptance: scripted kill **in state** `checkout_collect` → resume → confirmed. (Cut first if time pressure per §10.)

**T13 · Live smoke (optional, env-gated)** — [S]
Deliverable: `make smoke-live` runs 20–30 simulator conversations against `providers/deepseek` with a tiny real catalog (mix: ~25 text + **~5 image-SKU cases** from `fixtures/product_posts/*.png` — vision is on the flagship path); writes a quality snapshot (tool-call correctness count, guardrail trips, latency). **A3-11 routing:** image cases go provider-vision → extracted SKU → `catalog_lookup{query_type:"sku"}`. That is **no contract change** and no exception to the §2 non-goal, which covers the *tool contract* (text/SKU in), not the provider's vision step. Create `fixtures/product_posts/` for these.
Acceptance: runs to completion; snapshot saved. (This is the only **model validation** artifact of the sprint — see AUDIT §11.)

**T14 · README + demo script** — [S]
Deliverable: README (run book) + `make demo` = burst + simulate + print report headline. This is the **management/agent demo artifact**.

## 9. Checkpoints & cut list

| Checkpoint | After | Gate |
|---|---|---|
| CP1 | T5 | ACK p99 < 500ms at 300/s smoke |
| CP2 | T8 | burst test passes exactly-20 |
| CP3 | T11 | full simulation + report vs §3 |

**Pre-agreed cut order if time blows out** (human decides, at checkpoints): T13 → T12 → T10 pending_news delivery (keep arming only) → T9 Flow B. Never cut: T8 burst test, T11 isolation scenario, T3 queue correctness tests.

## 10. Review protocol (human)

- Human reviews **in full**: migrations, `order_commit` SQL, queue locking, RLS policies, state-machine table, event schema (the invariants).
- Human samples elsewhere; **behavioral acceptance (§3) outranks line review** — tests + simulator are the contract.
- Every task PR note: what changed, tests added, what to look at, questions.

## 11. Env

`.env.example`: `DATABASE_URL`, `REDIS_URL`, `GATEWAY_PORT=8081`, `OUTBOUND_RATE_PER_SEC=10` (mock channel sends per account per second, T4), `MOCK_SINK_PATH=artifacts/mock_sink.jsonl` (T4), `CORE_METRICS_PORT=9090`, `HMAC_MOCK_SECRET`, `LLM_PROVIDER=fake|deepseek`, `DEEPSEEK_API_KEY=`, `DEEPSEEK_BASE_URL=`, `SIM_CONCURRENCY=300`, `SIM_SEED=42`, `ADMIN_TOKEN` (the single static admin token for simulator endpoints, §2).
