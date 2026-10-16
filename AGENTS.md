# AGENTS.md — Orphis

> Canonical agent instructions for this repo (cross-tool standard). Claude Code: see `CLAUDE.md`, which imports this file.

## What this repo is

**Orphis** — a multi-tenant AI sales & support agent platform for social-commerce merchants (Bangladesh pilot; Facebook Messenger first). Status: **Sprint 1 in progress (T1–T4 landed; plan v1.6 — ends in a test inbox + admin console)**. The spec set in `docs/` is complete and audited. Repo: `wari-sul/orhis-agent-v2-backend` (private; remote `origin`).

> **Predecessors (obsolete — do not use):** `wari-sul/orphis-ai-agent`, `wari-sul/orphis-web`, and `wari-sul/orphis-integration-engine` (planning/scaffold only, Sep 2026) are abandoned, unfinished earlier attempts. This project is a **fresh build** — never extend, import, or copy from the predecessor repos. Reference them only if the human explicitly asks for a historical comparison.

## Context map (read before working)

| File | Role | Authority |
|---|---|---|
| `docs/CONCEPT.md` | Master concept + decision ledger | **Wins on conflicts** |
| `docs/BUILD-PLAN.md` | Sprint 1: task cards T1–T14, frozen interfaces, acceptance tests | The work spec |
| `docs/AUDIT.md` | Audit findings; §10 resolution addendum, §11 plan audit, §12–§14 repo/T2 audits | Review rules |
| `docs/FRONTEND.md` | Tabler capability map (UI phase — later) | Reference |
| `docs/COMPETITORS.md` | Competitive landscape | Reference |

## How work is dispatched

1. Tasks execute **in the dispatch order** of `docs/BUILD-PLAN.md` §8 (Sprint 1: T1 → T2 → T3 → T4 → T5 → T6 → T15 → T7 → T8 → T9 → T16 → T17 → T18 → T14; Sprint 2 in §8b). One task per session, one commit. Progress is tracked in GitHub project “Orphis v2 · Sprint 1” (one issue per card).
2. **Do not start tasks out of order** or combine tasks.
3. Before coding: re-read the task card, §4 ground rules, and §7 frozen interfaces.
4. Done = the task's acceptance test(s) pass + `make test` green + a PR note (changed / tested / what to review / open questions).
5. **Every change ships as a pull request** (human instruction, 2026-10-15): open the PR → audit it (code review + tests + CI) → fix findings on the branch → re-audit → when an audit round is clean, squash-merge with a comment summarising the audit rounds. Never commit straight to `main`.

## Hard rules (do not violate)

- **`docs/` changes only through an audited PR** (see dispatch step 5). A PR that touches the spec must say so in its body; a PR that changes a frozen interface must name each change under "Frozen interfaces touched". Audit records (`docs/AUDIT.md` findings, executed briefs such as `R1-BRIEF.md`) are never reworded — append, don't edit.
- **Frozen interfaces** (`BUILD-PLAN.md` §7): event schema, tool JSON contracts, state-machine names, table/column names — changes require human approval.
- **Non-goals** (`BUILD-PLAN.md` §2): no UI beyond the test console (T17/T18), no real channel integration before T19 (Sprint 2), no auth beyond a static token (and the console session derived from it, T17), no credits/billing, no ASR — do not build them.
- **Dumb pipes:** the gateway contains no domain logic and no LLM calls.
- **The state machine owns commerce state;** the LLM never decides order state; stock/price/order facts may come only from tool results.
- **Every query is tenant-scoped:** it runs under `store.WithTenant` (RLS) and names its `tenant_id` explicitly. The only cross-tenant path is the named SECURITY DEFINER functions of `BUILD-PLAN.md` §6.
- **One task = one commit**, message format `T<id>: <summary>`. No drive-by refactors. No new dependencies without listing them in the PR note.
- **Before any `git push`**: run `git log --oneline origin/main..HEAD` and confirm every listed commit is yours and intended for origin. This working tree is shared with other agent sessions — another agent's unpushed commit will ride along with your push. If the list contains anything unexpected, **stop and ask**.
- **When ambiguous: stop and ask.** Never invent; log the question in the PR note.

## Commands (exist after T1)

```
make up          # start postgres + redis (docker compose)
make migrate     # apply migrations
make seed        # load the 2-tenant catalog fixture (idempotent)
make sqlc        # regenerate internal/store/db (committed; CI checks drift)
make test        # all tests — must be green before any commit
make simulate    # 300-customer flash-sale simulation → artifacts/report.json (Sprint 2, T11)
make burst       # stock-race test (must pass: exactly 20 of 100 commits)
make smoke-live  # OPTIONAL real-model smoke (needs DEEPSEEK_API_KEY) (Sprint 2, T13)
make demo        # (T14) gateway + core (core serves the console / test inbox); DeepSeek if DEEPSEEK_API_KEY set and LLM_PROVIDER unset
make demo-check  # (T14) scripted demo walk-through, fake provider (CI)
```

## Evidence bar

Show raw command output. "It should work" is not evidence — passing test output and report files are. For T13, include the quality-snapshot path.

## When you finish a task

1. Run `make test` plus the task's acceptance command.
2. Write the PR note: changed / tested / review-focus / questions.
3. Stop. The human reviews before the next task is dispatched.
