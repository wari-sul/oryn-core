# Orphis

> **Rebrand in progress:** Orphis is becoming **ORYN**, and the repository has been renamed to **`oryn-core`** (from `orphis-agent-v2-backend`; old URLs redirect). The full rebrand of the code, console, documentation and module path is planned for later — until then, `Orphis` / `orphis` names remain in the codebase and configuration.

Multi-tenant AI sales & support agent platform for social-commerce merchants — Bangladesh pilot, Facebook Messenger first.

**What Orphis is:** the merchant's catalog, stock and per-tenant agent configuration (persona, language, payment and delivery rules) live in Postgres; customers message on a chat channel; a gateway signs and enqueues every message; the core (agent runtime + orchestrator + tools) answers from tool results — prices, stock and orders come from the database, never from the model — and commits COD orders through an exactly-once stock transaction. The master spec is [`docs/CONCEPT.md`](docs/CONCEPT.md) (it wins on conflicts); the work plan is [`docs/BUILD-PLAN.md`](docs/BUILD-PLAN.md).

**Status: Sprint 1 vertical spine + test inbox landed** (T1–T9, T14–T18, all merged). Sprint 1 ends in a test inbox a person can use to talk to the agent, with wired inventory and per-tenant agent config, replies from DeepSeek in the demo and from the fake provider in tests. Live progress is the GitHub project “Orphis v2 · Sprint 1”.

## Start here

- **`AGENTS.md`** — instructions for AI agents working in this repo (rules, dispatch protocol, evidence bar)
- **`docs/CONCEPT.md`** — master concept + decision ledger (wins on conflicts)
- **`docs/BUILD-PLAN.md`** — task cards, frozen interfaces, acceptance tests
- **`docs/AUDIT.md`** — project audit + resolution addendum + build-plan audit
- **`docs/FRONTEND.md`** — frontend capability map (Tabler; the test console uses part of it)
- **`docs/COMPETITORS.md`** — competitive landscape & watchlist

## Prerequisites

- **Go** (version pinned in `go.mod`: 1.27.2)
- **Docker** with the compose plugin (`make up` starts postgres:16 + redis:7)
- `make`, `openssl` (or `/dev/urandom`) for the demo token generation
- The `DATABASE_URL` user must be able to **create databases and roles** (`CREATEDB` + `CREATEROLE`; the compose superuser is): integration tests create a throwaway database per test, and also provision a non-superuser owner role to prove the production access model.

**Database access model:** app code and tests run as the `orphis_app` role (RLS enforced, set on every pool connection); `make migrate` and `make seed` are admin ops that use the DSN owner directly. Every tenant query goes through `store.WithTenant`.

## Quickstart

```sh
cp .env.example .env   # optional: without it the Makefile falls back to the same DSN
make up                # start postgres:16 + redis:7, wait until healthy
make migrate           # apply migrations (idempotent)
make seed              # load fixtures/catalog_seed.json: 2 tenants + catalog (idempotent)
make test              # go vet + go test -count=1 — needs Postgres up; must be green before any commit
make down              # stop the services (data persists in the pgdata volume)
```

`make sqlc` regenerates `internal/store/db` (committed) from `migrations/` + `internal/store/queries/` using the pinned sqlc Docker image. `make help` lists every target.

## Demo: talk to the agent in the test inbox

```sh
make demo
```

`make demo` migrates, seeds, and starts the **gateway** and the **core** (the core serves the test console), then prints the console URL and the token to log in with:

```
console: http://127.0.0.1:8082
token:   <64 hex chars>   (paste into the console login)
provider: fake
```

- **Provider:** an explicit `LLM_PROVIDER` always wins. When it is empty, the core uses `deepseek` if `DEEPSEEK_API_KEY` is set, else `fake`. A `.env` copied from an older `.env.example` may still say `LLM_PROVIDER=fake` — clear the line to restore the precedence. Without a key the inbox talks with the fake provider's rules mode, good enough to walk Flow A by hand; with `DEEPSEEK_API_KEY` set (and `LLM_PROVIDER` empty) the replies follow the configured persona and language.
- **Token:** if `ADMIN_TOKEN` is unset or the `.env.example` placeholder, `make demo` generates a random 32-byte token for the run and prints it — a fresh `cp .env.example .env && make demo` works. The console still refuses a short or placeholder token set explicitly.
- Ports come from the environment (`GATEWAY_PORT`, `CORE_METRICS_PORT`, `CONSOLE_ADDR`); logs go to `artifacts/demo-gateway.log` and `artifacts/demo-core.log`; Ctrl-C stops both binaries.

