# Orphis — Project Audit & Validation Report

> v1.0 · Oct 2026 · §1–§9 audit `CONCEPT.md` (v0.3) and `COMPETITORS.md` (v0.1) and are **historical (pre-§10)**; §10–§14 are later addenda covering CONCEPT v0.4+, BUILD-PLAN and the T2 implementation.
> Method: full re-read + cross-reference of every section + adversarial review against the founder's decisions and the grill sessions. Structural doc errors were fixed during this audit and are marked ✅; unresolved items remain listed.

---

## 1. Verdict summary

> **Historical (pre-§10).** §1–§9 record the original audit of CONCEPT v0.3; later resolutions are in §10–§14.

**The concept is internally coherent, differentiated, and buildable — but it is not yet *startable*.** Three things gate the first line of code:

1. **§16-5: team size & timeline are still unratified** — and v1's scope (as listed in §14) is realistically 6–12 engineer-months for 1–2 devs. Until this is answered, every other plan is fiction.
2. **Messaging-window vs. async verification (P0, unresolved)** — the flagship flow depends on messaging a customer *after* management confirms payment, which may be hours or days later. If the channel window is closed, the confirmation can't be delivered. This can break the flagship flow and is still unsolved in the doc.
3. **Market-side validation hasn't started** — inventory discipline, voice-note share, real merchant stock sheets, shadow-mode acceptance: all identified, none measured. v0 spikes close this cheaply.

**Strongest assets:** the burst-capacity wedge (converts a trust problem into a capacity problem), the back office as moat (LazyChat syncs catalogs; you own the system of record), and an architecture that is unusually well-matched to the scale (stateless, resumable, Postgres-centric, cheap to operate).

---

## 2. Decision ledger (consolidated — the project's constitution)

| # | Decision | Value | Status |
|---|---|---|---|
| 1 | Pilot market | Bangladesh (f-commerce) | **Locked** |
| 2 | ICP | Medium-to-large shops with real volume, staff, stock discipline | **Locked** |
| 3 | Core wedge | Flash-sale burst capacity (100+ concurrent DMs), 24/7, FCFS | **Locked** |
| 4 | Channel order | Messenger → WhatsApp → others | **Locked** |
| 5 | Backend language | Go | **Locked** |
| 6 | Frontend stack | Tabler (Bootstrap 5) + Go templates + HTMX + SSE | **Recommended** |
| 7 | Deployment topology | Frontend + core monolith + channel gateway (2 binaries, 1 repo) | **Locked** |
| 8 | Domain services | NOT split (shared transaction boundary) | **Locked** |
| 9 | Job queue | Postgres-backed (River-style) v1; NATS JetStream at scale; no Kafka | **Recommended** |
| 10 | Stock authority | Postgres, atomic conditional decrement; no Redis-authoritative stock | **Recommended** |
| 11 | Stock commit (burst) | FCFS at checkout completion; no pre-checkout hold; atomic commit | **Locked** |
| 12 | Multi-tenancy | Shared schema + RLS + strict access layer; isolation tiers later | **Recommended** |
| 13 | Data layer | PG (SOR) + Redis (cache/locks/limits/timers) + pgvector later | **Recommended** |
| 14 | Payments (v1) | Manual: txn ID + screenshot → Management confirmation loop | **Locked** |
| 15 | Courier (v1) | Manual: tenant books pickup; Delivery role updates status/tracking | **Locked** |
| 16 | Approvals | Management sign-off default; auto-approve tenant-configurable (fulfillment only) | **Locked** |
| 17 | Staff one-tap | Telegram inline buttons / email signed links → same transition API | **Locked (approved)** |
| 18 | Escalation | v1 notify (Telegram/email) → v1.5 inbox → v1.6 unified inbox; templates + custom rules | **Locked** |
| 19 | Bargaining | Tenant-configurable: on/off, ranges, floor-refusal; floor enforced in code | **Locked** |
| 20 | Catalog as KB | Specs (JSONB/category templates) + FAQ; "never guess" rule; forced-schema import | **Locked** |
| 21 | Agent identity | Tenant-configurable disclosure/naming; safe Bangla default copy | **Locked** |
| 22 | Credits | 1 credit = 1 AI reply (+multipliers); boosters; 80/100% + pace alerts; never abandon mid-flow | **Proposed** |
| 23 | Package tiers | 2+ tiers; pricing/packages owned by management; eng = gating + metering | **Locked (ownership)** |
| 24 | Debounce | Platform-admin setting only (not tenant-configurable) | **Locked** |
| 25 | Model | DeepSeek V4.1 Flash primary; gateway + backup model; multi-key pool (2→6) | **Pending validation (v0 spike)** |
| 26 | Voice/ASR | v1.3; Bangla ASR quality to be tested beforehand | **Locked (timing)** |
| 27 | Onboarding | Platform-side only; no tenants until prod deploy + 2 tiers | **Locked** |
| 28 | Backups | pgBackRest/WAL→offsite; replica + manual-promote runbook; RPO ≤5m / RTO ≤1h | **Recommended** |
| 29 | Object storage | Onidel SG primary (if VPS co-located) + offsite copy at different provider; 3-2-1 | **Recommended** |
| 30 | Messaging fee model | BYO creds default; pooled premium tier; unofficial automation excluded | **Locked (direction)** |

---

## 3. Scope ledger

| Version | Contents | Status |
|---|---|---|
| **v0 (spikes)** | Agent spike (3 tools); Meta app review start; pgBackRest + restore drill | Added this audit |
| **v1** | Messenger; inventory+KB+CSV; sales/status/returns flows; manual verification + one-tap; manual delivery; notifications; roles; tenant + platform dashboards; metering; simulator; **shadow phase** | Specced, scope risk flagged |
| **v1.3** | Voice-note ASR | Locked |
| **v1.5** | Staff inbox (takeover/handback, SLA) | Locked |
| **v1.6** | Unified multi-channel inbox + assignment | Locked |
| **v2** | WhatsApp; follow-ups; analytics depth; visual flow builder; API integrations (select tiers) | Locked |
| **v3** | Self-serve onboarding; IG/Telegram; marketplace; multi-region; isolation tiers; public API; BYO model keys | Directional |
| **Backlog** | Wholesale/bulk buyer flow; WhatsApp staff notifications; email-template polish; bulk-import refinements | Named, unsequenced |

---

## 4. Coverage check — what's in vs missing

