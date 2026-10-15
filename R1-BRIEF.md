# R1-BRIEF — Remediation task (audit §13 + §14 findings)

> **Read-only for agents.** This is a work order, not spec. Do not edit it.
> Supersedes: nothing — it consolidates the R1 brief, the reviewer's rulings, and the §14 addendum into one dispatch.
> Status: **EXECUTED** (branch `r1`, merged to main at `3ba96e5`). Step 5 ruled: **A3-1 = Option A**, applied to BUILD-PLAN §7.3/T9/T10 and CONCEPT §4.2/§5/§8.2 (v0.6). Step 7 approvals granted and written into §6/§7.1/§7.2. Step 0 (dev DB reset) still pending — destructive, requires the human.

## 0. Context — read before anything else

1. `AGENTS.md` — note the **pre-push range-check rule** (`git log --oneline origin/main..HEAD`).
2. `docs/AUDIT.md` **§13** — 12 findings from an independent auditor (a separate session).
3. `docs/AUDIT.md` **§14** — 26 confirmed findings from a second independent review (33-agent workflow, adversarial verification, 0 false positives). §14.1 maps its convergence with §13; §14.2 lists 11 new findings (N1–N11).
4. `docs/BUILD-PLAN.md` §6–§8 — the spec you are remediating against.

HEAD has advanced well past your T2 commit (`81c1e8a`): `517a5c9` (AGENTS.md pre-push rule), `d520257` (BUILD-PLAN §6 wording), `a493686` (§13), `4dac733` (§14). **`81c1e8a` is on `origin/main`** — T2 is published, which is why step 1 needs an explicit in-place-migration ruling (granted below).

You wrote T2, so most code findings are fixes to your own work. **Reproduce the evidence yourself** — do not take §13, §14, or this brief on faith. In your prep you already found two defects in the auditor's suggested fixes (the `relkind` filter and the "≥1 policy" weakness); both are ratified in step 2. Keep doing that.

## 1. Execution constraint — isolated worktree

An independent review process was reading the shared checkout; it has finished, but the discipline stays:

```bash
git worktree add ../orhis-r1 -b r1 origin/main
cd ../orhis-r1
```

Work **only** in `../orhis-r1` on branch `r1`. Do not touch the main checkout. Do not push. Do not merge. Report the branch when done; a human reviews before it lands.

## 2. Step 0 — reset the dev database FIRST (easy to miss, breaks everything after)

`0001_init.sql` is being edited **in place** (step 3). goose records migrations as applied and does not checksum them, so **the dev database will silently keep the OLD schema** — no new CHECK constraints, no `ALTER ROLE`, no explicit revokes. Tests use fresh throwaway databases so they would pass against the new schema while the dev DB runs the old one. That divergence will produce baffling results later.

So, before any code work:

```bash
make down && docker volume rm orhis_pgdata && make up && make migrate && make seed
```

(Do this in the main checkout or the worktree — the compose project name is fixed to `orphis`, so both share the stack. Confirm the volume name with `docker volume ls` first.) Paste the output. This step is repeated at the END of R1 to leave the dev DB matching the edited migrations.

## 3. Code fixes

**A3-3 · `CREATE ROLE` race (P1 — breaks CI at T3).** Wrap the create in `BEGIN … EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL; END`. Both codes: 42710 when the role is already committed, 23505 when a competing migration commits while this one waits on the `pg_authid` index. Advisory locks cannot help — roles are cluster-wide, locks are per-database.

*Ruling: editing published `0001` in place is APPROVED.* Rationale on the record: goose does not checksum migrations; the only applied instance is the dev volume (handled by step 0); no production database exists. **Standing policy: while no production/tenant database exists, migrations may be edited in place; from the first prod deployment onward they are append-only.**

**N3 · role attributes are never enforced on a pre-existing role.** After the guarded create, add an unconditional `ALTER ROLE orphis_app NOLOGIN NOSUPERUSER NOBYPASSRLS;`. A role that already exists with LOGIN/SUPERUSER/BYPASSRLS is currently accepted silently.

**N4 · `0002` grants nothing explicitly.** `jobs` / `jobs_id_seq` access depends entirely on `0001`'s `ALTER DEFAULT PRIVILEGES`, which only covers objects created afterwards *by the role that ran the ALTER*. Add explicit grants in `0002`.