**Test-inbox walk-through** (the §3.2 demo flow):

1. Open the printed console URL and paste the printed token at `/login` — you land on the tenant picker.
2. Pick **Dhaka Threads**, then create a **new test customer** — you land in an empty conversation.
3. Chat as the customer, e.g. Flow A: ask about the panjabi → pick “blue M” → send a name, an `01XXXXXXXXX` phone number and a delivery address → confirm the quote. The agent quotes ৳1,290 + ৳60 delivery = **৳1,350**, commits the COD order on your confirmation, and the reply carries the receipt with the order number.
4. Open the **debug pane** for the conversation: every turn shows its config version, the recorded system prompt, the state before → after, the tool calls (args, result, ms), the guardrail trips, model, latency and tokens — plus the order and its totals.
5. Check the **inventory** page (`/t/<tenant>/inventory`): the sold variant's stock dropped by one. Edit the **agent config** (`/t/<tenant>/config`), save, and start another new test customer: the new conversation's recorded prompt carries the new values while the running one keeps the version it started with.

## Checks: what each command proves

| Command | What it proves |
|---|---|
| `make demo-check` | **CP3 gate (CI runs it):** the scripted §3.2 walk-through with the fake provider — builds the real gateway + core, logs in, creates a test customer, drives the four Flow A lines through the inbox composer (signed webhooks, real path), and asserts exactly one COD order in state `confirmed`, totals 1350 (1290 × 1 + 60 flat), the receipt reply naming the order number, one stock decrement, the recorded prompt carrying the persona/greeting, and a debug pane showing the turns' prompt, tool calls and config version. Forces `LLM_PROVIDER=fake`, `FAKE_MODE=scripted`, `FAKE_SCRIPT=fixtures/demo_script.yaml` in its own environment, so it never touches the network whatever `.env` holds. Runs on fixed ports 18081/18082/18090 with a generated token; well under 2 min. |
| `make burst` | **CP2:** stock-race test — 100 parallel checkout commits against stock 20 → exactly 20 successes, 80 clean `sold_out` rejections, 0 errors, commit p99 < 1 s. |
| `make ack-smoke` | **CP1:** 300 req/s signed webhooks against a running gateway (no core) → `artifacts/cp1_ack.json`; ACK p99 < 500 ms measured at the gateway HTTP layer. |
| `make simulate` | 300-customer flash-sale simulation → `artifacts/report.json` (lands in T11, Sprint 2). |
| `make smoke-live` | Optional real-model smoke, needs `DEEPSEEK_API_KEY` (lands in T13, Sprint 2). |

`make test` must stay green before any commit. CI runs in parallel against ephemeral postgres:16 + redis:7 services: lint (`gofmt`, `go mod tidy` drift, `go vet`, `go build`), OS-balanced test shards (`go test -shuffle=on` with coverage), race-detector shards (`go test -race`), the checkpoint gates (`make demo-check` CP3, `make ack-smoke` CP1, `make burst` CP2), and the `make sqlc` drift check.

## Environment

`.env.example` lists every key (BUILD-PLAN §11); copy it to `.env` (gitignored):

