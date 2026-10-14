# Orphis

Multi-tenant AI sales & support agent platform for social-commerce merchants — Bangladesh pilot, Facebook Messenger first.

**Status: pre-build.** The spec set is complete and audited; Sprint 1 (vertical spine + simulator) is planned and ready to execute.

## Start here

- **`AGENTS.md`** — instructions for AI agents working in this repo (rules, dispatch protocol, evidence bar)
- **`docs/CONCEPT.md`** — master concept + decision ledger (wins on conflicts)
- **`docs/BUILD-PLAN.md`** — Sprint 1: task cards T1–T14, frozen interfaces, acceptance tests
- **`docs/AUDIT.md`** — project audit + resolution addendum + build-plan audit
- **`docs/FRONTEND.md`** — frontend capability map (Tabler) for the UI phase
- **`docs/COMPETITORS.md`** — competitive landscape & watchlist

## Run locally

**Prerequisites:** Go (version pinned in `go.mod`), Docker with the compose plugin, `make`.

```sh
cp .env.example .env   # optional for now; the Makefile loads .env if present
make up                # start postgres:16 + redis:7, wait until healthy
make test              # go vet + go test — must be green before any commit
make down              # stop the services (data persists in the pgdata volume)
```

`make help` lists every target. Some are stubs until their Sprint 1 task lands (they exit 1 with "not implemented"):

| Target | What it does | Lands in |
|---|---|---|
| `make migrate` | apply migrations | T2 |
| `make run-gateway` / `make run-core` | run the two service binaries | T4 / T6 |
| `make burst` | stock-race test: exactly 20 of 100 commits | T8 |
| `make simulate` | 300-customer flash-sale simulation → `artifacts/report.json` | T11 |
| `make smoke-live` | optional real-model smoke (needs `DEEPSEEK_API_KEY`) | T13 |

CI (`.github/workflows/ci.yml`) runs `make test` on every push and pull request.