**A3-2 · the RLS proof is vacuous on 8 of 15 tables (P1).** Your plan is approved with your two corrections RATIFIED as improvements on §13:
- (a) Fill all 15 tables via an owner-connection test helper (kept out of `catalog_seed.json`), and **self-check the starting point** — the owner must see >0 rows per tenant per table, or the test fails. Then per table: no tenant → 0 rows; tenant A → count equals the owner's count of A's rows and 0 of B's; insert with B's id while scoped to A → 42501.
- (b) Catalog-driven test: every relation in `public` with `relkind IN ('r','p')` except `goose_db_version` must have `relrowsecurity AND relforcerowsecurity`; **exactly one policy** whose `USING` and `WITH CHECK` match the expected nullif expression (id-based for `tenants`) — *not* "≥1 policy", which a permissive `USING (true)` would satisfy; a `tenant_id uuid NOT NULL` column (`tenants` excepted); and the collected set must equal the test's table list, so a new table forces an update. Plus your addition: every relation `orhis_app` holds any privilege on must be in that RLS'd set.
- Your M2 reasoning is correct and important: `FORCE` only binds the owner, `orhis_app` is not the owner, so no row-count assertion can detect a missing `FORCE` — only the catalog test can.

**A3-5 · RLS-only queries (P2) — APPROVED, both halves.** Your framing pushback is fair: the rule is ambiguous, and an ambiguous rule is itself the defect.
- Add explicit `tenant_id` predicates to all four read queries. `GetVariantBySKU` matters most — `:one` on a natural key returning an arbitrary tenant's row is the failure we cannot afford.
- `WithTenant` re-asserts the role transaction-locally alongside the GUC, one round trip: `SELECT set_config('app.tenant_id',$1,true), set_config('role','orphis_app',true)`.
- **KEEP the connect-time `SET ROLE` as the baseline.** The tx-local re-assertion is a second layer against `DISCARD ALL`, not a replacement.
- Doc rewording (step 4): AGENTS.md + §4.6 → "every query runs under `WithTenant` (RLS); the only cross-tenant path is the named SECURITY DEFINER functions of §6." Plus the ops note: never front the app pool with a pooler whose reset query is `DISCARD ALL`.

**A3-8 + N12 · state vocabulary and CHECKs — APPROVED, and BATCH it.** Switch `store_test.go:232` from `'pending','pending'` to the CONCEPT §4.3 values (`processing` / `awaiting_payment`), **and** add CHECK constraints for `orders.fulfillment_state` and `orders.payment_state` in the same `0001` edit. `0001` is already open, the value sets are locked in CONCEPT §4.3, and this is the last moment it costs nothing. `jobs.status` waits for T3; `channel_accounts.channel` waits for v2.

**N1 · the suite is coupled to a superuser DSN (P2).** Three tests hard-depend on `DATABASE_URL` being superuser/BYPASSRLS, and `seed.go`'s claimed seed-under-forced-RLS path is never exercised — with a non-superuser owner the suite fails. Production *is* non-superuser. Make the suite pass under a non-superuser owner, or add an explicit test of the production role model. §13.5 listed this as "could not verify"; §14 identifies it as a defect.

**N2 · `make test` can go green from the Go test cache (P2).** Observed: `(cached)`, 0.216 s wall. Change the target to `go test -count=1 ./...`. **Then re-run the entire M0–M6 table** — acceptance evidence must never be a cache hit, and prior pasted output is suspect until re-run.

**N5 · `sim seed` resolves the fixture relative to CWD**, so it only works from the repo root. Embed the fixture or resolve it relative to the executable; otherwise fail with a clear message.

**N6 · `TestAppPoolIsFenced` selects `session_user` but only logs it** — the PR note claimed an assertion. Assert it.

**N7 · widen `TestMigrateIsIdempotent`'s catalog snapshot** to include `pg_default_acl`, role attributes, and functions/triggers.

**A3-10 · CI drift check misses untracked files.** `make sqlc && test -z "$(git status --porcelain)"`. Prove it with an untracked generated file, before and after.

**N8 · CI double-runs on same-repo PR branches** (`on: push` + `on: pull_request`, unfiltered) — pre-existing from T1. **Your call:** filter `push` to `main`, or accept the duplicate. State your choice in the PR note.

## 4. Mutation matrix M0–M6 — APPROVED as you specified

Run all mutations in the `r1` worktree/scratchpad against throwaway databases. M6 (the race) needs an **isolated `postgres:16` container with the role absent** — the dev cluster already has `orphis_app` and would hide the race. Paste the **full results table**; the table is the evidence, not a summary of it. Re-run under `-count=1` per N2.

## 5. BLOCKED — A3-1 (P0/P1, human ruling required)

Both independent reviews, the shipped DDL, and the AGENTS.md conflict rule (CONCEPT wins) all converge on **Option A**: `checkout_collect → order_committed → payment_route → awaiting_verification → confirmed` — order created and stock committed at checkout completion, verification runs against the existing order, expiry releases stock to the waitlist.