| Key | Default | Meaning |
|---|---|---|
| `DATABASE_URL` | `postgres://orphis:orphis@localhost:5432/orphis?sslmode=disable` | owner DSN for migrate/seed; the app pool re-roles to `orphis_app` |
| `REDIS_URL` | `redis://localhost:6379/0` | debounce ZSET (demo-check shares it; CI overrides) |
| `GATEWAY_PORT` | `8081` | webhook listener (`/webhooks/mock`, `/webhooks/messenger` when enabled, `/healthz`, `/metrics`) |
| `GATEWAY_URL` | `http://localhost:8081` | where the console POSTs the inbox's signed webhooks |
| `OUTBOUND_RATE_PER_SEC` | `10` | mock channel sends per account per second (T4) |
| `MOCK_SINK_PATH` | `artifacts/mock_sink.jsonl` | outbound mock sink (T4) |
| `CORE_METRICS_PORT` | `9090` | core `/metrics` + `/healthz` |
| `CONSOLE_ADDR` | `127.0.0.1:8082` | console listener; loopback unless `CONSOLE_ALLOW_REMOTE=1` (core serves no TLS — remote use belongs behind a TLS-terminating proxy) |
| `CONSOLE_COOKIE_SECURE` | _(empty)_ | set to `1` behind a TLS proxy (marks the session cookie `Secure`) |
| `HMAC_MOCK_SECRET` | `dev-mock-secret-change-me` | signs mock webhooks (gateway verifies, console signs inbox sends) |
| `ADMIN_TOKEN` | _(empty)_ | static admin token for the console, admin API and simulator endpoints; core refuses an empty, short (< 32 chars) or placeholder token — `make demo` / `make demo-check` generate one when unset |
| `LLM_PROVIDER` | _(empty)_ | `fake` \| `deepseek`; empty → `deepseek` when `DEEPSEEK_API_KEY` is set, else `fake` |
| `DEEPSEEK_API_KEY` | _(empty)_ | DeepSeek key — the manual demo walk-through needs this |
| `DEEPSEEK_BASE_URL` | _(empty)_ | override for the OpenAI-compatible endpoint |
| `DEEPSEEK_MODEL` | _(empty)_ | required when the provider is deepseek — an empty model is a startup error (`.env.example` ships `deepseek-flash`); the model is recorded on every turn |
| `FAKE_MODE` | `rules` | `rules` (free text in the inbox) \| `scripted` (exact turn sequence for tests / demo-check) |
| `FAKE_SCRIPT` | _(empty)_ | script file: `fixtures/demo_script.yaml` for demo-check, `fixtures/fake_rules.yaml` for rules mode |
| `SIM_CONCURRENCY` | `300` | simulator customers (Sprint 2, T11) |
| `SIM_SEED` | `42` | simulator RNG seed (Sprint 2, T11) |
| `MESSENGER_APP_SECRET` | _(empty)_ | the Meta **app** secret; verifies `X-Hub-Signature-256` on `POST /webhooks/messenger`. Empty → the Messenger routes are not mounted (the mock channel runs alone) |
| `MESSENGER_VERIFY_TOKEN` | _(empty)_ | the token Meta echoes in the `GET /webhooks/messenger` subscription handshake; empty refuses every handshake |
| `GRAPH_API_BASE` | `https://graph.facebook.com` | Graph API base URL for Messenger sends (tests point it at a local stub) |
| `GRAPH_API_VERSION` | `v26.0` | Graph API version in the send URL (default from Meta docs, Oct 2026 — confirm in the T19 phase B live run) |

## Repo layout

```
orphis-agent-v2-backend/
├─ cmd/
│  ├─ gateway/main.go        # HTTP webhook in + outbound sender
│  ├─ core/main.go           # workers + agent runtime + orchestrator + console HTTP
│  └─ sim/main.go            # seed, ack-smoke, demo-check (simulator driver lands in T11)
├─ internal/
│  ├─ events/                # versioned event schema + codec (FROZEN)
│  ├─ queue/                 # jobs table: enqueue-in-tx, SKIP LOCKED consumers
│  ├─ store/                 # sqlc output + repos + RLS session helper
│  ├─ orchestrator/          # state machine, per-conversation serialization, debounce
│  ├─ agent/                 # runtime loop, guardrails, prompt from agent config
│  │  └─ providers/          # fake/ (tests, CI), deepseek/ (demo)
│  ├─ agentcfg/              # agent config v1: types, defaults, validation, versioned store
│  ├─ console/               # admin API + test inbox UI, served by core (no third binary)
│  ├─ tools/                 # tool registry + the 5 sprint tools (§7.2)
│  ├─ gateway/               # channel adapters: mock/ first; hmac, dedupe, throttle
│  ├─ sim/                   # scenarios, personas, driver (Sprint 2, T11)
│  └─ obs/                   # slog setup, metrics registry
├─ migrations/               # 0001_init.sql (+ RLS), 0002_queue.sql, …
├─ fixtures/                 # catalog_seed.json, fake_rules.yaml, demo_script.yaml
├─ scripts/demo.sh           # make demo driver (migrate + seed + both binaries + token)
├─ artifacts/                # gitignored: transcripts/, report.json, demo logs
├─ docs/                     # CONCEPT, BUILD-PLAN, AUDIT, FRONTEND, COMPETITORS
└─ .env.example
```

## Sprint 1 status

Done: repo scaffold, schema + RLS, queue, gateway, events, orchestrator, agent runtime + fake/DeepSeek providers, core tools + burst, minimal flows, agent config v1, inventory API + CSV import, test inbox UI, console inventory + config pages, and this card (README + demo script). Definition of done (§3): `make burst` exactly-20, `make demo-check` green in CI, webhook ACK p99 < 500 ms, dedupe / idempotent-commit / isolation acceptance tests green, `make demo` smoke-tested. The one item that stays open is the **manual DeepSeek walk-through** (needs a key — see the T14 PR note): with `LLM_PROVIDER` empty and `DEEPSEEK_API_KEY` set, walk Flow A by hand in the inbox and confirm the replies follow the configured persona and language.
