# LongMorse-EPUB

External public **EPUB** Source plugin (`manifest.id: "epub"`) for [LongMorse](https://github.com/LongMorse/LongMorse).

See [docs/designs/longmorse-epub.md](docs/designs/longmorse-epub.md) for the complete architecture, two-phase roadmap, extraction-ready `web/epub/` module boundary, and deployment details.

## Overview

- **Phase 1 (Zero-Egress Local + Bundled Samples):** Runs isolated on `longmorse_internal` with zero outbound network access, providing browser-side local `.epub` file imports (`parseLocalFile`) plus 1–2 embedded public-domain sample `.epub` books (`browse` + `/v1/content/*` `parseStream`).
- **Phase 2 (Allowlisted Public Feeds, Search & Disk Cache):** Adds operator-allowlisted public ebook feeds (defaulting to Project Gutenberg's open OPDS/Atom Popular and Latest feeds plus search and `nextCursor` pagination, with generic Atom/RSS feeds configurable via `EPUB_FEEDS_FILE` and Standard Ebooks supported via local import), short `1h` feed caching with conditional `Cache-Control: no-cache` refresh, and a shared backup-safe bounded LRU `.epub` disk cache (`0644` atomic writes under `:rw,U,Z`).
- **Extraction-Ready TypeScript Parser (`web/epub/`):** Isolated EPUB parser supporting EPUB 3 `nav.xhtml` and EPUB 2 `toc.ncx` navigation, Standard Ebooks semantic XHTML conventions (and planned general EPUB fallbacks), zero LongMorse core imports, and thin Web Worker wiring (`web/worker.ts`).

## Sample & Test Fixture Directories

- **`samples/`:** Place 1–2 small public-domain `.epub` files here to bundle into the Go binary (`//go:embed`) as built-in browseable samples for Phase 1.
- **`testdata/epubs/`:** Place test-only `.epub` fixtures here (covering both EPUB 3 `nav.xhtml` and EPUB 2 `toc.ncx` structures) for parser unit and integration tests without embedding them into the production binary.