**Do not touch §7.3, T9, T10, or Flow A until the human rules.** Until then, write the options note only (what each costs, what the DDL already assumes). If the ruling has arrived by the time you read this, apply it and record the ruling verbatim in the PR note.

## 6. Doc-accuracy fixes (A3-12 + N9–N11)

Exception granted for R1: you may edit `docs/` for the items below. Every edit goes in the PR note with its finding id.

- AUDIT §12 A2-5 repo names — verify against `gh repo list` and correct; check `AGENTS.md`'s predecessor note too and fix whichever file is wrong.
- BUILD-PLAN T2 acceptance: "0 rows / errors" → "0 rows".
- Tool-count consistency: §5 "4 sprint tools" vs §7.2/T8's five; §10 "3–4".
- Add the dotted→snake_case tool-name mapping (CONCEPT §9 vs BUILD-PLAN §7.2).
- Bump BUILD-PLAN to **v1.2** with a changelog line (changed in `0d0c510`, `d520257`, and R1 with no bump).
- AGENTS.md + README: "Status: pre-build" is stale → "Sprint 1 in progress (T1–T2 landed)"; add `make seed` / `make sqlc` to the command lists.
- AUDIT header (v1.0 / "audits CONCEPT v0.3"), §8 next actions, §9 artifact map (`DATA-MODEL.md` never created — mark superseded by BUILD-PLAN §6), §9 sign-off checklist: mark §1–§9 historical (pre-§10) and update the checklist against §10's resolutions.
- CONCEPT §13 "Overselling → Reservations + TTL": add the burst no-hold rule (§8.2).
- CONCEPT: add §10's **SMS fallback** for P0-2 — CONCEPT wins on conflicts but doesn't mention it.
- COMPETITORS §4 gap 9: stale since CONCEPT §8.7 — update or strike.
- FRONTEND §3 "13-screen inventory" (§2 has 14 rows); §3b "no CDN" vs CONCEPT §10 "nginx/CDN in front" — reconcile.
- BUILD-PLAN §2 promises a static admin token but §11/`.env.example` have no variable — add it (DoD §3.8 requires `.env.example` complete).
- **N9**: back-document the additive constraints into §6 (`orders unique(tenant_id, order_no)`; `variants price/sale_price >= 0`; `order_items qty > 0 / unit_price >= 0`; `payment_verifications amount >= 0`) so spec and DDL agree.
- **N10**: make the `goose_db_version` carve-out explicit rather than incidental — `REVOKE` from `orhis_app` and record why (default privileges would otherwise grant DML on all future public tables).
- **N11**: document `storetest.NewDB`'s CREATEDB requirement in README prerequisites.

**Hard limit on AUDIT.md:** apply ONLY the corrections listed here. Do not reword, renumber, downgrade, or remove any finding. Narrow exception: you may append a bracketed factual addendum where §13 describes T2 as unpushed and where §13.5 lists "CI for `81c1e8a`" as unverifiable — `[Reviewer note: 81c1e8a reached origin/main via a docs push; CI run 38653041885 green, including the postgres service container and the drift check.]`

## 7. List as "needs human approval" — recommend, do NOT change

A3-4 (SECURITY DEFINER hardening: `REVOKE … FROM PUBLIC` per function, `ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC`, a dedicated `NOLOGIN NOSUPERUSER BYPASSRLS` definer owner e.g. `orphis_system` granted only on `jobs`/`channel_accounts`, pinned `search_path`); A3-6 (strip `price_snapshot` and `idempotency_key` from the LLM-visible `order_commit` contract — orchestrator-invoked, price read from `conversations.state`, key derived server-side; frozen §7.2 change); remaining A3-8 items (partial `unique(tenant_id, txn_id)`, `dedupe_key` format, `message.out` + `staff.action` payloads, waitlist storage, orders customer-name column); A3-9 (terminal state set, Flow B conversation semantics, the `whose_status` typo); A3-11 (T13 image cases vs the text-SKU non-goal — reconcile by routing image → provider vision → extracted SKU → `catalog_lookup{query_type:"sku"}`, or amend the non-goal). For each: your recommendation plus the exact edit you would make.

## 8. Completion

- Finish with step 0's reset again, so the dev DB matches the edited migrations. Paste it.
- `make test` green under `-count=1`; commit on branch `r1`, message format `R1: <summary>`; one commit per finding group is fine.
- PR note: per finding id, the M0–M6 results table, the diff stat, your N8 choice, and the step-7 approval list.
- **Stop.** Do not push, do not merge, do not start T3.
