# AGENTS.md — Orphis

> Canonical agent instructions for this repo (cross-tool standard). Claude Code: see `CLAUDE.md`, which imports this file.

## What this repo is

**Orphis** — a multi-tenant AI sales & support agent platform for social-commerce merchants (Bangladesh pilot; Facebook Messenger first). Status: **Sprint 1 shipped (all 14 cards T1–T9, T14–T18 merged; test inbox + admin console live)**; next is Sprint 2 (T10 → T25 → T20 → T26 → T11 → T12 → T23 → T19B → T22 → T13 → T27; T21 and T19A merged; T24 deferred; BUILD-PLAN §8b v1.9). Live progress is the GitHub project “Orphis v2 · Sprint 1” and the Sprint 1 (closed) / Sprint 2 milestones. The spec set in `docs/` is complete and audited. Repo: `wari-sul/oryn-core` (public; remote `origin`). **Rebrand in progress:** the project is becoming **ORYN** and the repository was renamed from `orphis-agent-v2-backend` to `oryn-core` — see the README notice; full code, console, docs and module rebranding is deferred.

> **Predecessors (obsolete — do not use):** `wari-sul/orphis-ai-agent`, `wari-sul/orphis-web`, and `wari-sul/orphis-integration-engine` (planning/scaffold only, Sep 2026) are abandoned, unfinished earlier attempts. This project is a **fresh build** — never extend, import, or copy from the predecessor repos. Reference them only if the human explicitly asks for a historical comparison.

## Context map (read before working)

| File | Role | Authority |
|---|---|---|
| `docs/CONCEPT.md` | Master concept + decision ledger | **Wins on conflicts** |
| `docs/BUILD-PLAN.md` | Task cards (Sprint 1: T1–T9, T14–T18 · Sprint 2: §8b), frozen interfaces, acceptance tests | The work spec |
| `docs/AUDIT.md` | Audit findings; §10 resolution addendum, §11 plan audit, §12–§14 repo/T2 audits | Review rules |
| `docs/FRONTEND.md` | Tabler capability map (the T17/T18 test console uses part of it; full UI later) | Reference |
| `docs/COMPETITORS.md` | Competitive landscape | Reference |

## How work is dispatched

1. Sprint 1 is done — all its cards are merged. Tasks execute **in the dispatch order** of `docs/BUILD-PLAN.md` §8b (Sprint 2, v1.9: T10 → T25 → T20 → T26 → T11 → T12 → T23 → T19 phase B → T22 (design first) → T13 → T27; T21 and T19 phase A are merged; T24 is deferred). **One task = one PR**, on a branch `t<id>-<slug>`, squash-merged into one commit on `main`. The T19 messaging-window correction landed (CONCEPT v0.8, AUDIT §15). T10 (`order_commit` + migration), T20 (additive §7.2 tool + migration), T23 (additive §7.4), T25 (debounce/commit semantics), T26 (queue locking, additive §7.4) and T22 (design PR first) wait for the human’s go. Single writer, sequential (BUILD-PLAN §4.7): the next task starts only after the previous task’s PR is merged. Progress is tracked in GitHub project “Orphis v2 · Sprint 1” (one issue per card; the PR body says `Closes #<issue>`).
2. **Do not start tasks out of order** or combine tasks.
3. Before coding: re-read the task card, §4 ground rules, and §7 frozen interfaces.
4. Done = the task's acceptance test(s) pass + `make test` green + a PR body per the template in *Audited PR workflow*.
5. **Every change ships as a pull request** (human instruction, 2026-10-15): open the PR → audit it (code review + tests + CI) → fix findings on the branch → re-audit → when a round meets the merge criterion below (and, if the human gate applies, the human has said go), squash-merge with a comment summarising the audit rounds. Never commit straight to `main`. Details in *Audited PR workflow* below.

## Hard rules (do not violate)

- **`docs/` changes only through an audited PR** (see dispatch step 5). A PR that touches the spec must say so in its body; a PR that changes a frozen interface must name each change under "Frozen interfaces touched". Audit records (`docs/AUDIT.md` findings, executed briefs such as `R1-BRIEF.md`) are never reworded — append, don't edit.
- **Frozen interfaces** (`BUILD-PLAN.md` §4 rule 1 and §7): event schema (§7.1), tool JSON contracts (§7.2), state-machine names (§7.3), agent config v1 (§7.4, from T15), and table/column names of the tenant-scoped tables (§6) — changes require human approval.
- **Non-goals** (`BUILD-PLAN.md` §2): no UI beyond the test console (T17/T18), no real channel integration before T19 (Sprint 2), no auth beyond a static token (and the console session derived from it, T17), no credits/billing, no ASR — do not build them.
- **Dumb pipes:** the gateway contains no domain logic and no LLM calls.
- **The state machine owns commerce state;** the LLM never decides order state; stock/price/order facts may come only from tool results.
- **Every query is tenant-scoped:** it runs under `store.WithTenant` (RLS) and names its `tenant_id` explicitly. The only cross-tenant path is the named SECURITY DEFINER functions of `BUILD-PLAN.md` §6.
- **One task = one PR = one squash commit on `main`**, subject `T<id>: <summary> (#<pr>)`; spec-only PRs use `docs: …`. No drive-by refactors. No new dependencies without listing them in the PR note.
- **Before any `git push`**: run `git log --oneline origin/main..HEAD` and confirm every listed commit is yours and intended for origin. This working tree is shared with other agent sessions — another agent's unpushed commit will ride along with your push. If the list contains anything unexpected, **stop and ask**.
- **When ambiguous: stop and ask.** Never invent; log the question in the PR note.

