# FRONTEND — Tabler Capability Map for Orphis

> v0.1 · Oct 2026 · Companion to `CONCEPT.md` §4/§7/§10. Purpose: what the chosen template (Tabler) gives us, what we reuse, what we customize, what we build custom — mapped screen-by-screen to the product.
> Method: site/search verification Oct 2026 (search-engine level — **do a hands-on pass in the cloned repo when the UI phase starts**; some detail is yet to be verified, marked ○).

---

## 1. Tabler inventory (verified highlights)

- Bootstrap 5 HTML/CSS/JS · **MIT** · ~42k stars · actively maintained · no framework dependency.
- **Built-in appearance customizer** — theme + layout picker ("The page and its navigation, in one pick"), choices saved in-browser. We inherit a theming hook almost free.
- **Layouts**: vertical (default), horizontal, condensed, fluid, fluid-vertical (+ layout variants pages).
- **Pages verified**: Dashboard(s) with widget blocks (Traffic summary, Locations, Development activity, Most visited pages, Social media traffic, Tasks, **Invoices** list widget), **Chat**, **Invoice** (real invoice layout, "INV/001/15"), **Account Settings** (My Account / Profile Details / Business Profile / Email / Password / Public Profile), **Wizard**, Widgets, Users, Activity, Gallery, Search results, Pricing cards, License, error pages, auth pages.
- **Dark theme** (data-bs-theme) — free requirement.
- **Ecosystem**: Tabler Icons (5,000+ `ti ti-*`, MIT) · Illustrations (empty states) · **Email templates** (shipped with v1.0) · Avatars · Flags.
- Charts: ApexCharts-powered examples — **dual-license caution for large commercial entities**; easily swapped for an MIT chart library if ever relevant.

## 2. Screen-by-screen mapping

| Orphis screen (ref) | Tabler base | Customize | Build custom |
|---|---|---|---|
| Staff auth (v1) | Auth/sign-in pages | Branding, Bangla copy | — |
| Dashboard shell / nav (§7 roles) | Layout variants + customizer | Brand palette via CSS vars; Bangla font stack | Module nav: Catalog · Orders · Verifications · Agent · Analytics · Settings |
| **Live/Today** (§4.9 view 1) | Dashboard layout + status widgets | Real-time blocks, burst-mode banner | SSE live counters component |
| **Catalog** (§4.2) | Tables + Forms pages | Bangla-label columns | **Specs/KB editor** (JSONB, category templates) — custom |
| **CSV import** (§4.2) | **Wizard** page pattern | Error-report styling | Column-mapper + forced-schema validation UI — custom |
| **Orders list + detail** (§4.3) | Tables + **Invoice page** | Two-track status chips; approval actions | State timeline; receipt = Invoice restyled (Bangla) |
| **Verification queue** (§4.5) | List/cards + dropdown patterns | One-tap action buttons (mirror Telegram) | SSE real-time queue updates — custom-lite |
| **Agent configuration** (§4.4/§6) | **Settings** page + Forms (+ **Wizard** for guided setup) | Tone/language/payment/negotiation fields; Bangla copy | **Config versioning UI** (draft → simulate → publish, diff, rollback) — custom, core differentiator tooling (§15) |
| **Analytics** (§4.9) | Dashboards + charts | Metric set, Bangla labels; credit-usage widget | **Campaign report view**; knowledge-gaps list — custom views from stock components |
| Staff & roles (§7) | Settings/Users pages + tables | Role-matrix table | Invite/role forms — mostly stock |
| Platform admin (§4.12) | Same layouts; tables; switches for gates | Tier badges, feature-gate toggles | **Agent-quality tooling** (replay viewer, flag/annotate, eval export) — custom (v1 commitment) |
| **Staff inbox (v1.5)** (§4.6) | **Chat page** (two-pane) | Assignment, notes, canned responses | Takeover/handback wiring to orchestrator; channel tabs (v1.6) — custom logic on stock layout |
| Weekly digest & notifications (§4.8) | **Email templates** (v1.0 ecosystem) | Bangla copy, metrics table | Data wiring only |
| Empty states / errors | Illustrations + error pages | Bangla copy | — |

## 3. Design phase (when UI work starts — post-sprint)

- **Stack ≠ design quality.** Tabler is plain HTML/CSS — full visual freedom via CSS custom properties, custom components on top. No build step = the fastest generate→preview→iterate loop for an LLM-driven design session.
- Suggested flow: **2–3 concept screens against real-ish data** (from live/sim output — this makes design decisions concrete) → human picks a direction → apply across the 14-row screen inventory (§2) → Bangla typography pass (§5).
- Design priorities specific to this product: Bangla typography quality · merchant trust cues around order/verification states · density/legibility of queue tables on 1366px merchant laptops.
- The SPA escape hatch stays open (per CONCEPT §10): if component-ecosystem needs later outweigh ops simplicity, the decision point is this phase — not now.

## 3b. Customization plan

- **Theming**: brand palette via Tabler's CSS custom properties; font stack = Bangla font (Noto Sans Bengali / Hind Siliguri) with Inter fallback for Latin/numerals — test metrics inside Tabler components once (buttons/tables/dense rows).
- **Integration**: Go templates + HTMX — one base layout + per-screen partials; **SSE** for Live/Queue/Inbox views; no SPA, no npm pipeline.
- **Assets vendored** in-repo (no third-party CDN links such as jsDelivr/unpkg); served by our own nginx/CDN in front, per CONCEPT §10. Icons as inline-SVG subset (smaller payload) or webfont.
- **Currency/format**: Tk formatting helpers in templates; `lang="bn"` with per-string handling (Bangla labels are on us — Tabler ships English only).

## 4. What Tabler does NOT give us (live in the build backlog)

1. Specs/KB editor (JSONB + category templates)
2. Config versioning (diff/rollback/simulate-before-publish)
3. Real-time components (SSE live views)
4. Campaign report + knowledge-gap analytics views
5. Agent-quality replay/annotate tooling (Chat page is only the *base* for v1.5 inbox)
6. Receipt PDF generation (Go side; Invoice page is a layout base only)
7. Bangla copy — all strings ours (default plus tenant overrides eventually)

## 5. Pre-adoption verification (UI phase, one afternoon)

- ○ Chat page feature depth vs inbox needs (assignment/notes) — snippet-verified only.
- ○ Condensed/fluid layouts on 1366px laptops (common merchant hardware) for wide queue tables.
- ○ ApexCharts license decision (or swap chart lib) before ship.
- ○ Bangla font metrics test page inside Tabler components.
