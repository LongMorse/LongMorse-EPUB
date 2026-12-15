# Implementation & Engineering Plans

| Document | Purpose | When to Read |
| :--- | :--- | :--- |
| [Phase 1: Local Import & Bundled Sample EPUBs](./phase-1-local-and-samples.md) | Implementation plan for Milestone 1–5 of Phase 1 (scaffolding & `Containerfile`, standalone `web/epub/` ZIP/OPF/ToC/XHTML parser, thin `web/worker.ts` adapter, zero-egress Go server plugin, offline/`longmorse-tck`/compose verification) plus post-Phase 1 plugin help (`GET /v1/help`) follow-up | Before writing Phase 1 Go or TypeScript code |

*(Phase 2 plan for operator-allowlisted public RSS/Atom feed browsing and feed/EPUB disk caching will be added after Phase 1 verification. Plugin help integration via `GET /v1/help` waits on `LongMorse` core implementing `docs/designs/help-and-documentation.md`.)*