## Audited PR workflow

- **PR body:** Changed · Spec touched (or "none") · Frozen interfaces touched (or "none") · New dependencies · Tested (raw evidence) · Audit rounds (one line per round, appended as rounds happen) · Review focus · Questions / decisions taken.
- **Each audit round:** post the dispositions as a PR comment (fixed / accepted / follow-up, with the commit). Fix on the branch as one commit per round (`T<id>: review round N — …`).
- **Merge criterion:** merge when a round has **no finding that threatens correctness** — exactly-once, tenant isolation, data loss, oversell, a broken documented guarantee or frozen interface. Cleanup, throughput and nice-to-haves go to issues labelled `follow-up` (added to the project board); fixes made after a clean round get a short confirmation round.
- **Human gate:** a PR that changes a frozen interface (the *Hard rules* list) or the spec, or that adds or changes what BUILD-PLAN §10 has the human review in full (migrations (including SECURITY DEFINER functions), `order_commit` SQL, queue locking, RLS policies, the state-machine table, the event schema), waits for the human's explicit go before merging, even after a clean round. Record the approval in the merge comment.
- **Squash message:** merge with `gh pr merge --squash --subject "<subject> (#<pr>)" --body ""` — never GitHub's default body, which lists every branch commit and can add `Co-authored-by` lines.
- **Spec-only / repo-docs PRs:** branch `docs-<slug>`, title and round commits `docs: …` (`docs: … review round N — …`).
- **CI on every pushed round** (`gh run list` / `gh run watch`), not just local `make test`: the workflow runs 3 parallel jobs — **Static checks** (`gofmt`, `go mod tidy` drift, `go vet`, `go build`, `sqlc` drift), **Go tests** (the full suite once, shuffled, with `-race` and coverage) and **Release gates** (CP1 `ack-smoke`, retried once on a transient timing stall; CP2 `burst`; CP3 `demo-check`; each runs even if an earlier one failed). local `make test` does not cover all of these.
- **Guards get mutation checks:** break each new guard on purpose and confirm a test fails. A mutant must **compile** — a build error reports no failing test and looks like a survivor (or a kill) by accident.
- **No tool branding:** commit messages, PR bodies and comments carry no "Generated with …" footers or `Co-Authored-By` trailers (human instruction, 2026-10-16).
- **Board:** move the task issue and PR through Todo → In review → Done and record "Audit rounds" on merge.

## Commands

```
make up          # start postgres + redis (docker compose)
make migrate     # apply migrations
make seed        # load the 2-tenant catalog fixture (idempotent)
make sqlc        # regenerate internal/store/db (committed; CI checks drift)
make test        # all tests — must be green before any commit
make down        # stop postgres + redis
make run-gateway # channel gateway (needs DATABASE_URL, HMAC_MOCK_SECRET)
make run-core    # core (workers + agent runtime + orchestrator + console)
make ack-smoke   # CP1: 300 req/s signed webhooks against a running gateway, no core → artifacts/cp1_ack.json
make simulate    # 300-customer flash-sale simulation → artifacts/report.json (Sprint 2, T11)
make burst       # stock-race test (must pass: exactly 20 of 100 commits) (T8)
make smoke-live  # OPTIONAL real-model smoke (needs DEEPSEEK_API_KEY) (Sprint 2, T13)
make demo        # (T14) gateway + core (core serves the console / test inbox); DeepSeek when DEEPSEEK_API_KEY is set and LLM_PROVIDER is empty (T14 empties it in .env.example — clear it in an older .env)
make demo-check  # (T14) scripted demo walk-through, fake provider (CI)
```

A target tagged with a task id is a stub until that task lands: it prints "not implemented — lands in T<n>" and exits non-zero — never use it as evidence before then. T11 and T13 are Sprint 2.

## Evidence bar

Show raw command output. "It should work" is not evidence — passing test output and report files are. For a checkpoint, include its artifact (CP1: `artifacts/cp1_ack.json`); for T13, the quality-snapshot path. Numbers from the dev container are labelled as such, never presented as production figures.

## When you finish a task

1. Run `make test` plus the task's acceptance command; open the PR with the body above.
2. Run the audit rounds until the merge criterion holds; if the human gate applies, ask and wait for the go; merge with the summary comment; update the board.
3. Report to the human (what landed, evidence, follow-ups, open questions) and wait for the go before dispatching the next task, unless told to continue on your own.
