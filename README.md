# LongMorse-EPUB

External public **EPUB** Source plugin (`manifest.id: "epub"`) for [LongMorse](https://github.com/LongMorse/LongMorse).

See [docs/designs/longmorse-epub.md](docs/designs/longmorse-epub.md) for the complete architecture, two-phase roadmap, extraction-ready `web/epub/` module boundary, and deployment details.

## Overview

- **Phase 1 (Zero-Egress Local + Bundled Samples):** Runs isolated on `longmorse_internal` with zero outbound network access, providing browser-side local `.epub` file imports (`parseLocalFile`) plus 1–2 embedded public-domain sample `.epub` books (`browse` + `/v1/content/*` `parseStream`).
- **Phase 2 (Allowlisted Public Feeds, Search & Disk Cache):** Adds operator-allowlisted public ebook feeds (`opds2` OPDS 2.0 JSON with nested groups, RFC 6570 scoped search templates, and facets, plus `gutenberg-opds` and `atom-rss` — defaulting to Project Gutenberg's OPDS 2.0 feed at `https://www.gutenberg.org/opds/`, or customized via `EPUB_FEEDS_FILE` with `deploy/examples/feeds.json`), short `1h` feed caching with sequential OPDS 2.0 startup root-warming, per-host `429`/`503` backoff cooldowns, structured `stdout` JSON logs, a partitioned backup-safe bounded LRU `.epub` disk cache (`0644` atomic writes under `:rw,U,Z`), and the companion `longmorse-epub-probe` CLI tool.
- **Extraction-Ready TypeScript Parser (`web/epub/`):** Isolated EPUB parser supporting EPUB 3 `nav.xhtml` and EPUB 2 `toc.ncx` navigation, Standard Ebooks semantic XHTML conventions (and planned general EPUB fallbacks), zero LongMorse core imports, and thin Web Worker wiring (`web/worker.ts`).

## Sample & Test Fixture Directories

- **`samples/`:** Place 1–2 small public-domain `.epub` files here to bundle into the Go binary (`//go:embed`) as built-in browseable samples for Phase 1.
- **`testdata/epubs/`:** Place test-only `.epub` fixtures here (covering both EPUB 3 `nav.xhtml` and EPUB 2 `toc.ncx` structures) for parser unit and integration tests without embedding them into the production binary.