| Domain | Covered | Where | Remaining gap |
|---|---|---|---|
| Market & wedge | ✅ | §1–2, COMPETITORS.md | Zero merchant interviews yet; voice-share audit pending |
| Competition | ✅ | COMPETITORS.md | Teardowns not performed; prices partially ⚠️ |
| Product capabilities | ✅ | §4.1–4.13 | Burst auto-trigger definition missing (see P1-6) |
| Flows | ✅ | §5 A–D | Window-mechanism branch unresolved (P0-2) |
| Payments/COD | ✅ | §4.5, §8.3 | Multi-account DeepSeek policy unverified (P1-5) |
| Roles & RBAC | ✅ | §3, §7 | Sub-account caps per tier (management) |
| Burst mechanics | ✅ | §4.13, §8.2 | Load numbers are placeholders until synthetic test |
| SLAs | ✅ draft | §8.7 | Latency measurement definition added ✅; numbers to ratify |
| Architecture | ✅ | §10 | — |
| Backups/HA/DR | ✅ | §10 | Runbooks list missing (P1-4) |
| Frontend | ✅ | §10 | — |
| Model & language | ✅ | §11 | Validation pending (v0 spike) |
| Compliance & policy | Partially | §12 | Window specifics need verification; minimum disclosure policy undefined |
| QA/evals | ✅ | §4.12, §15 | Tooling scoped to v1 admin; owner unstaffed |
| Governance | **Missing** | — | Kill criteria (P1-3); tenant agreement/liability (P0-adjacent) |
| Ops runbooks | **Missing** | — | Listed in P1-4 |
| GTM | Out of dev scope | — | Management/marketing owns |

---

## 5. Issues found

### P0 — resolve before writing build code

**P0-1 · Team size & timeline unratified (open §16-5).**
v1 spans ~14 subsystems (gateway, core, orchestrator, agent runtime, tool layer, ledger, orders, verification queue, notifications/bots, tenant dashboard, platform dashboard, metering/credits, simulator, backups). For 1–2 engineers this is 6–12 months realistically. **Action:** management answers §16-5; engineering prepares an explicit **v1 slip-list** (candidates: analytics view subset, credits automation → manual invoicing initially, waitlist → simple queue, campaign auto-trigger → manual toggle only) so scope flexes instead of the timeline.

**P0-2 · Messaging-window vs. async verification — the flagship flow's open hole.**
Flow A step 7 requires delivering "payment confirmed, order placed" possibly hours/days after the customer's last message. If the channel window has closed, the send may be impossible without tags/templates. The doc *notes* windows (§12) but no mechanism exists. **Options to decide:**
  (a) **Re-engagement nudge**: when management confirms and the window is closed, the system can't send — instead it arms a "pending news" that fires the moment the customer next messages (common pattern; zero policy risk);
  (b) **Verify tag rights**: check (in v0, against current Meta policy) whether a payment-confirmation message qualifies under any tag on Messenger/IG;
  (c) **Expectation-shifting**: agent tells the customer at checkout: "management confirms within office hours; reply *ok* anytime to get your status" — making re-engagement the designed norm rather than the fallback.
  Recommendation: (a)+(c) together; (b) only as an optimization. **Requires a v0 documentation pass on current Meta policies.**

**P0-3 · Market validation hasn't started.**
Zero real merchant conversations, stock-sheet samples, or voice-share measurements exist. The spike program (spike + simulator + shadow phase) is the right vehicle — but it must begin *before* heavy build to calibrate v1. **Action:** during v0, secure 1–2 friendly merchants for the shadow phase and sample 200 real DMs (anonymized) for voice/image/Banglish share and top-question clusters.

### P1 — resolve during build

**P1-1 · Latency definition vs debounce (found + fixed in doc ✅).** §8.7 now defines: latency measured from message receipt, debounce counts toward it, batch clock starts at the batch's last message. Numbers ratify after synthetic test.

**P1-2 · Doc-structure drift (found + fixed ✅):** §4.13/§4.12 were out of order; §8.7 was misplaced between §8.2 and §8.3; the "conversation state split" bullet had drifted into the Backups section; the architecture diagram still advertised NATS/Redis-Streams as the v1 queue; Flow A said "stock reserved" against the burst rule; risks table lacked 6 new risks; roadmap lacked v0 spikes + shadow phase. All corrected in CONCEPT v0.3.

**P1-3 · Kill criteria undefined.** Management owns pricing, but the pilot needs pre-agreed success/kill numbers so engineering knows what "working" means. Proposed defaults for ratification: *8-week pilot fails if **< 3 active tenants** or **AI resolution rate < 50%** or **oversells > 0** or **return-rate unchanged after dispatch-hardening** or **median first-reply > 30s in burst**.*

**P1-4 · Ops runbooks missing.** Write before first tenant: DB failover (manual promote), Meta/channel outage, model-provider outage + failover, backup restore, burst-throttle activation, viral-incident (screenshot crisis) playbook.

**P1-5 · DeepSeek multi-account/key policy unverified.** The 2–6 key pool assumes provider terms permit multiple accounts/keys per organization. Verify in v0; if not, alternatives: enterprise quota request, or single key + capacity planning.

**P1-6 · Burst auto-trigger undefined.** "Auto-triggered" burst mode needs a concrete signal (messages/min threshold? queue depth? tenant manual toggle only in v1?). Recommend: v1 = manual toggle only; auto-detection in v2 with analytics data.

**P1-7 · Minimum disclosure policy.** Identity is tenant-configurable, but the platform likely needs a floor (e.g., must not affirmatively claim to be human when directly asked). One policy line + default copy.

**P1-8 · Tenant agreement & liability.** Agent actions (wrong price honored, bad promises) need a contract framework: agent acts for the tenant; platform caps via tool layer; dispute path. Business/legal owner required — engineering provides the cap taxonomy.

### P2 — hygiene / deferred

- Split the growing CONCEPT.md into `SPEC-*.md` files when build starts (ARCH / DATA / API / OPS).
- Verify LazyChat local pricing (⚠️ competitor-reported).
- Trim duplicated burst text across §1/§2/§8.2/§4.13 on next pass.
- Sub-account caps per tier (management).
- Receipt format & order-ID scheme (open, low-stakes — defaults can ship).

---

## 6. Validation verdicts (by axis)

| Axis | Verdict | Confidence | Note |
|---|---|---|---|
| Market & wedge | Sound; contested but differentiated | Medium | Needs design-partner data; wedge claim must be demonstrated |
| Product & flows | Coherent; one hole | Medium | P0-2 window; verification-loop throughput under burst is the design's stress point |
| Architecture | Unusually well-fitted | High | Go + PG queue + atomic commits + gateway split + cheap ops — all consistent at this scale |
| Ops (small team, VPS) | Feasible with discipline | Medium | Self-managed PG + Onidel = doable *with* drill culture; without it, fragile |
| Scope & delivery | **Weakest axis** | Low–Medium | P0-1 gates everything |
| Competition | Defensible if burst+back-office demos land | Medium | LazyChat (channels/price) and Omnistra (thesis) closest; SORS bolt-on risk |

**Overall:** proceed to v0 spikes **and** simultaneously resolve P0-1/P0-2. Do not start the v1 build before both.

---

## 7. Revisit-on-revenue ledger (pilot-adequate now → production later)

| Now (pilot-adequate) | Upgrade when revenue arrives |
|---|---|
| Onidel + VPS at one provider, offsite copy elsewhere | Multi-provider mix, cross-region replication |
| Manual DB failover (runbook) | Patroni/managed-PG evaluation |
| docker-compose, 2 binaries | k8s or managed containers if ops burden grows |
| 2-key model pool | 3–6 keys, multi-provider gateway policies |
| Analytics inside OLTP Postgres | Read replica → warehouse as event volume grows |
| Single region (SG) | Region choice per tenant SLA; data-residency tier |
| Manual invoicing for credits | Automated billing/dunning (management scope) |

