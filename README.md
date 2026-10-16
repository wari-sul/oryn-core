# Orphis

Multi-tenant AI sales & support agent platform for social-commerce merchants — Bangladesh pilot, Facebook Messenger first.

**Status: Sprint 1 in progress (T1–T5 landed).** Sprint 1 ends in a test inbox + admin console (BUILD-PLAN v1.6); live progress is the GitHub project “Orphis v2 · Sprint 1”.

## Start here

- **`AGENTS.md`** — instructions for AI agents working in this repo (rules, dispatch protocol, evidence bar)
- **`docs/CONCEPT.md`** — master concept + decision ledger (wins on conflicts)
- **`docs/BUILD-PLAN.md`** — task cards (Sprint 1: T1–T9, T14–T18; Sprint 2: §8b), frozen interfaces, acceptance tests
- **`docs/AUDIT.md`** — project audit + resolution addendum + build-plan audit
- **`docs/FRONTEND.md`** — frontend capability map (Tabler); the T17/T18 test console uses part of it
- **`docs/COMPETITORS.md`** — competitive landscape & watchlist

## Run locally

**Prerequisites:** Go (version pinned in `go.mod`), Docker with the compose plugin, `make`. The `DATABASE_URL` user must be able to **create databases and roles** (`CREATEDB` + `CREATEROLE`; the compose superuser is): integration tests create a throwaway database per test, and also provision a non-superuser owner role to prove the production access model.

```sh
cp .env.example .env   # optional: without it the Makefile falls back to the same DSN
make up                # start postgres:16 + redis:7, wait until healthy
make migrate           # apply migrations (idempotent)
make seed              # load fixtures/catalog_seed.json: 2 tenants + catalog (idempotent)
make test              # go vet + go test -count=1 — needs Postgres up; must be green before any commit
make down              # stop the services (data persists in the pgdata volume)
```

`make sqlc` regenerates `internal/store/db` (committed) from `migrations/` + `internal/store/queries/` using the pinned sqlc Docker image. Integration tests create and drop their own throwaway databases; an unreachable Postgres fails the tests, it never skips them.

**Database access model:** app code and tests run as the `orphis_app` role (RLS enforced, set on every pool connection); `make migrate` and `make seed` are admin ops that use the DSN owner directly. Every tenant query goes through `store.WithTenant`.

`make help` lists every target. Until its task lands, a target (or the binary it runs) exits 1 with "not implemented — lands in T<n>"; the column below says which task (the status line above says which have landed). T11 and T13 are Sprint 2:

| Target | What it does | Lands in |
|---|---|---|
| `make run-gateway` / `make run-core` | run the two service binaries | T4 / T6 |
| `make ack-smoke` | CP1: 300 req/s signed webhooks against a running gateway (no core) → `artifacts/cp1_ack.json` | T5 |
| `make burst` | stock-race test: exactly 20 of 100 commits | T8 |
| `make simulate` | 300-customer flash-sale simulation → `artifacts/report.json` | T11 |
| `make smoke-live` | optional real-model smoke (needs `DEEPSEEK_API_KEY`) | T13 |
| `make demo` / `make demo-check` | the test-inbox demo / its scripted check (fake provider, CI) | T14 |

CI (`.github/workflows/ci.yml`) runs `make test` against a postgres:16 service on every push and pull request, then fails if `make sqlc` changes the committed generated code.
