# Implementation & Engineering Plans

| Document | Purpose | When to Read |
| :--- | :--- | :--- |
| [Phase 1: Local Import & Bundled Sample EPUBs](./phase-1-local-and-samples.md) | Implementation plan for Milestone 1–5 of Phase 1 (scaffolding & `Containerfile`, standalone `web/epub/` ZIP/OPF/ToC/XHTML parser, thin `web/worker.ts` adapter, zero-egress Go server plugin, offline/`longmorse-tck`/compose verification) plus post-Phase 1 plugin help (`GET /v1/help`) follow-up | Implemented (`6c133e2`); reference for Phase 1 baselines |
| [Phase 2: Allowlisted Public Feeds, Search, Cache & Core Pagination](./phase-2-feeds-and-cache.md) | Implementation plan for Milestone 0 (`LongMorse` core Sources UI `nextCursor` / **Load more** co-requirement) and Milestones 1–6 (`internal/config`, `internal/upstream` SSRF protections, `internal/limiter`, `internal/feeds` Gutenberg OPDS + generic Atom/RSS, `internal/cache`, server routes, `Containerfile`, and verification) | Before implementing Phase 2 |

*(Plugin help integration via `GET /v1/help` waits on `LongMorse` core implementing `docs/designs/help-and-documentation.md`.)*