---

## 8. Recommended next actions (ordered)

> Historical (pre-§10): superseded by §10's recalibrated plan and BUILD-PLAN Sprint 1.

1. **Management:** ratify team & timeline (§16-5), package tiers, kill criteria (P1-3).
2. **Engineering v0:** agent spike; Meta app verification start; pgBackRest + restore drill; DeepSeek key-policy check; Meta window-policy documentation pass (P0-2).
3. **Market v0:** 1–2 shadow-phase merchants secured; 200-DM sample audit (voice/image/Banglish share; top questions; stock-sheet reality check).
4. **Competitive:** LazyChat + Omnistra teardowns (COMPETITORS.md action list).
5. **Then:** data-model draft (next artifact), ops runbooks, v1 build plan with the slip-list pre-agreed.

## 9. Artifact map

| File | Role | State |
|---|---|---|
| `CONCEPT.md` | Master concept & decisions — single source of truth | v0.3, audited |
| `COMPETITORS.md` | Landscape, gaps, watchlist | v0.1 |
| `AUDIT.md` | This report | v1.0 |
| ~~Next: `DATA-MODEL.md`~~ | Schema draft (tenants, catalog, ledger, orders, payments, conversations, events) | Never created — superseded by `BUILD-PLAN.md` §6 + `migrations/` |
| Later: `OPS.md` / `SPEC-*.md` | Runbooks / build specs | Deferred |

---

### Sign-off checklist — "ready to build v1"

- [x] §16-5 team & timeline ratified — resolved by §10 P0-1 (1 human dev + AI agents; sprint of ~1–2 focused days)
- [ ] Kill criteria ratified (P1-3)
- [ ] v0 spike executed; model choice confirmed or gateway fallback activated
- [ ] Meta window mechanism decided (P0-2) after policy pass — recommendation settled in §10 (pending-news + expectation setting + SMS fallback); the policy pass is still open (§12 A2-7)
- [ ] Shadow-phase merchants secured (P0-3) — consciously deferred by founder decision (§10)
- [ ] DeepSeek key policy verified (P1-5)
- [ ] First restore drill passed (RTO measured)
- [ ] v1 slip-list pre-agreed with management

---

## 10. Resolution addendum (same-day, Oct 2026)

**P0-1 — resolved & recalibrated.** Dev model confirmed: **1 human dev + AI coding agents** (Claude/opencode-class tooling — "fully AI-agent-driven"), first working iteration targeted at **~1–2 focused days** of human time, continuous refinement after. Recalibrated implications:

- AI agents multiply throughput on scaffolding, boilerplate, CRUD, tests, adapters — and this doc set (decisions, ledger, specs) is unusually agent-executable raw material. The 6–12 engineer-month estimate no longer applies as written.
- What AI does **not** accelerate: **Meta App Review (calendar-bound)**, model/eval tuning loops (empirical), burst load testing (infra + iteration), field validation, and the human's review/verification of AI-written code — **the human is the verification bottleneck**, so the sprint must produce testable vertical slices, with the **simulator as the acceptance harness**.
- **Revised first-sprint scope (~1–2 days)**: vertical spine only — repo scaffold; channel gateway with **mock channel** (HMAC verify, dedupe, enqueue); core: job queue + orchestrator state machine + agent loop with 3–4 tools (`catalog.lookup`, `stock.check`, order draft/commit) [superseded: the sprint ships five tools — BUILD-PLAN §7.2]; minimal stock ledger + orders.
- **Explicitly deferred**: dashboards/UI (Tabler later), **real Meta integration** (App Review starts in parallel — it is calendar-bound, not work-bound), credits/billing, ASR, returns flow, notifications bots.
- **First acceptance criterion**: the synthetic burst test passes the §8.7 pass lines on the skeleton (100 parallel commits vs stock 20 → exactly 20 wins; webhook ACK p99; conversation snapshot correctness).

**P0-2 — recommendation confirmed + one addition.** Recommended package: (a) **pending-news store + re-engage** on the customer's next message (any inbound message reopens the window; the armed good-news fires instantly); (c) **checkout-time expectation setting** ("management confirms within office hours — message us 'status' anytime"). **Addition: SMS fallback** — the phone number is collected anyway for COD, and a local SMS gateway is a sanctioned, cheap channel for the confirmation when the chat window is closed. Note: Messenger's current standard window (up to 7 days) means the 2am→10am scenario is *safe on Messenger v1*; the safeguards matter for longer delays and for IG/WhatsApp (24h). WhatsApp **utility templates** are the later sanctioned path (chargeable under Oct 2026 rules). The unofficial "bypass" (account automation) remains excluded for the same existential reasons (§4.11) — the legitimate escape hatches make it unnecessary.

**P0-3 — deferred, accepted trade-off.** Market validation now follows the build as continuous refinement (founder decision). Residual note: two measurements cost hours, not days, and directly steer build choices — **one real stock sheet** (→ import UX design) and **~50 anonymized DMs** (→ voice-note share → ASR timing, persona set for the simulator). Recommended opportunistically; not a blocker.

**Updated status**: Gate 1 ✅ resolved (dev model recalibrated — see above) · Gate 2 ✅ recommendation settled, v1-safe defaults exist even before the policy pass · Gate 3 ⏸ consciously deferred. The v1 build can start on the vertical-spine scope; Meta App Review should be initiated in parallel immediately (calendar-bound).

---

## 11. Build-Plan Audit (`BUILD-PLAN.md` v1.0 — adversarial review)

**Verdict: executable — the strongest artifact in the repo.** Task cards + frozen interfaces + behavioral acceptance is the right shape for agent-driven development under one human reviewer. **Approved for execution** with the findings below.

**Applied during this audit (now in BUILD-PLAN.md):**
- **A1** — T13 amended to include **~5 image-SKU cases**: vision (customer photographs the post) is on the flagship path, so the sprint's only model-validation artifact must exercise it, not just text.
- **A2** — Cross-tenant isolation scenario is a **required** simulator scenario and in the Definition of Done (§3.7) — it was the top missing acceptance test in the first pass.

