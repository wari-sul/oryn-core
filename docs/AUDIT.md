# Orphis — Project Audit & Validation Report

> v1.0 · Oct 2026 · Audits `CONCEPT.md` (v0.3) and `COMPETITORS.md` (v0.1)
> Method: full re-read + cross-reference of every section + adversarial review against the founder's decisions and the grill sessions. Structural doc errors were fixed during this audit and are marked ✅; unresolved items remain listed.

---

## 1. Verdict summary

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
| Next: `DATA-MODEL.md` | Schema draft (tenants, catalog, ledger, orders, payments, conversations, events) | To create |
| Later: `OPS.md` / `SPEC-*.md` | Runbooks / build specs | Deferred |

---

### Sign-off checklist — "ready to build v1"

- [ ] §16-5 team & timeline ratified
- [ ] Kill criteria ratified (P1-3)
- [ ] v0 spike executed; model choice confirmed or gateway fallback activated
- [ ] Meta window mechanism decided (P0-2) after policy pass
- [ ] Shadow-phase merchants secured (P0-3)
- [ ] DeepSeek key policy verified (P1-5)
- [ ] First restore drill passed (RTO measured)
- [ ] v1 slip-list pre-agreed with management

---

## 10. Resolution addendum (same-day, Oct 2026)

**P0-1 — resolved & recalibrated.** Dev model confirmed: **1 human dev + AI coding agents** (Claude/opencode-class tooling — "fully AI-agent-driven"), first working iteration targeted at **~1–2 focused days** of human time, continuous refinement after. Recalibrated implications:

- AI agents multiply throughput on scaffolding, boilerplate, CRUD, tests, adapters — and this doc set (decisions, ledger, specs) is unusually agent-executable raw material. The 6–12 engineer-month estimate no longer applies as written.
- What AI does **not** accelerate: **Meta App Review (calendar-bound)**, model/eval tuning loops (empirical), burst load testing (infra + iteration), field validation, and the human's review/verification of AI-written code — **the human is the verification bottleneck**, so the sprint must produce testable vertical slices, with the **simulator as the acceptance harness**.
- **Revised first-sprint scope (~1–2 days)**: vertical spine only — repo scaffold; channel gateway with **mock channel** (HMAC verify, dedupe, enqueue); core: job queue + orchestrator state machine + agent loop with 3–4 tools (`catalog.lookup`, `stock.check`, order draft/commit); minimal stock ledger + orders.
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
- **A2-5 — Predecessor repos (resolved).** `orhis-ai-agent` + `orhis-web` archived Oct 2026 (`isArchived: true`) — reversible anytime (Settings → Unarchive, or API `-F archived=false`). AGENTS.md additionally warns agents off them.
- **A2-6 — `CLAUDE.md` import unverified (open — verify at first run).** Confirm the `@AGENTS.md` import resolves in the first Claude Code session; fallback: symlink `CLAUDE.md → AGENTS.md`.
- **A2-7 — Standing pre-build gates unchanged.** Meta App Review initiation, T13 scheduling, P0-2 policy pass — calendar items, none moved (§10).
- **A2-8 — Instance-count clarity (noted).** Sprint has three binaries: `gateway` + `core` (the two deployed instance types) and `sim` — a **dev-time tool, never deployed**. Single answer to the "how many instances" question.
- **Version stamps:** CONCEPT → v0.4, BUILD-PLAN → v1.1, both cross-referencing this audit set.

**Verdict:** doc set and repo are consistent after this pass. No new contradictions across CONCEPT v0.4 / BUILD-PLAN v1.1 / AUDIT / FRONTEND / AGENTS / README. Open items are external or user-call — not document defects.
