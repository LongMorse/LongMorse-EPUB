# Design Documents

| Document | Purpose | When to Read |
| :--- | :--- | :--- |
| [LongMorse-EPUB Technical Design](./longmorse-epub.md) | Two-phase public EPUB plugin architecture: zero-egress Phase 1 (local `.epub` import + bundled sample EPUBs, standalone TypeScript `web/epub/` parser supporting EPUB 3 `nav.xhtml` + EPUB 2 `toc.ncx` fallback) and Phase 2 (allowlisted public RSS/Atom browsing including Standard Ebooks New Releases & Project Gutenberg, short feed TTL + `no-cache` refresh, bounded LRU `.epub` cache) | Start here to understand the overall design, goals, non-goals, and module boundaries |