**Open findings (accepted risks / conditions):**
- **F1 — Verification math.** 1–2 human-days suffices to *generate* the sprint; verifying it is the bottleneck. Plan mitigates correctly (human reviews invariants in full — migrations, `order_commit` SQL, queue locking, RLS, state table, event schema — everything else sampled; behavior tests are the contract). Realistic elapsed: **2–3 days**. The pre-agreed cut list (§9) is the pressure valve, and it protects the right things (never cut: burst test, isolation, queue tests).
- **F2 — The sprint does not validate the model unless T13 runs in-window.** The product bets on DeepSeek V4.1 Flash tool-calling + Bangla quality; T13 (25 text + 5 image conversations) is the *only* measurement of that bet. If it slips out of the sprint week, it becomes a hard gate for all further v1 work. This replaces the original "v0 spike" from audit §5 — it *is* the spike.
- **F3 — Danger seams for AI-written Go** (concentrate review time here): sqlc + RLS session handling, `SKIP LOCKED` heartbeat/lock-recovery, advisory-lock serialization, the subprocess kill test (T12). Budget debugging hours for these four — this is where agent-written code classically breaks.
- **F4 — Pass lines are dev-VM numbers.** §8.7 targets met locally are provisional; re-run `burst` + `simulate` on the target VPS (Onidel SG) before any tenant. Ops track, not sprint.
- **F5 — What "sprint passed" will NOT mean** (write it down so nobody over-reads it later): real Meta webhook behavior and policy windows (mock only), Bangla quality at scale (T13 samples), retention/UX (no UI), shadow-phase acceptance (post-v1). The sprint proves the **spine**, not the product.
- **F6 — Dispatch discipline is the real risk, not generation speed.** Single-writer repo; one task per commit; no unlisted dependencies; ask-don't-invent. If the human review backlog exceeds one task, **pause dispatch rather than stack merges** — a queue of unreviewed agent code is how agent-driven projects rot.

**Cross-doc consistency**: CONCEPT v0.3 ↔ AUDIT §10 ↔ BUILD-PLAN v1.0 contain no contradictions (checked interface names, pass lines, scope boundaries, and the P0-2 safeguards which ship as `pending_news`/T10).

**Updated sign-off**: BUILD-PLAN ✅ approved for execution. Remaining pre-build items: initiate Meta App Review (calendar), T13 scheduling commitment (F2), ops-track VPS re-validation (F4).

---

## 12. Audit #2 — repo & doc-state audit (post GitHub setup, Oct 2026)

**Context.** Since §11: the project moved to GitHub (`wari-sul/orphis`, renamed → **`wari-sul/orhis-agent-v2-backend`**, first commit `97f69e4`); docs relocated to `docs/`; the agent dispatch layer was added (`AGENTS.md` canonical + `CLAUDE.md` import); predecessor repos marked obsolete in AGENTS.md; two vocabulary/architecture threads resolved in docs (frontend deployment model; gateway = "integration engine" alias).

**Findings & dispositions:**
- **A2-1 — `.gitignore` bug (fixed).** Pattern `.env.*` silently excluded `.env.example` — the exact file T1 must create. Added `!.env.example` negation.
- **A2-2 — T1 card stale (fixed).** The card still ordered `git init` + initial commit; both already happened (repo initialized, remote `origin` configured, `97f69e4`). Card now reads "on top of the existing git repo — do NOT re-init".
- **A2-3 — Layout tree root mislabeled (fixed).** §5 said `orphis/`; now names the real repo root with a "= working directory" note.
- **A2-4 — Uncommitted doc edits (fixed).** CONCEPT changes made after the initial push (frontend-deployment clarification; gateway/IE alias) are committed alongside this audit — repo/local parity restored.
- **A2-5 — Predecessor repos (resolved).** `wari-sul/orphis-ai-agent` + `wari-sul/orphis-web` archived Oct 2026 (`isArchived: true`) — reversible anytime (Settings → Unarchive, or API `-F archived=false`). AGENTS.md additionally warns agents off them.
- **A2-6 — `CLAUDE.md` import (resolved).** Verified Oct 2026 in the first Claude Code session — `AGENTS.md` loaded correctly via the `@AGENTS.md` import.
- **A2-7 — Standing pre-build gates unchanged.** Meta App Review initiation, T13 scheduling, P0-2 policy pass — calendar items, none moved (§10).
- **A2-8 — Instance-count clarity (noted).** Sprint has three binaries: `gateway` + `core` (the two deployed instance types) and `sim` — a **dev-time tool, never deployed**. Single answer to the "how many instances" question.
- **Version stamps:** CONCEPT → v0.4, BUILD-PLAN → v1.1, both cross-referencing this audit set.

**Verdict:** doc set and repo are consistent after this pass. No new contradictions across CONCEPT v0.4 / BUILD-PLAN v1.1 / AUDIT / FRONTEND / AGENTS / README. Open items are external or user-call — not document defects.

---

## 13. Audit #3 — T2 materialization readiness & audit-trail accuracy (Oct 2026)

**Scope & method.** Committed state only. The session began at `0d0c510` (spec only); mid-session the build agent committed T2 locally as **`81c1e8a`** (not pushed; `origin/main` = `0d0c510`) and the human directed the audit to cover it — so §6 was checked against CONCEPT *and* against the DDL it became. [Reviewer note: 81c1e8a reached origin/main via a docs push; CI run 38653041885 green, including the postgres service container and the drift check.] T2 touched no docs (`git diff 0d0c510 81c1e8a -- docs AGENTS.md` is empty), so BUILD-PLAN line refs below hold for both commits. **Late update:** while this section was being written, `d520257` (docs, 3 lines in place in BUILD-PLAN §6, so the line refs still hold) landed, resolving most of A3-7 and T2 Q1–Q3. Findings below are marked against it. All runtime evidence: a `git archive` of `81c1e8a` run with Go 1.27.2 against an **isolated, fresh `postgres:16` container** (own name/port; the dev compose stack was not touched). Earlier audit sections were treated as claims, not evidence.

### 13.1 Verified as stated

- **§7.3 state list = 15 distinct names** (10 main path + 5 branch), extracted mechanically from BUILD-PLAN:139–140. No committed file or commit message claims 14 or 15 — the "14" came from the T2 agent's plan (its PR note concedes a miscount). `0001` CHECK lists exactly these 15; `TestStateNameIsFrozen` asserts the count.
- **T2 PR-note claims reproduced:** `go vet` + `go test` green on a fresh cluster (9 integration tests + layout test). Fault injection "no `SET ROLE`" → exactly the 4 named failures; "no RLS on `jobs`" → `TestTenantIsolation` fails. `sqlc generate` (1.31.1 image) → no drift, including no new files. `go build` under default `-mod=readonly` + `go mod verify` OK. App pool: `session_user=orphis current_user=orphis_app rolsuper=false rolbypassrls=false`.
- **`goose_db_version`**: no RLS, ACL owner-only, `has_table_privilege('orphis_app', …, 'SELECT') = f`.
- **§6:102 nullif rationale is correct**: literal cast with the setting never set → `unrecognized configuration parameter "app.tenant_id"`; after a tx-local set ends the raw value is `''` → `invalid input syntax for type uuid: ""`; nullif form → 0 rows.
- **AUDIT §12**: A2-1 (`!.env.example` present, file tracked), A2-2, A2-3, A2-4, A2-6 (this session loaded AGENTS.md through the CLAUDE.md import), A2-8 hold. Repo `wari-sul/orhis-agent-v2-backend` is private, default `main`; CI green on both pushed commits (`6d85786`, `0d0c510`); Go 1.27.2 toolchain exists.

### 13.2 Findings

**A3-1 · P0 · Order-commit timing contradicts CONCEPT — and T2's DDL has already picked a side.**
- *Claim:* BUILD-PLAN §7.3 (139) and T9 (183) place `order_committed` **after** `awaiting_verification` (stock committed after human payment verification). CONCEPT ledger #11 (*Locked*, §2 above) and CONCEPT §8.2 (222) commit burst-mode stock **at checkout completion** — "first commit wins", with "short payment/approval TTLs … failed or expired payments release stock". CONCEPT Flow A step 7 (171) is itself ambiguous ("on Management confirmation: `order.create` … atomic commit at completion in burst mode").
- *Evidence:* `migrations/0001_init.sql:177` — `payment_verifications.order_id uuid NOT NULL` + FK to `orders`: a verification cannot exist without an order. T10 (187) creates `payment_verifications` "on prepay/COD-deposit route", which in §7.3 order precedes `order_committed` → impossible under the shipped schema. Not flagged in the T2 PR note.
- *Why it matters:* the sprint is a flash-sale scenario and the BD default is COD + prepaid delivery charge, so most simulated orders pass through verification. Verify-then-commit makes FCFS depend on staff verification speed, and customers pay a delivery charge for items that may sell out before verification — the failure the wedge exists to prevent. Following "CONCEPT wins" forces the T8/T9 agent to reorder a frozen sequence; following frozen §7.3 forces a DDL change. Either way it must invent.
- *Fix (human decision before T8 dispatch):* adopt CONCEPT #11 for burst — `… checkout_collect → order_committed → payment_route → awaiting_verification → confirmed` (names unchanged, order changed); order created awaiting payment; an expiry path that releases stock (sprint stub acceptable). Record in §7.3, fix Flow A step 7 wording. If verify-first is chosen instead: `payment_verifications` needs `conversation_id` and nullable `order_id`.

**A3-2 · P1 · The "RLS fails closed" proof is vacuous on 8 of 15 tables, and future tables fail open by default.**
- *Claim:* `TestRLSFailsClosedWithoutTenant` asserts 0 visible rows, but after seeding `customers, conversations, messages, jobs, orders, order_items, payment_verifications, pending_news` are empty — 0 holds with or without RLS. `TestTenantIsolation` adds data only to customers/conversations/orders/jobs.
- *Evidence:* fault injection FI-3 — RLS removed from `messages, order_items, payment_verifications, pending_news` (confirmed `relrowsecurity = f`): **all 9 tests still pass**. Separately, `0001:242` grants full DML on *future* tables to `orphis_app`; a probe table created afterwards without RLS was immediately readable by `orphis_app` across both tenants with no tenant set. The table list (`store_test.go:29–33`) is hard-coded, so a T3+ migration that forgets RLS is caught by nothing.
- *Why:* DoD §3.7 isolation is on the never-cut list; today part of it is asserted by absence of data.
- *Fix:* (a) seed ≥1 row in every tenant table (owner connection) before asserting 0; (b) add a catalog-driven test — every relation in `public` except `goose_db_version` has `relrowsecurity AND relforcerowsecurity` and ≥1 policy, and that set equals `tenantTables` (new tables then force a test update).

**A3-3 · P1 · Concurrent first migrations on a fresh cluster fail — CI breaks once a second package uses `storetest` (T3).**
- *Claim:* the `IF NOT EXISTS … CREATE ROLE` guard (`0001:16–22`) is check-then-act inside goose's migration transaction; concurrent migrations in different databases all pass the check and the losers fail on `pg_authid`.
- *Evidence:* role absent (CI's state — fresh service container each run), 4 concurrent test binaries × 5 rounds → **3 of 4 failed every round**: `partial migration error … duplicate key value violates unique constraint "pg_authid_rolname_index" (SQLSTATE 23505)`. Green today only because `internal/store` is the sole DB package and runs sequentially; `go test ./...` runs package binaries in parallel. Dev machines mask it (role persists in the `pgdata` volume).
- *Fix (verified — 5 rounds × 4 concurrent → 20/20 pass; full suite green):* add `EXCEPTION WHEN duplicate_object OR unique_violation THEN NULL;` to the DO block. Land it before or with T3.

**A3-4 · P1 · The SECURITY DEFINER path (T3/T4) is underspecified exactly where Postgres defaults are unsafe.**
- *Evidence (probe):* a new function is executable by an unrelated role by default (`has_function_privilege(other_role, …) = t`, PUBLIC grant); a function created by the migration connection is owned by `orphis` with `rolsuper = t`. §6:104 says "EXECUTE granted only to orphis_app" (requires an explicit `REVOKE … FROM PUBLIC`, not stated) and "owned by the owner role" (in dev, every definer function runs as superuser).
- *Why:* these functions are the only cross-tenant path; a defect there is cluster compromise, not a tenant leak.
- *Fix (spec, before T3):* `REVOKE ALL ON FUNCTION … FROM PUBLIC` per function plus `ALTER DEFAULT PRIVILEGES REVOKE EXECUTE ON FUNCTIONS FROM PUBLIC`; `SET search_path = pg_catalog, public`; prefer a dedicated `NOLOGIN NOSUPERUSER BYPASSRLS` owner (e.g. `orphis_system`) granted only on `jobs`/`channel_accounts`; return ids/`tenant_id` only. The T2 PR note already commits to REVOKE-from-PUBLIC — make it spec, not memory.

**A3-5 · P1 · "Every query tenant-scoped — no exceptions" is contradicted twice; needs a ruling.**
- *Evidence:* AGENTS.md hard rules + BUILD-PLAN §4.6 ("`tenant_id` in every query … No exceptions") vs (i) §6:104's cross-tenant SECURITY DEFINER functions — an explicit exception; (ii) T2's sqlc queries (`internal/store/queries/catalog.sql`: `SELECT * FROM products ORDER BY title`, `… WHERE sku = $1`) carry no `tenant_id` predicate and rely on RLS alone. Without the role switch (owner/admin connections, or a reset — probe: `DISCARD ALL` returns the session to `orphis`; `RESET ALL` does not), `GetVariantBySKU('TEE-BLK-M')` matches both tenants' rows and `:one` returns an arbitrary one (by construction: both tenants seed that SKU; superuser bypasses RLS).
- *Why:* T3 agents re-read AGENTS.md; a literal agent either refuses the definer path or patches around it. The fence is self-described as "not a vault" (PR Q2), so RLS-only queries have no second layer.
- *Fix:* amend AGENTS.md/§4.6 → "every query runs under `WithTenant` (RLS); the only cross-tenant access is the named SECURITY DEFINER functions of §6". Human to decide whether sqlc queries also take an explicit `tenant_id` (recommended for natural-key lookups and writes — free defence in depth; `(tenant_id, sku)` index exists). Add to ops notes: never front the app pool with a pooler whose reset query is `DISCARD ALL`.

**A3-6 · P1 · `order_commit`'s frozen request lets the LLM supply the price and the idempotency key.**
- *Evidence:* §7.2 (134) request `{idempotency_key, …, price_snapshot}` with invariant "price from snapshot, never from LLM text"; §7.3 (142) "The LLM proposes phrasing and tool calls". If the model proposes `order_commit`, `price_snapshot` *is* LLM text (CONCEPT §8.4 injection: "give 90% discount"), and a model-minted idempotency key changes per retry, defeating DoD §3.5.
- *Fix (before T7/T8; frozen contract → human approval):* the orchestrator invokes `order_commit`, not the model; `price_snapshot` is read from `conversations.state` (written when the catalog/quote tool returned); `idempotency_key` is derived server-side (e.g. `conversation_id:version` at checkout completion). Strip both fields from the LLM-visible schema or validate them against server state.

**A3-7 · P1 · §6 RLS prose contradicts the decided access model; T2 acceptance is ambiguous.**
- *Evidence:* §6:80 still reads "policy against `current_setting('app.tenant_id')::uuid`" (the erroring form above) and "Test harness sets it **per connection**". Probe: a session-level `set_config(…, false)` persists into every later transaction on that connection, and a later tx-local set reverts *to it* on commit (not to empty) — per-connection setting is a cross-tenant leak on a pool. T2 acceptance (156) "returns 0 rows / errors" permits either behaviour; §6:102 decided 0 rows. Implementation is correct (`internal/store/store.go:45`, `is_local = true`); T2 PR Q1 raised the same point.
- *Fix (doc only):* §6:80 → nullif form + "set transaction-locally via `store.WithTenant` (`set_config(…, true)`), never per connection"; T2 acceptance → "returns 0 rows".
- *Status at `d520257`:* §6:80 **fixed** (nullif form, forced RLS, "per transaction via `WithTenant`"). **Still open:** T2 acceptance (156) still says "returns 0 rows / errors".

**A3-8 · P2 · Spec gaps now decided by the agent — ratify or amend.**
- No CHECK on `orders.fulfillment_state/payment_state/payment_method`, `jobs.status`, `channel_accounts.channel` (disclosed in the PR note). CONCEPT §4.3 does define the order-track vocabulary — add the CHECKs with T8. Note `store_test.go:232` uses `'pending'` for both, which is in neither CONCEPT track; don't let it become de facto.
- CONCEPT §8.3 "txn-ID uniqueness per tenant" not materialized — add partial `unique(tenant_id, txn_id)` with T10.
- Dedupe scoping: `jobs.dedupe_key` is globally unique while `messages` dedupes per `(channel_account_id, channel_msg_id)`, and the frozen §7.1 example `wa:msg:<id>` carries a WhatsApp prefix in a mock/Messenger sprint. Specify the format (e.g. `<channel>:<channel_account_id>:msg:<id>`) before T4/T5.
- §7.1 `type` enum lacks `message.out` (consumed in T4); `staff.action` payload (T10) is undefined. Define both in T5.
- Waitlist has no storage. `conversations.state` is fine — say so, or an agent invents a table.
- `tenant_settings` is one mutable row and `conversations` has no config-version column, vs CONCEPT §15 "immutable version; live conversations pin to a version". Acceptable for the sprint; record as known debt on a frozen table.
- `orders` has no customer-name column though `checkout_collect`/`order_commit.contact` collect a name — column or `address` jsonb?

**A3-9 · P2 · State-machine edges for T6/T9/T11.**
- §3.2 (31) terminal states "confirmed / sold_out+waitlist / escalated" are not frozen names and omit `closed_timeout`. Define the terminal set `{confirmed, closed_soldout, escalated, closed_timeout}` for the report.
- Flow B (T9) has no state: after `confirmed`, does a new message open a new conversation or stay in `confirmed`? The DDL has no uniqueness on open conversations per customer, so both are possible — decide before T6. Intent `whose_status` (142) looks like a typo.
- `checkout_collect` is both a state and a tool; T12 "kill at `checkout_collect`" should say "in state".

**A3-10 · P2 · CI drift check misses new generated files.** `ci.yml:33` `make sqlc && git diff --exit-code` — `git diff` ignores untracked files (demonstrated: an untracked `new_query.sql.go` → exit 0). Fix: `make sqlc && test -z "$(git status --porcelain)"`.

**A3-11 · P2 · T13 image cases contradict a non-goal and the frozen contract.** §2 (21) non-goal "vision/image SKU lookup (text SKU only)"; §7.2 `catalog_lookup.query_type` is `"sku"|"text"`; §5 fixtures have no `product_posts/`; yet T13 (199) requires ~5 image-SKU cases (AUDIT §11 A1). Fix: state that image cases go through provider vision → extracted SKU → `catalog_lookup{query_type:"sku"}` (no contract change), or amend the non-goal. Decide before T7.

**A3-12 · P2 · Audit-trail and cross-doc accuracy.**
- **A2-5 repo names are wrong.** §12 says `orhis-ai-agent` + `orhis-web` were archived; `gh repo view` → those names do not exist. The real repos are `wari-sul/orphis-ai-agent` and `wari-sul/orphis-web` — both `isArchived: true`, private (AGENTS.md has them right). Status verified; names need correcting.
- **§11 and §12 "no contradictions" verdicts were inaccurate** — A3-1, A3-9, A3-11 and the tool drift below predate them.
- Tool count: §5 (65) "4 sprint tools" vs §7.2/T8 (179) five; §10 "3–4 tools". Naming: CONCEPT §9 dotted (`catalog.lookup`, `order.create`, `human.escalate`) vs BUILD-PLAN snake case — snake is the right frozen choice (function-calling names disallow `.`); add a one-line mapping.
- BUILD-PLAN changed substantively in `0d0c510` (access model) without a version bump (still v1.1).
- AGENTS.md and README "Status: pre-build" are stale after T1/T2; AGENTS.md's command list and the §5 Makefile comment lack `make seed` / `make sqlc` (and T14's `make demo`).
- This file's header (v1.0, "audits CONCEPT v0.3"), §8 next actions, §9 artifact map (`DATA-MODEL.md` "to create" — never created, superseded by BUILD-PLAN §6) and the sign-off checklist (all unchecked though §10 resolved P0-1) are stale — mark §1–§9 "historical (pre-§10)".
- §10's P0-2 **SMS fallback** is not reflected in CONCEPT (no "SMS" anywhere in it), though CONCEPT wins on conflicts.
- CONCEPT §13 risk "Overselling → Reservations + TTL" omits the burst no-hold rule (§8.2).
- COMPETITORS §4 gap 9 ("no p95 targets, no oversell tolerance") is stale since CONCEPT §8.7.
- FRONTEND §3 "13-screen inventory (§2)" — the §2 table has 14 rows. FRONTEND §3b "no CDN" vs CONCEPT §10 "served by nginx/CDN in front" — reconcile.
- BUILD-PLAN §2 promises a static admin token; §11 and `.env.example` have no variable for it, while DoD §3.8 requires `.env.example` complete.
- T2 PR note's indirect-dependency list omits `go.uber.org/multierr v1.11.0`. Every other reproducible claim checked out.

### 13.3 T2 PR questions — disposition
- **Q1** (§6:80 wording): agree → A3-7; done in `d520257` except the T2 acceptance line.
- **Q2** (fence, not vault): agree; `d520257` adds the `GRANT orphis_app TO <owner>` note. Still add "no `DISCARD ALL` pooler" (A3-5). Production login role remains an ops item.
- **Q3** (`goose_db_version`): verified unreachable by `orphis_app`; the `d520257` carve-out wording matches the verified state. A separate schema adds nothing.
- Note: `d520257` leaves A3-4 untouched (§6:104 still lacks `REVOKE … FROM PUBLIC` and a non-superuser definer owner) and again changes BUILD-PLAN without a version bump (A3-12).
- **Q4** (Docker in CI): fine; adopt the porcelain check (A3-10).

### 13.4 Top 3
1. **A3-1 (P0)** — commit-before vs after verification: CONCEPT #11 vs §7.3/T9/T10, already baked into DDL (`payment_verifications.order_id NOT NULL`). Human decision before T8.
2. **A3-2 (P1)** — isolation proof vacuous on 8 empty tables (FI-3: RLS stripped from 4 tables, suite green) + default privileges make future RLS-less tables app-readable.
3. **A3-3 (P1)** — `CREATE ROLE` race: deterministic CI failure once a second package uses `storetest` (T3); one-line fix verified.

### 13.5 Could NOT verify
- CI for `81c1e8a` (not pushed) — reproduced locally only (same image, same commands, fresh cluster). [Reviewer note: 81c1e8a reached origin/main via a docs push; CI run 38653041885 green, including the postgres service container and the drift check.]
- `make up` from a clean clone, and the PR note's dev-DB results (`make migrate`/`make seed` ×2, counts on the dev volume) — the dev stack was deliberately left untouched; seed counts confirmed only via tests on the isolated cluster.
- Production access model (non-superuser owner, `GRANT orphis_app TO <owner>`, FORCE RLS on owner-run seeds) — not exercised.
- Origin of the "14" count beyond the PR note's statement; the earlier dpkg-conffile error (in no committed doc).
- Human vs agent authorship of docs commits — all `wari-sul`; only T1/T2 carry a Co-Authored-By trailer.
- External facts restated in the docs: DeepSeek V4.1 Flash / `deepseek-flash` id, capabilities, key policy; Meta window lengths and Oct 2026 WhatsApp pricing; competitor prices; Tabler stars, Email-template and ApexCharts licensing; Onidel storage terms.

---

## 14. Audit #4 — independent workflow review of T2 (reviewer-run, Oct 2026)

**Method & scale.** A second, fully independent review of `81c1e8a` run as a multi-agent workflow: five dimensions (migrations, store, tests, CI/repo, spec), **every finding adversarially verified by a separate agent** before acceptance. 33 agents, 614 tool calls, ~29 min. Result: 28 findings → **26 confirmed, 2 needs-human, 0 false positives**; ~90 discrete claims verified as correct. Runtime evidence gathered against the live dev cluster and read-only catalog queries.

### 14.1 Convergence with §13 (derived independently by both passes — treat as settled)

| §13 finding | Workflow finding(s) | Sev |
|---|---|---|
| A3-1 order-commit timing vs `payment_verifications.order_id NOT NULL` | #1 (migrations), #2 (spec) | P1 |
| A3-2 RLS proof vacuous on 8 empty tables | #3 | P1 |
| A3-3 `CREATE ROLE` check-then-act race | #4, #16 | P1 |
| A3-5 queries rely on RLS alone vs "no exceptions" | needs-human #2 | P2 |
| A3-7 T2 acceptance "0 rows / errors" residue | #26 | nit |
| A3-8 `'pending'` vocabulary + missing state CHECKs | #8, #12, #17, needs-human #1 | P2 |
| A3-10 drift check misses untracked files | #6, #7 | P2 |
| A3-12 `go.uber.org/multierr` omitted from PR note | #25 | nit |

The workflow also independently observed the shared-worktree hazard (#21, #24): HEAD moved mid-review, and `81c1e8a` reached `origin/main` via a docs push — corroborating the reviewer's own disclosure and the `517a5c9` pre-push rule.

The A3-1 verifier added a decisive note: per AGENTS.md, **CONCEPT wins on conflicts**, and CONCEPT §4.3 (payment track on an *existing* order) plus locked decision #11 mean the shipped DDL already sits on the authoritative side — §7.3/T9/T10 are the stale artifacts.

### 14.2 New findings (absent from §13) — dispositions

- **N1 · P2 · the suite is coupled to a superuser DSN.** Three tests hard-depend on `DATABASE_URL` being superuser/BYPASSRLS, and `seed.go`'s claimed seed-under-forced-RLS path is never exercised — with a non-superuser owner the suite fails. §13.5 listed prod role setup as "could not verify"; this identifies it as a concrete defect. → **Fix in R1.**
- **N2 · P2 · `make test` can report green from the Go test cache** (observed: `(cached)`, 0.216 s wall). Acceptance evidence must never be a cache hit. → **Fix in R1:** `go test -count=1`.
- **N3 · nit · role attributes are never enforced on a pre-existing role.** The guard creates `orphis_app` only if absent; an existing role with LOGIN/SUPERUSER/BYPASSRLS is silently accepted (roles are cluster-wide, migrations are per-DB). → **Fix in R1:** unconditional `ALTER ROLE orphis_app NOLOGIN NOSUPERUSER NOBYPASSRLS;`.
- **N4 · nit · `0002` grants nothing explicitly** — `jobs` / `jobs_id_seq` access depends entirely on `0001`'s `ALTER DEFAULT PRIVILEGES`, which only covers objects created afterwards *by the same role*. → **Fix in R1:** explicit grants in `0002`.
- **N5 · nit · `sim seed` resolves the fixture relative to CWD**, so it only works from the repo root. → **Fix in R1.**
- **N6 · nit · `TestAppPoolIsFenced` does not assert `session_user=orphis`** — it selects and logs it; the PR note claimed an assertion. → **Fix in R1.**
- **N7 · nit · idempotency snapshot omits `pg_default_acl`, role attributes, functions/triggers.** → **Fix in R1.**
- **N8 · nit · CI double-runs on same-repo PR branches** (`on: push` + `on: pull_request` unfiltered) — pre-existing from T1. → **Fix in R1 or accept.**
- **N9 · nit · additive constraints beyond §6** (`orders unique(tenant_id, order_no)`, `variants price/sale_price >= 0`, `order_items qty > 0 / unit_price >= 0`, `payment_verifications amount >= 0`) — good hardening, but spec and DDL must agree. → **Back-document into §6 in R1.**
- **N10 · nit · the `goose_db_version` carve-out works partly by ordering luck** — default privileges would otherwise grant DML on all future public tables. → **Make explicit in R1** (revoke from `orphis_app`, record why).
- **N11 · nit · `storetest.NewDB` requires CREATEDB**, undocumented. → **Document in R1.**

### 14.3 Verdict

Two independent passes, zero false positives, identical top finding. **T2's core security properties hold**: RLS enabled *and* forced on all 15 tenant tables, nullif semantics verified correct against both failure modes, the app pool genuinely fenced (`current_user=orphis_app`, `rolsuper=f`, `rolbypassrls=f`), composite FKs blocking cross-tenant links even for the superuser owner, and no sqlc drift. The defects are in **proof strength** (vacuous tests, cache-green, superuser coupling) and **hardening** (role attributes, explicit grants) — not in shipped behavior. All fit inside R1's existing scope.

### 14.4 Blocking

A3-1 is the only item requiring a human ruling. Both passes, the shipped DDL, and the AGENTS.md conflict rule converge on **Option A**.

---

## 15. Addendum — Messenger messaging window (Oct 2026)

Append-only; earlier findings are not reworded. Resolves the T19 prerequisite in `BUILD-PLAN.md` §8b ("verify against current Meta terms and correct CONCEPT").

- **Finding:** `CONCEPT.md` §12 said Messenger's standard window is "up to 7 days", and AUDIT §10 (P0-2) concluded the 2am→10am confirmation scenario was therefore "safe on Messenger v1". Against Meta's Messenger Platform policy (developers.facebook.com, Oct 2026) both are wrong for an automated agent: the standard window is **24 h** from the customer's last action; the 7-day window is the `HUMAN_AGENT` tag (manual human replies only; bots prohibited; App Review + Business Verification) or the first reply after a Click-to-Messenger ad.
- **Consequence:** the P0-2 safeguards — pending-news re-engagement, checkout expectation-setting, SMS fallback (`CONCEPT.md` §4.8) — apply to Messenger from the first real deployment, not only to Instagram/WhatsApp. A merchant who confirms the next morning is usually outside the window.
- **Resolution:** `CONCEPT.md` v0.8 §12 corrected; `BUILD-PLAN.md` T19 card updated. No frozen interface touched.
- **Not independently confirmed (re-verify at T19 start):** the retirement of the `POST_PURCHASE_UPDATE` / `ACCOUNT_UPDATE` / `CONFIRMED_EVENT_UPDATE` tags (reported effective 2026-04-27), and the details of the `UTILITY` template path, one-time notification and marketing opt-in.

---

## 16. Addendum — architecture and plan review (Nov 2026)

Append-only; earlier findings are not reworded. A read-only review of the shipped code (`main` at `5d92ff7`) against CONCEPT v0.10 and BUILD-PLAN v1.8, run as two independent passes (a code-vs-spec trace and a strategy review), with every finding below re-checked by hand. It drives BUILD-PLAN v1.9.

**Verdict:** the infrastructure holds — the Postgres jobs queue (claim via SKIP LOCKED, enqueue in the business transaction), the gateway/core split, the RLS model with SECURITY DEFINER functions as the only cross-tenant path, the state machine owning commerce state, `order_commit` kept away from the model, per-conversation config pinning. Nothing structural changes. The risk is in the conversation path, core concurrency and pilot operations.

### 16.1 Findings

| Id | Sev | Finding (evidence) | Disposition |
|---|---|---|---|
| F1 | P1 | The agent sees only the batch-closing message, no history: `internal/orchestrator/turn.go:92` passes one `RoleUser` message although `agent.Runner.Run` accepts a history. Fragmented customer messages (normal on Messenger) lose context. | T25 (5) |
| F2 | P1 | Intent is classified on the batch-closing message only (`flow.go:102`); earlier batch members are rolled back with the snooze and run later, possibly after a commit and in a new conversation. Same as issue #66. | T25 (1)(2) |
| F3 | P1 | An affirm at `checkout_collect` commits whenever `commitReady` holds (`flow.go:119`, `flow.go:561`), whatever question it answered. `commitReady` checks only that quote, contact and one price snapshot exist. Same as issue #67. | T25 (3) |
| F4 | P2 | No NFC normalisation before tokenising (`intent.go` `tokenize`); canonically equivalent Bangla misses keywords. Fails safe today. Issue #65. | T25 (4) |
| F5 | P1 | Core runs one `message.in` consumer with `BatchSize` 1 (`cmd/core/main.go:166`, `internal/queue/queue.go:137`); every conversation waits behind each provider call, which also runs inside the outcome transaction holding a pooled connection and the conversation row lock. Incompatible with T11's 300 concurrent customers. | T26 |
| F6 | P2 | Guardrail digit containment joins all digit runs of a source (`internal/agent/guardrail.go:61`), so a claim can match across two numbers. Issue #42. | already in T20 |
| F7 | P2 | A provider error after its one retry fails the job; it is retried to `MaxAttempts` and dead-lettered with no reply to the customer. | T26 (3) |
| F8 | P1 (pilot) | Nobody is told when a conversation is escalated or an order awaits payment verification; the staff inbox is v1.5. | T27 (1) |
| F9 | P2 (pilot) | Four Prometheus metrics exist (`internal/obs/metrics.go`), none for queue depth/age, dead letters, provider errors/latency, tokens, guardrail trips or window-blocked sends. | T27 (2) |
| F10 | P1 (pilot) | No backup or restore drill exists (CONCEPT §10 plan only); BUILD-PLAN §6's open item (the app pool can `RESET ROLE`) is still open. | T27 (3)(4) |
| F11 | P3 | A claimed job holds a ~7 min run lease from start (`queue.go:531`), so a crashed worker's job waits that long to be reclaimed. Issue #9. | T26 (4) if needed, else stays #9 |
| F12 | P3 | Conversation lock key is the 32-bit `hashtext(conversation_id)` (`conv.go:244`); collisions cause spurious snoozes at scale, never incorrect results. | follow-up #70 |
| F13 | P3 | `order_commit` enqueues `order.followup` jobs nothing consumes (`internal/tools/order.go:254`). | already in T10 |

### 16.2 Plan

- **Sequence (v1.9):** T10 → T25 → T20 → T26 → T11 → T12 → T23 → T19 phase B → T22 → T13 → T27. T11/T12 move ahead of new features so they serve as the end-to-end regression and load harness for the cards after them. T19 phase B stays late: it is calendar-bound on the Meta app, which should be started now.
- **T24 deferred:** a member-discount and profile design without one merchant's input is premature; T20's `phone_e164` keeps the join key it needs.
- **Before pilot, not carded yet:** model-proposed intent for non-commit intents (the model emits a structured intent proposal; code validates it against the current state and the machine applies or refuses), keeping commit keyword- and machine-only so an error costs a lost sale, never a wrong order. Decide after T11 shows where the keyword lists fail.
- **Issue #64 stays backlog** (variant-match specificity, SKU substring match, Bangla digits in attrs): each case fails safe to an LLM turn; its digit item reuses T20's normaliser once that lands.
- **Process notes (no rule change in this addendum):** design/docs PRs and simulator fixtures could run as lanes parallel to the single code writer, since neither touches the §10 full-review set; task cards could carry guarantees and acceptance only, with mechanism in package `doc.go` files. Both are for the human to decide.
