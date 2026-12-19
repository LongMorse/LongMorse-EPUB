# Generic OPDS 2.0 Feed Reader, Scoped Search & Facets

* **Author:** Michael K Johnson
* **Status:** Proposed (Target: Closed Beta)
* **Date:** 2026-12-19
* **Companion Core Design:** [Plugin Contract v1: Scoped Search, Facets & Adaptive Sources UI (`plugin-scoped-search-and-facets.md` in `LongMorse`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/plugin-scoped-search-and-facets.md)

--------------------------------------------------------------------------------

## Overview

`LongMorse-EPUB` reads public EPUB catalogs via hardcoded Project Gutenberg OPDS 1.2 XML (`gutenberg-opds`) and flat Atom/RSS feeds (`atom-rss`) configured through `EPUB_FEEDS_FILE` JSON or `internal/config.DefaultFeeds()`. This design adds a generic OPDS 2.0 (JSON) feed reader (`format: "opds2"`) alongside existing formats, adds structured `log/slog` JSON logging and per-host throttling cooldowns, and ships a standalone companion probe/validation CLI (`longmorse-epub-probe`).

It pairs with [Plugin Contract v1: Scoped Search, Facets & Adaptive Sources UI (`plugin-scoped-search-and-facets.md` in `LongMorse`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/plugin-scoped-search-and-facets.md), which lands first in `LongMorse` (`server core`, `longmorse-tck`, and `client core`) so strict Contract v1 schemas and client filter UI controls accept `BrowseResponse.facets` and scoped `search` before `LongMorse-EPUB` emits them.

## The Problem

Public-domain ebook catalogs are migrating to OPDS 2.0 JSON, and `LongMorse-EPUB` plus `client core`'s Sources drawer lack OPDS 2.0 JSON parsing, scoped search parameters, and facet refinement:

1. **Missing OPDS 2.0 protocol support:** Real OPDS 2.0 catalogs commonly rely on nested `groups` (both inline previews and `links[rel=self]` sub-collections), multi-level `navigation` trees, paginated `publications`, RFC 6570 search templates (for example, `{?query,title,author}`), `application/json` content types on sub-feeds (whereas `upstream/client.go` sends an XML-only `Accept` header and discards post-redirect `FinalURL`), and dynamic post-query facets (for example, `Sort By`, `Top Subjects`, or `Language`) absent from root feeds.
2. **Contract rigidity & unscoped search UI:** `contracts/schemas/BrowseResponse.schema.json` enforces `"additionalProperties": false`, blocking new `facets` or `search` metadata until `LongMorse` Core updates first. Meanwhile, the Sources drawer only issues flat queries (`GET /v1/search?q=...` routed in `web/src/ui/app.ts` and `web/src/core/storage.ts`), `parseSearchQuery` rejects all other parameters with HTTP `400`, and both shipped `gutenberg-opds` feeds share one underlying search endpoint.
3. **SSRF risk vs. cache lock contention & restart loops on ephemeral tokens:** Passing arbitrary upstream sub-collection or facet URLs through client browse IDs opens SSRF probes. Writing high-frequency OPDS 2.0 browse pages and larger item indexes under `cache.Cache`'s single global mutex stalls concurrent EPUB streaming, and an ephemeral RAM token cache left unbridged across restarts turns disk-cached browse pages into immediate `410` loops.
4. **Operator configuration blind spots:** Operators configuring `EPUB_FEEDS_FILE` lack a tool that checks feed format and OPDS version while discovering CDN redirect hosts for `allowedHosts`, and `deploy/examples/feeds.json` lacks automated drift checks against `internal/config.DefaultFeeds()`.
5. **Zero observability & passive upstream throttling:** `LongMorse-EPUB` currently emits only three `log.Printf` lines in `main.go`. SSRF/allowlist blocks, upstream `429`/`503` throttling, local rate-limit rejections, and token cache evictions produce no structured logs and no upstream backoff cooldown.

## Goals

* Parse generic `format: "opds2"` JSON feeds (`groups`, nested `navigation`, paginated `publications`, `links[rel=next]`, `facets`, and query-restricted RFC 6570 search templates) alongside `gutenberg-opds` and `atom-rss`.
* Preserve backward-compatible `{ "feeds": [...] }` `EPUB_FEEDS_FILE` configuration (`id`, `title`, `format`, `feedUrl`, `allowedHosts`, with zero static search hints) and `internal/config.DefaultFeeds()`, enforce `deploy/examples/feeds.json` parity in tests, and ship a separate `longmorse-epub-probe` CLI without weakening production `upstream.Client` allowlist invariants.
* Warm OPDS 2.0 root catalogs and search templates asynchronously at boot (`EPUB_ENABLE_FEEDS=true`) with bounded startup retries and zero blocking upstream I/O on `/v1/manifest`, `/v1/healthz`, or root `GET /v1/browse`, keeping cached root documents as the sole source of truth for search templates.
* Scope `internal/opds2` to OPDS 2.0 JSON decoding and RFC 6570 template expansion so it can be extracted into a standalone Go module later without major refactoring: it must not import `internal/upstream`, `internal/cache`, `internal/server`, `internal/config`, or `LongMorse`-specific browse/work types, while lightweight reuse of pure helpers remains allowed. Consolidate allowlist checks and `internal/feeds` adapter reuse in `internal/feeds`, and wire `format: "opds2"` into `/v1/content`.
* Keep `LongMorse-EPUB` database-free (no SQLite), partition `cache.Cache` locks by directory (`browse`, `items`, `epubs`) so normal operations are deadlock-free by construction (guarded continuously in `make test` by concurrent `go test -race` deadline tests), and resolve navigation tokens through a self-healing bounded RAM LRU backed by cached browse pages (`410 browse_token_expired` on eviction), keeping durable EPUB `workRef`/`workId` identities in `/cache/feeds/items`.
* Emit `stdout` `log/slog` JSON logs aligned with Core conventions: cooldown-throttled `ERROR` (`"alert": true`) on SSRF/allowlist blocks, `WARN` on rate-limit/semaphore/eviction/throttling events, and an active per-host `Retry-After` cooldown on upstream `429`/`503`.
* Roll out additive Plugin Contract v1 extensions (`BrowseResponse.facets`, dynamic `search` capabilities, dot-less `field_<name>` search query parameters, deduplicated root `search.scopes`, `longmorse-tck` checks, and `client core` query routing) before `LongMorse-EPUB` emits the new fields, keeping unscoped `GET /v1/search?q=...` functional for TCK and existing plugins.
* Deliver a two-row inline adaptive **Search** / **Filter** experience in the Sources drawer preserving typed input state across drawer redraws, disabling immediate facet selection while text edits remain unsubmitted, and surfacing active-filter summaries and `[Reset]` when collapsed.
* Keep all non-public test catalog URLs excluded from documentation, default configs, example files, and committed test fixtures.

## Non-Goals

* Private or authenticated OPDS feeds, patron logins, OAuth flows, or per-user upstream secrets (deferred to future work).
* Adding SQLite or persistent multi-user token storage to `LongMorse-EPUB`.
* Cross-feed federated search or merged pagination cursors across heterogeneous feeds.
* Adding a second `[Search]` submit button at the bottom of the expanded Filter panel, adding a `BrowseResponse.search.warmed` wire field, or upserting cached root search descriptors from search responses (all deferred unless future evidence justifies them).
* Allowlist-bypassing HTTP redirect modes inside production `upstream.Client` or `cmd/longmorse-epub`.
* Hot-reloading `EPUB_FEEDS_FILE` without container restart, cover image proxying, indirect/paid/DRM book acquisitions, client-side URL query composition over hypermedia facet links, or publishing any pre-release upstream catalog URL.

## Open Questions

* None currently open.

## Critical User Journeys (CUJs)

### CUJ 1: Operator probes, configures, and boots an OPDS 2.0 catalog

* **Given:** An operator prepares a custom `EPUB_FEEDS_FILE` JSON file adding an OPDS 2.0 catalog without manually inspecting redirect headers or JSON links.
* **When:** The operator runs `longmorse-epub-probe` against the catalog URL (or validates the feeds file) and starts the `longmorse-epub` container with `EPUB_ENABLE_FEEDS=true`.
* **Then:** The companion CLI reports post-redirect hosts needed for `allowedHosts` and confirms OPDS 2.0 support; at boot, `/v1/healthz` and `/v1/manifest` respond immediately while background boot warming checks `/cache` freshness, warms missing/stale OPDS 2.0 roots (with bounded retries on transient startup failures), and caches root `links[rel=search]` descriptors for `GET /v1/browse`.

### CUJ 2: User navigates OPDS 2.0 collections, survives restarts, and downloads an EPUB offline

* **Given:** `LongMorse-EPUB` serves a configured `opds2` feed alongside `Samples` and existing feeds, and cached browse pages may already exist on disk across restarts.
* **When:** A user opens the feed, drills through nested `groups` (both remote collections and inline root groups) and `navigation` folders, loads page 2 via `Load more`, and clicks **Add** or **Open** on a publication.
* **Then:** Disk-cached browse hits automatically re-hydrate `NavTokenLRU` (including O(1) lookups into `/cache/feeds/browse/<feedID>/n_<22hex>.dat.gz` for pre-restart non-search browse tabs, revalidating stale cached pages upstream via their persisted canonical URL) so navigation succeeds without `410` loops; each hop returns bounded nodes, preserves `nextCursor`, resolves open-access EPUBs through partitioned cache writes in `feeds/items` without stalling concurrent downloads, and shows **Open** offline via `workId` matching.

### CUJ 3: User runs scoped search, refines via dynamic facets, and avoids lost field edits

* **Given:** A user enters an OPDS 2.0 feed (or chooses between two distinct searchable scopes at plugin root).
* **When:** The user opens **Filter**, enters an `Author` field (or filters without top-row `q`), presses the single **Search** button, inspects returned **Refine results** `<select>` controls (`Sort By`, `Language`, `Subjects`), collapses **Filter**, later edits `Title` without pressing **Search** yet, and attempts to change a facet `<select>`.
* **Then:** `client core` routes the query (even when `q` is empty and only `field_*` params are set) to `/v1/search` and populates dynamic server facets alongside an active count (`[Filter (2)]`) and summary (`[Reset]`) when collapsed; while `Title` has unsubmitted edits, **Refine results** disables until the user presses **Search**, preventing silent loss of typed text.

### CUJ 4: Graceful recovery when an ephemeral navigation token is unavailable

* **Given:** A user clicks an uncached sub-collection or RAM-only search facet/cursor after RAM eviction or container restart, or clicks an inline group whose non-root cached parent page was evicted.
* **When:** The user taps **Load more**, a sub-folder, or a facet backed by the missing token.
* **Then:** `LongMorse-EPUB` returns HTTP `410 Gone` (`browse_token_expired`) without breaking downloaded offline books in `Library`, and `client core` prompts the user with a one-tap return to the feed root.

### CUJ 5: Operator triages SSRF blocks vs. upstream capacity saturation and throttling cooldowns

* **Given:** Production `stdout` JSON logs from `longmorse-epub` feed into host log monitoring and alerting.
* **When:** A crawl encounters an allowlist redirect mismatch to a new CDN host, an SSRF link-local/private IP dial attempt, an upstream `429`/`503` response, or local rate-limit / semaphore / early LRU eviction saturation.
* **Then:** SSRF and allowlist blocks emit cooldown-throttled `ERROR` logs (`"alert": true`) with stage, reason, host, IP class, and request correlation (never leaking query secrets); local rate limits, semaphore timeouts, early LRU evictions, and upstream `429`/`503` emit `WARN` logs, and an active per-host `Retry-After` cooldown protects healthy sibling feeds and serves stale cache when available.

### CUJ 6: Staged rollout compatibility, TCK search, and deduplicated root scopes

* **Given:** `LongMorse` Core updates Contract v1 and `longmorse-tck` before `LongMorse-EPUB` enables `facets` and scoped `search`, and default configuration ships two OPDS 1.2 feeds (`gutenberg-popular` and `gutenberg-latest`).
* **When:** Older Core/TCK versions talk to pre-flag plugins, `longmorse-tck` runs `GET /v1/search?q=test`, or a user opens the default `EPUB Books` root in `client core`'s Sources drawer.
* **Then:** Unscoped `GET /v1/search?q=test` succeeds without error, older strict schemas never reject unknown properties mid-rollout, and root `BrowseResponse.search.scopes` collapses the duplicate OPDS 1.2 search target into one root scope so no redundant `Feed:` selector renders unless two distinct searchable feeds are configured.

--------------------------------------------------------------------------------

## Technical Plan (Architecture)

### System & Data-Flow Overview

```text
+-----------------------------------------------------------------------+
| client core PWA                                                       |
|  drawer_nav.ts <-> source_browse_controls.ts <-> app.ts + storage.ts  |
|                            | GET /plugins/epub/api/{browse,search}    |
+----------------------------+------------------------------------------+
                             v
+-----------------------------------------------------------------------+
| longmorse-core (:8080)                                                |
|  internal/pluginproxy/proxy.go (forwards RawQuery, StatusCode,        |
|  Retry-After, 2 MiB metadata cap, X-LongMorse-User-Id/Role/Language)  |
+----------------------------+------------------------------------------+
                             v  internal: true network
+-----------------------------------------------------------------------+
| longmorse-epub (server only)                                          |
|  server/server.go + feeds_handler.go + content_handler.go             |
|   |--- boot_warm.go (sequential + bounded retries for OPDS 2 roots)   |
|   |--- host cooldown map (429/503 Retry-After + 1-probe recovery)     |
|   |--- cache.NavTokenLRU (RAM LRU, auto-rehydrated on GetBrowse hits) |
|   |--- cache.Cache (partitioned locks: browse / items / epubs)        |
|   |--- internal/feeds (adapter: opds2 + gutenberg-opds + atom-rss)    |
|   |       `--> internal/opds2 (separable JSON & RFC 6570 subset)     |
|   |--- internal/obs (stdout slog JSON + cooldown Alert/Warn)          |
|   `--> upstream.Client (strict allowlist + ssrfDialControl + BlockErr) |
+----------------------------+------------------------------------------+
                             |
                             v  allowlisted HTTPS (:443, non-private IPs)
                External OPDS 2.0 / OPDS 1.2 / Atom-RSS Hosts

+-----------------------------------------------------------------------+
| longmorse-epub-probe (separate companion CLI binary)                  |
|  probe <url> | validate-feeds <file>                                  |
|  own redirect-recording client (reuses upstream.IsBlockedIP +         |
|  internal/config + internal/opds2 + internal/feeds)                   |
+-----------------------------------------------------------------------+
```

---

### Core Contract Dependency (Lands First in `LongMorse`)

`LongMorse` Core owns `BrowseResponse.schema.json`, Go contract structs, `proxyMetadataRoute`, `longmorse-tck`, and `client core`'s two-row adaptive Sources UI, specified in [Plugin Contract v1: Scoped Search, Facets & Adaptive Sources UI (`plugin-scoped-search-and-facets.md` in `LongMorse`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/plugin-scoped-search-and-facets.md). `LongMorse-EPUB` relies on and emits this wire surface:

* **Unified `BrowseResponse.search` & `facets[]`:** At plugin root and inside entered `opds2`/`gutenberg-opds` collections, `LongMorse-EPUB` emits `{ supported: true, activeScope, scopes: [{ id, label, fields? }] }` plus any returned `facets: [{ title, options: [{ id, title, count?, active? }] }]` (where each `option.id` is an opaque browse token routed over existing `GET /v1/browse?node=<option.id>`). Inside `Samples` / `atom-rss` folders, when `EPUB_ENABLE_FEEDS=false`, or on searchless `opds2` feeds, `BrowseResponse.search` is omitted so `client core` falls back to `/v1/manifest` `capabilities.search: true`.
* **Dot-less `/v1/search` query contract:** `GET /v1/search?q=<text>&scope=<scopeId>&field_<name>=<value>&cursor=<cursor>`, supporting filter-only queries (`q == ""` with non-empty `field_<name>`, bounded to `<= 8` fields and `<= 256` UTF-8 runes per value) while preserving unscoped `GET /v1/search?q=test` for `longmorse-tck` and legacy clients.
* **Error & throttling headers:** Evicted or missing navigation tokens return HTTP `410 Gone` (`{"error":{"code":"browse_token_expired","message":...}}`); per-host throttling returns `429` (`rate_limited`) or `503` (`upstream_unavailable`) with `Retry-After` and English-only error messages forwarded verbatim by Core's `proxyMetadataRoute`.

---

### `LongMorse-EPUB` Architecture

#### 1. Separable OPDS 2.0 Package (`internal/opds2`)

Scope `internal/opds2` to OPDS 2.0 JSON decoding and query-restricted RFC 6570 template expansion so it can be extracted into a standalone Go module later without major refactoring: it must not import `internal/upstream`, `internal/cache`, `internal/server`, `internal/config`, or `LongMorse`-specific browse/work types, while lightweight reuse of pure helpers remains allowed. Keep URL allowlist validation consolidated in `internal/feeds`:

* **Polymorphic JSON model:** Handles `links[].rel` as string or array, localized text maps vs. plain strings, `author` as string/object/array, plus `groups`, `navigation`, `publications`, `facets`, and top-level `links` (`next`, `self`, `search`).
* **Query-restricted RFC 6570 templates:** Parses templated `links[rel=search]` URLs into base URL + ordered variables; permits only `{?a,b}`, `{&a,b}`, and query-position `{var}` (rejecting path/fragment/reserved operators `{+`, `{#`, `{/`, `{.`, `{;` and host/scheme expansion); validates variable names (`^[a-zA-Z0-9_]{1,32}$`); maps generic `q` deterministically in priority order `query` -> `searchTerms` -> first declared variable (covering both sole-variable and multi-variable templates without extra schema flags); excludes the `q`-mapped parameter from `BrowseResponse.search.fields[]`; omits the `q`-mapped parameter on filter-only searches (`q == ""`); resolves against post-redirect `FinalURL`; and merges `field_<name>` values onto static template query parameters.

#### 2. Shared `internal/feeds` Domain Adapter, Partitioned `cache.Cache` & `/v1/content`

* **Existing EPUB identity & offline matching model:** `LongMorse-EPUB` embeds built-in public-domain `.epub` files called `Samples` (always browsable offline even when `EPUB_ENABLE_FEEDS=false`). For `atom-rss` and `opds2` feeds, each open-access EPUB resolves to a deterministic 24-character hex `itemKey` (`sha256Hex(resolvedEPUBURL)[:24]`) and durable `workRef` (`"<feedID>/<itemKey>"`). `/cache/feeds/items/<feedID>.json` maps `itemKey` to the upstream EPUB URL so `GET /v1/content/<workRef>` (`handleContent`) streams from `/cache/epubs/feeds/<feedID>/<itemKey>.epub` or fetches the allowlisted upstream archive. Downloadable `BrowseNode` entries set `workId = workRef`; once downloaded into `client core`'s browser IndexedDB `Library`, `Library` matches catalog rows offline by `(pluginId, workId)` to show **Open** instead of **Add** — requiring durable `workRef`/`workId` identities separate from ephemeral navigation tokens.
* **OPDS 2.0 feed adapter:** Reuses existing `internal/feeds/feeds.go` helpers (`resolveAllowedLink`, `isEPUBMIME`, `normalizeBCP47`, `truncateUTF8`, and exporting `Sha256Hex` for `sha256Hex(resolvedURL)[:24]` / `<22hex>`). Selects open-access `application/epub+zip` acquisition links (skipping indirect/borrow/buy/sample/DRM links as well as links carrying OPDS 2.0 `properties.indirectAcquisition`, `properties.price`, or `properties.availability.state == "unavailable"`), validates every resolved host—including `links[rel=search]` URLs at parse time before advertising search support—against `feed.AllowedHostSet` (reporting blocked hosts via a per-page `map[string]int` dropped-host summary), caps output budgets (200 nodes per list, `<= 400` combined total nodes allocated across `ParsedPage.Nodes` and all `InlineGroups` while retaining matching EPUB URLs in `ParsedPage.Items` for `/v1/content` `UpsertFeedItems`, so serialized `ParsedPage` JSON stays well below the `4 MiB` `maxFeedDecompressedBytes` limit; 10 facet groups; 50 options/group) under Core's `2 MiB` proxy cap, and preserves `nextCursor` even when EPUB filtering removes every entry on a page.
* **Inline OPDS 2.0 groups:** Groups carrying nested `navigation` or `publications` without a `links[rel=self]` (such as root `"Navigation"` groups) receive a distinct synthetic node ID (`g/<feedID>/<parentPageKey>/<groupIdx>`, where `<parentPageKey>` is `"root"` or a 24-character `n_<22hex>` browse page key so every synthetic ID stays `<= 94` characters inside `nodeParamRe`'s 128-char regex `^[A-Za-z0-9][A-Za-z0-9_./-]{0,127}$`). Normalized child `BrowseNode` slices are stored inside `ParsedPage.InlineGroups` on disk, while any remote links inside those children are persisted in `ParsedPage.NavLinks` as `n/<feedID>/<22hex>` tokens. Handling `GET /v1/browse?node=g/<feedID>/<parentPageKey>/<groupIdx>` loads the cached parent page directly (`GetBrowse` + `NavTokenLRU` re-hydration from `NavLinks`) and serves `InlineGroups[groupIdx]` with zero upstream requests and no URL allowlist check needed until a child `n/<feedID>/<22hex>` token is clicked (re-fetching root if `parentPageKey == "root"` was evicted, or returning `410 browse_token_expired` for evicted non-root pages).
* **Partitioned cache locking & durable EPUB index:**
  * Partition `cache.Cache` locks by directory (`browse`, `items`, `epubs`) so normal operations hold at most one lock and are deadlock-free by construction: `Prune()` and `SweepOrphanTempFiles()` acquire each partition lock sequentially across the three subtrees (never nested, checking cache open state under each partition lock), and only `Close()` locks all three in one fixed order (`browse -> items -> epubs`), guarded continuously in `make test` by concurrent `go test -race` deadline tests to catch future lock-order regressions.
  * Raise `MaxItemEntriesPerFeed` (`2000 -> 8000`) and `ItemIndexBudgetBytes` (`8 MiB -> 16 MiB`), skip `UpsertFeedItems` disk rewrites and directory scans when incoming items are already persisted unchanged within `touchThrottleInterval` (`1h`, the disk metadata `LastAccessAt` write throttle), and wire `FormatOPDS2` into `/v1/content` alongside `FormatAtomRSS`.

#### 3. Configurable `EPUB_FEEDS_FILE`, Parity Test & Companion CLI (`longmorse-epub-probe`)

* **Backward-compatible config:** Add `format: "opds2"` alongside `gutenberg-opds` and `atom-rss` inside the existing `{ "feeds": [...] }` JSON shape (no `schemaVersion`, keeping existing `EPUB_FEEDS_FILE` files valid), with `{ id, title, format, feedUrl, allowedHosts }` (zero static search hints) and a cap of `<= 32` configured feeds. By default `EPUB_ENABLE_FEEDS=false` (serving `Samples` and local `.epub` imports offline with zero upstream access); when enabled, `internal/config.DefaultFeeds()` stays active unless `EPUB_FEEDS_FILE` overrides it. Log a startup `WARN` if `EPUB_FEEDS_FILE` is set while `EPUB_ENABLE_FEEDS=false`.
* **Automated parity example (`deploy/examples/feeds.json`):** Replicate `internal/config.DefaultFeeds()` verbatim (zero non-public URLs), enforced in tests against parsed `DefaultFeeds()` structs.
* **Separate companion binary (`cmd/longmorse-epub-probe`):** Paralleling Core's `cmd/longmorse-tck`, keep `cmd/longmorse-epub` single-purpose and keep production `internal/upstream/client.go` strictly allowlist-enforcing. `cmd/longmorse-epub-probe` provides `probe <url>` (using its own HTTP client constrained by `upstream.IsBlockedIP`, `MaxFeedBytes` `4 MiB`, redirect cap `3`, `Proxy: nil`, `DialTLSContext: nil`, and TLS `>= 1.2` to report required redirect `allowedHosts` and detect `opds2`, `gutenberg-opds` OPDS 1.2, or `atom-rss`) and `validate-feeds <path>` (offline `config` validation plus optional `--live` check).

#### 4. Bounded Boot Root-Warming & Dynamic Root Browse

* **Sequential boot warmer with bounded retries:** When `EPUB_ENABLE_FEEDS=true`, one background goroutine tied to `s.bgCtx` iterates configured `opds2` feeds sequentially:
  1. Check `/cache/feeds/browse/<feedId>/root` freshness first; skip network I/O if fresh within `FeedFreshTTL` (`1h` default before conditional revalidation, falling back to stale cache on upstream error; zero upstream calls on warm restarts).
  2. Skip remaining boot retries if the feed's host is in active per-host cooldown; otherwise fetch stale/missing roots through `singleflight` and the feed concurrency semaphore (bypassing `feedGlobalLimiter` so startup warming does not self-exhaust global quotas) using conditional `If-None-Match`/`If-Modified-Since`.
  3. Retry only transient failures (network, timeout, `5xx`, `429`) up to 2 times (`5s` then `25s` ±20% jitter, aborting immediately on `*BlockError`, non-`429` `4xx`, or decode errors, and respecting host cooldown and `s.bgCtx.Done()`); if retries exhaust, hydrate the RAM `SearchDescriptor` from any existing stale disk root before exiting.
* **Authoritative root source & RAM descriptor cache:** The cached root document is the sole authoritative source for each `opds2` feed's `SearchDescriptor` (search responses do not mutate it). `Server` caches extracted root `SearchDescriptor`s in an in-memory map (populated during boot warming and root browse reads/writes) to avoid decompressing cached root files on hot root `GET /v1/browse` requests.
* **Root scope deduplication:** All `gutenberg-opds` feeds share one built-in Gutenberg endpoint and collapse into `{ id: "gutenberg", label: "Project Gutenberg" }`. Each searchable `opds2` feed adds `{ id: feed.ID, label: feed.Title, fields }`, deduplicating feeds that resolve to identical canonical `links[rel=search]` URLs by keeping the first configured entry (`atom-rss` feeds and `Samples` emit no remote scope).
* **Bounded cold-start `Cache-Control` & `503` guard:** While boot warming is active with uncached `opds2` roots, root `GET /v1/browse` emits `Cache-Control: private, no-cache`; once boot warming completes, it emits `private, max-age=300` when all roots are cached or `private, max-age=30` if an optional feed stayed unreachable. If a user submits an OPDS 2.0 search when that feed's `SearchDescriptor` misses in RAM, `/v1/search` checks the cached root document on disk first (populating RAM without network I/O even if the disk copy is stale); only if absent from both RAM and disk does `/v1/search` return HTTP `503 Service Unavailable` (`Retry-After: 5`) and trigger one deduplicated background root-fetch (`singleflight` bound to shutdown context, zero nested `feedSem`, 1 upstream fetch invariant preserved).

#### 5. Shared Generic In-Memory LRU, Self-Healing Navigation Tokens & Scoped Search Keys

* **Generic LRU helper & isolated `NavTokenLRU`:** Extract a generic count/size-bounded LRU helper in `internal/cache` guarded by `sync.Mutex`, shared across `NegativeCache` (the 5-minute in-memory cache for deterministic EPUB download failures such as `404`, oversized, or non-ZIP payloads), `SearchCache` (wrapped with byte accounting), and `NavTokenLRU`.
* **Self-healing navigation tokens across restarts & evictions:** `NavTokenLRU` caps 20,000 entries (~4–6 MiB RAM) keyed by `n/<feedID>/<22hex>` (`<= 88` chars under `nodeParamRe`, mapping directly to disk page key `n_<22hex>` under `/cache/feeds/browse/<feedID>/n_<22hex>.dat.gz`). Each disk-cached `ParsedPage` persists its own `CanonicalURL`, its normalized `NavLinks` (`token`, `kind`, `canonicalURL`), and `InlineGroups` slices inside `.dat.gz`. Whenever a cached page is read (on boot warm, live browse, inline group hit, or `304` revalidation), `Server` re-hydrates `NavTokenLRU` without holding disk cache locks. On a `NavTokenLRU` miss for `n/<feedID>/<22hex>`, `feeds_handler.go` performs a single O(1) disk lookup on `/cache/feeds/browse/<feedID>/n_<22hex>.dat.gz`, re-hydrating `NavTokenLRU` immediately on hit (and if stale beyond `FeedFreshTTL`, revalidating `ParsedPage.CanonicalURL` upstream after checking `feed.AllowedHostSet`, with stale-on-error fallback) rather than failing with `410`.
* **Live allowlist check & recovery:** Every token lookup re-validates the resolved URL against live `feed.AllowedHostSet` before fetching; misses with no cached page return HTTP `410 Gone` (`browse_token_expired`). Displacing an entry younger than `FeedFreshTTL` triggers a cooldown-throttled `WARN`.
* **Scoped search & merge rules:** Include `scopeID` and canonical sorted `field_*` params in `SearchCacheKey` (`internal/cache/mem.go`) so identical queries across feeds or filters never collide. Accept `"gutenberg"` as well as `gutenberg-*` feed IDs on `/v1/search`. Scoped `opds2` searches (`scope=<opds2FeedId>` or any `field_*` parameter) exclude `Samples` and cached `atom-rss` result merging so local entries do not mix into filtered catalog results.

#### 6. Upstream Hardening, `stdout` `slog` (`ERROR` / `WARN`), Host Cooldown & Quotas

* **Upstream client (`internal/upstream/client.go`):** Keep strict allowlist + `ssrfDialControl` enforcement unchanged. Add per-fetch `Accept` selection (`application/opds+json, application/json;q=0.9` for `opds2`) and populate `FeedFetchResult.FinalURL` and `ContentType`. Wrap SSRF/allowlist rejections in a compact typed `*BlockError` (`Stage`, `Reason`, `TargetHost`, `BlockedIPClass`, wrapping existing sentinels) so dial-level IP class (`loopback`, `private`, `link_local`, `multicast`, `reserved`, `unspecified`) stays distinguishable from unlisted CDN host redirects without `context.Context` inside `net.Dialer.Control`.
* **Structured `stdout` `slog` logging (`internal/obs/logger.go`):** Follow [`internal/obs/logger.go` in `LongMorse`](https://github.com/LongMorse/LongMorse/blob/main/internal/obs/logger.go): `slog.NewJSONHandler` to `os.Stdout` with URL-query/credential redaction and a bounded cooldown map. Log SSRF/allowlist blocks (and per-page dropped-host summaries) at `ERROR` (`"alert": true`) and capacity/throttling events at `WARN`: `upstream_rate_limited` (cooldown-keyed per `(event, limiter)` with `limiter` in `user`/`anon`/`feed_global`/`content_global`, `limit_kind` in `token_bucket`/`hourly_cap`, `retry_after_sec`, and `route`, omitting raw user IDs), `upstream_throttled`, `upstream_concurrency_timeout` (with `limiter` in `feed_concurrency`/`content_concurrency`), `nav_token_early_eviction`, and `nav_token_expired`.
* **Caller identity & rate-limit tiers:** `server core` forwards `X-LongMorse-User-Id` and `X-LongMorse-Role` (`anonymous` when unauthenticated) on proxy requests. Public catalog cache hits are shared and exempt from rate limiters, while cache misses enforce per-user limits (signed-in) or `Anon*` limits (anonymous) alongside global `FeedGlobalMaxHour` (separate from `NegativeCache`).
* **Per-host `429`/`503` cooldown & recovery gate:** When upstream returns HTTP `429` or `503`, record a per-host cooldown using `Retry-After` (clamped `5s–300s`, default `30s`) keyed on the request host (and `FinalURL` host if redirected) and emit `WARN` `upstream_throttled`. `/v1/content` shares the same host cooldown map. Active cooldowns bypass the feed semaphore and global quota, serving stale cached pages if available or fast-failing with the triggering status (`429`, code `"rate_limited"`, or `503`, code `"upstream_unavailable"`), `Retry-After: <remainingSeconds>`, and an English-only error message forwarded verbatim by `proxy.go` (`copySafeHeaders`) for inline rendering in `drawer_nav.ts`. On cooldown expiry, the cooldown tracker admits one half-open recovery probe per host (while concurrent misses serve stale cache or fast-fail briefly until that probe completes).
* **Rate-limit & concurrency defaults (`internal/config/config.go`):** Update env-overridable defaults for multi-hop OPDS 2.0 browsing: `FeedMaxConcurrency: 2`, `FeedGlobalMaxHour: 300`, `FeedGlobalRatePerMin: 30`, `FeedGlobalRateBurst: 15`, `UserRatePerMin: 6`, `UserRateBurst: 8`, `AnonMaxHour: 60`, `AnonRatePerMin: 6`, `AnonRateBurst: 6` (keeping `Content*` defaults unchanged).

--------------------------------------------------------------------------------

## Alternatives Considered

### Alternative A: SQLite or Persistent Per-User Token Storage in `LongMorse-EPUB`

* **Pros:** Survives container restarts without eviction, supports secondary indexed queries, and avoids in-memory capacity limits.
* **Cons:** Adds `modernc.org/sqlite`, migrations, and `userCleanup` requirements; risks torn backups if placed under `/cache`; blocks anonymous public browsing if tied to authenticated user accounts.
* **Reason for Rejection:** Rejected by author: keeping `LongMorse-EPUB` database-free preserves anonymous public browsing and atomic `0644` file caching without SQLite operational complexity for identical public catalog URLs.

### Alternative B: Disk-Backed `/cache/feeds/tokens` Store

* **Pros:** Persists ephemeral navigation and facet pointers directly as separate files on `/cache`.
* **Cons:** Separate per-token disk writes add unnecessary `fsync` and directory-prune work on top of disk browse caching when cached pages already persist on disk.
* **Reason for Rejection:** Rejected by author: storing each page's outgoing link table inside the existing gzipped browse page to re-hydrate `NavTokenLRU` avoids extra files and disk pruning while surviving restarts for cached browse pages.

### Alternative C: Stateless AEAD-Encrypted Navigation Capability Tokens

* **Pros:** Eliminates server-side token eviction limits and lookup tables; tokens verify integrity locally.
* **Cons:** Nonce, compressed `(feedID, url, kind, exp)`, and tag base64url strings run 130–400+ characters on faceted OPDS 2.0 URLs, exceeding `nodeParamRe` (128 chars), expanding `BrowseResponse` JSON toward Core's `2 MiB` proxy limit, and requiring a fallback for long URLs; a `/cache` key file mixes secrets into backupable storage.
* **Reason for Rejection:** Rejected by author: fixed 24-character tokens in a self-healing RAM LRU avoid `nodeParamRe` expansion, payload bloat, and fallback paths with no secret-key management.

### Alternative D: Static Search Hints in `EPUB_FEEDS_FILE`

* **Pros:** Exposes OPDS 2.0 root search parameters immediately on cold boot with zero startup HTTP traffic.
* **Cons:** Forces operators to maintain template field lists manually in JSON, drifting whenever an upstream catalog changes search parameters.
* **Reason for Rejection:** Rejected by author: minimal `EPUB_FEEDS_FILE` configuration, `longmorse-epub-probe`, and bounded cache-first boot warming eliminate manual field hints and config drift.

### Alternative E: Discovering OPDS 2.0 Search Templates During `/v1/manifest`

* **Pros:** Makes feed search capabilities available in Core immediately upon manifest fetch.
* **Cons:** Couples plugin startup, `/v1/healthz`, local `.epub` imports, and Core `/api/me/bootstrap` to external catalog uptime and Core's 60-second manifest cache.
* **Reason for Rejection:** Rejected by author: keeping `/v1/manifest` free of upstream network calls protects core startup and local library workflows.

*(Core Contract v1, `client core` Sources UI, and query-parameter alternatives are covered in [Plugin Contract v1: Scoped Search, Facets & Adaptive Sources UI (`plugin-scoped-search-and-facets.md` in `LongMorse`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/plugin-scoped-search-and-facets.md).)*

### Alternative F: Integrating `probe` into `cmd/longmorse-epub` / `upstream.Client`

* **Pros:** Allows running `probe` inside the main server image without maintaining a second CLI binary.
* **Cons:** Adding allowlist-bypassing redirect tracking to production `upstream.Client` weakens the server's SSRF guarantee and bloats the `FROM scratch` server binary.
* **Reason for Rejection:** Rejected by author: separating `cmd/longmorse-epub-probe` keeps `cmd/longmorse-epub` server-only and keeps production `upstream.Client` strictly allowlist-bound.

--------------------------------------------------------------------------------

## Non-Functional Requirements

* **Security & Privacy:**
  * Production `upstream.Client` validates every URL and HTTP redirect against `feed.AllowedHostSet` plus `ssrfDialControl` IP blocklists; every `NavTokenLRU` lookup and cached EPUB file hit re-validates live `AllowedHostSet` before use.
  * RFC 6570 parsing restricts templates to query-only parameters (`{?a,b}`, `{&a,b}`, query `{var}`), validates variable names (`^[a-zA-Z0-9_]{1,32}$`), rejects scheme/authority/path expansion, resolves relative URLs against post-redirect `FinalURL`, and bounds `/v1/search` params (max 8 params, max 256 UTF-8 runes).
  * Structured logs redact query strings, fragments, and credentials; zero non-public catalog URLs are permitted in repo code, tests, defaults, or docs.
* **Performance & Concurrency Safety:**
  * `/v1/healthz`, `/v1/manifest`, and root `GET /v1/browse` execute zero blocking upstream HTTP calls; warm restarts matching `/cache` `FeedFreshTTL` execute zero boot-warm fetches and re-hydrate `NavTokenLRU` from disk cache.
  * `cache.Cache` partitions locks by directory (`browse`, `items`, `epubs`) so browse/item-index I/O never blocks EPUB streaming and normal operations are deadlock-free by construction (never nested; fixed order only in `Close()`), guarded continuously in `make test` by concurrent `go test -race` deadline tests to catch future lock-order regressions.
  * Cache-miss requests perform 1 upstream fetch (`FeedUpstreamTimeout = 7s`) within Core's `ProxyMetadataMaxBytes` (`2 MiB`) and `ProxyMetadataTimeout` (`10s`); cold pre-warm searches fast-fail with `503` (`Retry-After: 5`) instead of nesting fetches.
  * `FeedMaxConcurrency` defaults to `2` (`FeedGlobalMaxHour: 300`, `FeedGlobalRatePerMin: 30`, `FeedGlobalRateBurst: 15`, `UserRatePerMin: 6`, `UserRateBurst: 8`, `AnonMaxHour: 60`, `AnonRatePerMin: 6`, `AnonRateBurst: 6`) while keeping cache hits exempt and applying active per-host `Retry-After` cooldowns (`5s–300s`) with 1-probe half-open recovery on upstream `429`/`503`.
* **Observability & Alerting:**
  * `internal/obs/logger.go` emits `stdout` `slog` JSON using Core's `"alert": true` / cooldown pattern separating security/allowlist `ERROR` events (`ssrf_blocked` with `stage`, `block_reason`, `target_host`, `blocked_ip_class`, `request_id`) from capacity/throttling `WARN` events (`upstream_rate_limited` with `limiter`, `limit_kind`, `retry_after_sec`, `route`; `upstream_throttled`; `upstream_concurrency_timeout` with `limiter`; `nav_token_early_eviction`; `nav_token_expired`).
* **Rollout & Rollback:**
  * Core Plugin Contract v1 schemas, `client core` query routing/UI controls, and `longmorse-tck` deploy before `LongMorse-EPUB` emits `search` and `facets`; unscoped `GET /v1/search?q=...` and existing `{ "feeds": [...] }` configs remain valid throughout.
  * **Configuration rollback:** Reverting or unsetting `EPUB_FEEDS_FILE` and restarting `longmorse-epub` restores built-in `internal/config.DefaultFeeds()` (`gutenberg-opds`) without database migrations.
  * **Binary rollback:** Reverting `longmorse-epub` or `longmorse-core` container images requires zero SQLite migrations (`NavTokenLRU` is RAM-only, and earlier `longmorse-epub` builds ignore or self-heal changed `.dat.gz` cache files).

--------------------------------------------------------------------------------

## Risks & Limits

* **Navigation Token LRU Capacity (`20,000` entries):** Deep concurrent crawls across uncached collections can displace older tokens; mitigated by O(1) disk-cache lookup + `CanonicalURL` revalidation for browsed `opds2` pages (`n/<feedID>/<22hex>`) and HTTP `410 browse_token_expired` one-tap root recovery for evicted uncached links or RAM-only search sessions.
* **Item Index Bound (`8,000` entries / `16 MiB`):** Catalog sessions touching more than 8,000 distinct EPUB items on a single feed cause `trimItemMap` to evict the oldest entries, yielding `404` on `/v1/content/<workRef>` until refreshed via browse/search.
* **Decompressed `ParsedPage` Cap (`4 MiB`):** Large `opds2` pages with many inline groups could exceed `readGzipPageLocked`'s `4 MiB` cap and self-evict on read; mitigated by bounding combined nodes per page (`<= 400` across `ParsedPage.Nodes` and `InlineGroups`, with corresponding EPUB URLs retained in `ParsedPage.Items`).
* **Multi-Feed Boot Warming (`<= 32` feeds):** Unreachable `opds2` catalogs during boot run up to 2 jittered retries (skipping hosts already in cooldown), temporarily emitting `Cache-Control: private, no-cache` on root browse and bounded to `private, max-age=30` once the boot pass concludes.
* **Cross-Repo Contract Parity:** Shipping `LongMorse-EPUB` against a separately landed Core contract risks diverging schema/parameter names; mitigated by referencing [Plugin Contract v1: Scoped Search, Facets & Adaptive Sources UI (`plugin-scoped-search-and-facets.md` in `LongMorse`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/plugin-scoped-search-and-facets.md), landing Core Contract v1 + `longmorse-tck` first, and validating against shared TCK fixtures.

--------------------------------------------------------------------------------

## Additional Resources

* Companion Core Contract & Sources UI Design: [Plugin Contract v1: Scoped Search, Facets & Adaptive Sources UI (`plugin-scoped-search-and-facets.md` in `LongMorse`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/plugin-scoped-search-and-facets.md)
* Core Four-Part Plugin Contract: [Plugin Contract (`plugin-contract.md` in `LongMorse`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/plugin-contract.md)
* Core Structured Logging Pattern: [`internal/obs/logger.go` in `LongMorse`](https://github.com/LongMorse/LongMorse/blob/main/internal/obs/logger.go)
* Future Private Plugin Auth Reference: [Plugin Upstream OAuth & Keyring Encryption (`plugin-upstream-oauth.md` in `LongMorse`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/plugin-upstream-oauth.md)
* Existing `LongMorse-EPUB` Architecture: [LongMorse-EPUB Technical Design](./longmorse-epub.md)

## Future Improvements

*(Core UI future enhancements—`BrowseResponse.search.warmed` and an optional bottom-of-panel `[Search]` button—are tracked in [Plugin Contract v1: Scoped Search, Facets & Adaptive Sources UI (`plugin-scoped-search-and-facets.md` in `LongMorse`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/plugin-scoped-search-and-facets.md).)*

* **Private / Authenticated OPDS Feeds & Per-User Secrets:** Support patron credentials and per-user tokens building on [Plugin Upstream OAuth & Keyring Encryption](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/plugin-upstream-oauth.md) and `capabilities.userCleanup: true` (per-user purge on deletion/revocation).
* **Search-Response `SearchDescriptor` Upsert:** Deferred until real catalogs change search templates frequently enough to warrant updating cached root descriptors from search responses in addition to root refreshes.
* **Multi-Repo `internal/opds2` Extraction:** Split `internal/opds2` into a standalone shared LongMorse Go module if future plugins consume OPDS 2.0 feeds.
* **Probe CLI Child-Link Inspection:** If practice shows navigation-only OPDS 2.0 roots commonly point to separate EPUB download CDN hosts, add an option in `longmorse-epub-probe` to follow one child navigation/group link when the root page contains zero `publications`.

--------------------------------------------------------------------------------

## Detailed Implementation Plan

### Prerequisite (`LongMorse` Core — Milestone A)

Core Contract v1 changes (`BrowseResponse.schema.json`, `contracts.go`, `plugin-contract.md`, `longmorse-tck`, `proxy_test.go`, and `client core`'s `SourceBrowseControls`, `drawer_nav.ts`, `app.ts`, `storage.ts`, `styles.css`, and `sw.js`) land first in `LongMorse` per [Plugin Contract v1: Scoped Search, Facets & Adaptive Sources UI (`plugin-scoped-search-and-facets.md` in `LongMorse`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/plugin-scoped-search-and-facets.md).

### Target Files to Create/Modify (`LongMorse-EPUB` — Milestone B, Lands Second)

Execute Milestone B in three buildable, testable slices (**Phase B1** -> **Phase B2** -> **Phase B3**).

**Phase B1 — Parser, Observability, Limiter, Upstream & Config**

##### 1. `internal/opds2/feed.go`, `internal/opds2/template.go`, & `internal/opds2/opds2_test.go` (Create)

* **Type / Scope:** Go Separable OPDS 2.0 Parser, RFC 6570 Engine & Unit Tests
* **Proposed Changes:** Export `Feed`, `Metadata`, `LocalizedText`, `Contributor`, `Link`, `LinkProperties` (`IndirectAcquisition`, `Price`, `Availability`, `Active`, `NumberOfItems`), `Group`, `Publication`, `FacetGroup`, `SearchTemplate`, `ParseFeed`, `ParseSearchTemplate`, and `Expand` while keeping `internal/opds2` free of imports from `internal/upstream`, `internal/cache`, `internal/server`, `internal/config`, or `LongMorse`-specific browse/work types:
  * Decode polymorphic `links[].rel` (string/`[]string`), localized maps (fallback order `"en"` -> `"und"` -> lexicographically first key), polymorphic `Metadata.Language` (string or `[]string`), and polymorphic `author` (multiple authors joined by `", "`).
  * Select `links[rel=search]` entries with `templated == true` and empty, `application/opds+json`, or `application/json` media types (skipping XML / `application/opensearchdescription+xml`).
  * Resolve relative template prefixes before `{` against `FinalURL` without percent-encoding `{...}`; permit only `{?a,b}`, `{&a,b}`, and query-position `{var}` (rejecting `{+`, `{#`, `{/`, `{.`, `{;`, invalid variable names, and `{var:N}`/`{var*}` modifiers); map `q` in priority order `query` -> `searchTerms` -> first declared variable; derive each remaining variable's `BrowseSearchField.label` by replacing `_` with spaces and title-casing each word (omitting `placeholder`); cover with synthetic OPDS 2.0 unit fixtures (zero non-public URLs).

##### 2. `internal/obs/logger.go` & `internal/obs/logger_test.go` (Create)

* **Type / Scope:** Go `stdout` `log/slog` JSON Logger & Tests
* **Proposed Changes:** Self-contained `obs.Logger` (`NewLogger`, `WithRequestID`, `RequestIDFromContext`, `Info`, `Warn`, `WarnThrottled`, `Alert`, `RedactURL`) using `slog.NewJSONHandler` to `os.Stdout`:
  * `RedactURL` strips queries, fragments, and credentials (returning `"<invalid-url>"` on parse failure).
  * `5m` default cooldown with a `1024`-entry map cap (oldest-half / FIFO eviction when exceeded).
  * `Alert` (`ERROR`, `"alert": true`, `"alert_event"`, `"alert_subject"`) emits `"ssrf_blocked"` (`stage`, `block_reason`, `target_host`, `blocked_ip_class`, `request_id`, plus `dropped_count` on per-page summaries).
  * `WarnThrottled` emits `upstream_rate_limited` (cooldown-keyed per `(event, limiter)` with `limiter` in `"user"|"anon"|"feed_global"|"content_global"`, `limit_kind` in `"token_bucket"|"hourly_cap"`, `retry_after_sec`, and `route`, omitting raw user IDs), `upstream_concurrency_timeout` (cooldown-keyed per `(event, limiter)` with `limiter` in `"feed_concurrency"|"content_concurrency"`), `upstream_throttled`, `nav_token_early_eviction`, `nav_token_expired`, and `config_warning`.

##### 3. `internal/limiter/limiter.go` & `internal/limiter/limiter_test.go` (Modify)

* **Type / Scope:** Go Rate Limiter Reason Attribution & Tests
* **Proposed Changes:** Add `AllowWithReason() (bool, int, string)` and `PeekWithReason() (bool, int, string)` on `GlobalLimiter` (keeping existing `Allow()` / `Peek()` intact) returning `"hourly_cap"` when `len(misses) >= maxPerHour` and `"token_bucket"` on bucket exhaustion so callers emit exact `limit_kind` attributes on `upstream_rate_limited`.

##### 4. `internal/upstream/client.go` & `internal/upstream/client_test.go` (Modify)

* **Type / Scope:** Go Strictly Allowlisted Upstream HTTP Client & Tests
* **Proposed Changes:**
  * Add `AcceptMode` (`AcceptXML`, `AcceptOPDS2`, defaulting to `AcceptXML`) to `ConditionalHeaders`, validating `application/opds+json`, `application/json`, or `*+json` media types on `AcceptOPDS2` (rejecting `text/html`).
  * Export `IsBlockedIP` and `MaxFeedBytes` for `cmd/longmorse-epub-probe`; keep `Client` strictly allowlist-enforcing.
  * Populate `RetryAfter string` and `FinalURL string` on `UpstreamError` on non-200 responses in both `FetchFeed` and `FetchEPUBToFile`, and populate `FeedFetchResult.FinalURL` and `ContentType`.
  * Return typed `*BlockError` implementing `Unwrap()` for existing sentinels, with `TargetHost`, `BlockedIPClass`, `Stage` (`pre_fetch`, `redirect`, `dial`, `link_parse`, `template_expand`, `cache_recheck`), and `Reason` (`host_not_allowed`, `blocked_ip`, `disallowed_scheme`, `too_many_redirects`, `unsafe_template`).

##### 5. `internal/config/config.go` & `internal/config/config_test.go` (Modify)

* **Type / Scope:** Go Configuration Loader & Parity Tests
* **Proposed Changes:** Add `FormatOPDS2 = "opds2"` inside `{ "feeds": [...] }` JSON decoding (no `schemaVersion`), cap feeds `<= 32`, validate feed IDs against `^[a-z0-9][a-z0-9_-]{0,62}$` (matching `BrowseResponse.schema.json` and `feeds_handler.go`, inherently enforcing `<= 63` chars and no `/`), export `LoadFeedsFile(path string) ([]FeedConfig, error)` for `cmd/longmorse-epub-probe`, update defaults (`FeedMaxConcurrency: 2`, `FeedGlobalMaxHour: 300`, `FeedGlobalRatePerMin: 30`, `FeedGlobalRateBurst: 15`, `UserRatePerMin: 6`, `UserRateBurst: 8`, `AnonMaxHour: 60`, `AnonRatePerMin: 6`, `AnonRateBurst: 6`; `Content*` unchanged), and add `TestExampleFeedsFileMatchesDefaults` checking parsed `deploy/examples/feeds.json` against `DefaultFeeds()`.

##### 6. `deploy/examples/feeds.json` (Create)

* **Type / Scope:** Operator Starting-Point Configuration File (`LongMorse-EPUB/deploy/examples/feeds.json`)
* **Proposed Changes:** Replicate `internal/config.DefaultFeeds()` verbatim inside `{ "feeds": [...] }` (zero non-public catalog URLs), enforced by `TestExampleFeedsFileMatchesDefaults`.

**Phase B2 — Feed Domain Adapter & Cache**

##### 7. `internal/feeds/feeds.go` (Modify), `internal/feeds/opds2_adapter.go` (Create), & `internal/feeds/feeds_test.go` (Modify)

* **Type / Scope:** Go Feed Models, OPDS 2.0 Domain Adapter & Tests
* **Proposed Changes:** Export `sha256Hex` as `Sha256Hex` in `feeds.go` and extend `feeds.ParsedPage` with `Nodes`, `InlineGroups`, `Facets`, `NavLinks`, `CanonicalURL`, and `Search`. Implement `opds2_adapter.go`:
  * Emit deterministic `n/<feedID>/<22hex>` links and `nextCursor = "n/<feedID>/<22hex>"` (`<22hex> = Sha256Hex(canonicalURL)[:22]`), synthetic inline groups (`g/<feedID>/<parentPageKey>/<groupIdx>` with `<parentPageKey>` constrained to `"root"` or `n_<22hex>` and dense `0..K-1` `<groupIdx>`), and `links[rel=self]` precedence over inline previews when a group has both; in search mode (`parentPageKey == ""`), flatten inline group children directly into top-level `Nodes` (subject to the 200/400 node caps) instead of emitting disk-backed `g/` tokens.
  * Populate both `ParsedPage.Nodes` (`BrowseNode` output) and `ParsedPage.Items` (covering top-level `publications` and publications inside `InlineGroups` so `UpsertFeedItems` persists raw EPUB URLs for `/v1/content`).
  * Map `Link.Properties.NumberOfItems` to `BrowseFacetOption.count` and mark facet `active: true` when `rel` contains `"self"`, resolved URL == `pageCanonicalURL`, or `Properties.Active == true`.
  * Rank open-access `application/epub+zip` links (`open-access` > `acquisition`, HTTPS/path tie-breaking matching `feeds.go`, skipping indirect/borrow/buy/sample/DRM and `unavailable` links); filter `navigation`/`groups`/`facets`/`next` links to empty or JSON/OPDS media types (`application/opds+json`, `application/json`, `*+json`) and omit empty inline groups (`0` valid children); reuse `feeds.go` helpers (`Sha256Hex`, `resolveAllowedLink`, `isEPUBMIME`, `normalizeBCP47`, `truncateUTF8`); allocate the `400`-node page budget in priority order `navigation`/`groups`, then `InlineGroups`, then `publications` (each individual list `<= 200`, dropping overflow from `publications` first) while preserving `nextCursor` on empty pages.
  * Validate every resolved URL (including `links[rel=search]` at parse time; if a search template is malformed or points to a disallowed host, log and omit `SearchDescriptor` without failing the page) against `feed.AllowedHostSet`, returning the per-page dropped-host `map[string]int` to `feeds_handler.go` so `"ssrf_blocked"` includes `request_id`.

##### 8. `internal/cache/lru.go`, `internal/cache/nav_tokens.go`, & `internal/cache/nav_tokens_test.go` (Create)

* **Type / Scope:** Go Generic `sync.Mutex` LRU & Navigation Token Store + Tests
* **Proposed Changes:** Extract generic `lruCache[K comparable, V any]` (`container/list` + `map` + `sync.Mutex` with eviction callback) reused across `NegativeCache`, `SearchCache`, and `NavTokenLRU`. Define `NavTokenKind` (`"page" | "group" | "facet" | "cursor"`) and `NavTokenEntry { FeedID string, Kind NavTokenKind, UpstreamURL string, CreatedAt time.Time }`. Cap `NavTokenLRU` at 20,000 entries keyed by `"<feedID>/<22hex>"` (`<22hex> = feeds.Sha256Hex(canonicalURL)[:22]`), mapping wire token `"n/<feedID>/<22hex>"` to disk key `"n_" + <22hex>`. Return `evictedFreshCount int` from `Put` / `PutBatch` (via the eviction callback checking `now.Sub(entry.CreatedAt) < feedFreshTTL`) so callers emit `nav_token_early_eviction` outside the lock.

##### 9. `internal/cache/cache.go`, `internal/cache/mem.go`, & `internal/cache/cache_test.go` (Modify)

* **Type / Scope:** Go Partitioned Disk Cache, Search Key Isolation & `-race` Concurrency Tests
* **Proposed Changes:**
  * **Partitioned locking:** Split `Cache.mu` into `browseMu`, `itemsMu`, and `epubMu` so normal operations hold `<= 1` lock; `Prune()` and `SweepOrphanTempFiles()` lock sequentially across `feeds/browse`, `feeds/items`, and `epubs` (checking `c.root == nil` under each lock, never nested); `Close()` locks in fixed order (`browseMu -> itemsMu -> epubMu`).
  * **Item index & budgets:** Keep `BrowseBudgetBytes` at `8 MiB`, raise `MaxItemEntriesPerFeed` (`2000 -> 8000`) and `ItemIndexBudgetBytes` (`8 MiB -> 16 MiB`), and skip `UpsertFeedItems` disk writes and directory scans when unchanged within `touchThrottleInterval`.
  * **`ParsedPage` & `SearchCache`:** Store full `feeds.ParsedPage` (`Nodes`, `Items`, `InlineGroups`, `Facets`, `NavLinks`, `CanonicalURL`, `NextCursor`, optional `Search`) on disk and in `SearchCache` (so `SearchCache` hits re-hydrate `NavTokenLRU`), treat legacy `.dat.gz` pages with an empty `CanonicalURL` as expired (`410`) when stale revalidation is needed, and add `ScopedSearchCacheKey(scopeID, query, sortedFields, cursor)` (normalizing `"gutenberg-*"` -> `"gutenberg"`) plus additive `PutPage`/`GetPage` (preserving existing `SearchCacheKey` and `SearchCache` signatures until Phase B3 updates `feeds_handler.go` so Phase B2 compiles and passes `go test ./...` standalone).
  * **Concurrency tests:** Add concurrent `-race` stress and `Close()` deadline tests (`5s` timeouts) in `cache_test.go`.

**Phase B3 — Boot Warming, Server Handlers, Entrypoints & Docs**

##### 10. `internal/server/boot_warm.go` (Create)

* **Type / Scope:** Go Startup Boot-Warming Goroutine
* **Proposed Changes:**
  * Run sequential boot warming at startup (`EPUB_ENABLE_FEEDS=true`, bound to `s.bgCtx`, non-blocking for `/v1/healthz` and `/v1/manifest`), checking `/cache` `FeedFreshTTL` first; fresh disk hits hydrate RAM `SearchDescriptor` and `NavTokenLRU` immediately without network I/O.
  * Fetch stale/missing `opds2` roots via `feedFlight` + `feedSem` only (bypassing `feedGlobalLimiter`).
  * Record active host cooldown and stop further boot retries for that host immediately on `429`/`503` (skipping hosts already in cooldown); retry non-cooldown transient errors (`network`, `timeout`, `500`, `502`, `504`) up to 2 times (`5s` then `25s` ±20% jitter) while aborting immediately on `*BlockError`, non-`429` `4xx`, or decode errors. If retries exhaust, hydrate RAM `SearchDescriptor` from any existing stale disk root and set `bootWarmDone` (`atomic.Bool`) on exit.

##### 11. `internal/server/cooldown.go` (Create)

* **Type / Scope:** Go Per-Host `429`/`503` Cooldown Tracker
* **Proposed Changes:** Track per-host `429`/`503` cooldowns parsing both integer seconds and HTTP-date `Retry-After` headers (clamped `5s–300s`, default `30s`), keyed on initial request host and redirected `FinalURL` host (`UpstreamError.FinalURL` / `RetryAfter`), shared across `feeds_handler.go` and `content_handler.go`. Admit one half-open recovery probe on expiry (serving stale cache or returning `503` `error.code: "upstream_unavailable"` with `Retry-After: 5` to concurrent misses until the probe finishes). Map both initial cold and active-cooldown `429`/`503` upstream errors to `429 rate_limited` / `503 upstream_unavailable` with `Retry-After` and English-only error messages (updating prior `502` mapping on upstream `429`).

##### 12. `internal/server/server.go` (Modify)

* **Type / Scope:** Go Server Wiring & Request-ID Middleware
* **Proposed Changes:** Extend `server.BrowseResponse` with `Search`/`Facets` wire structs and retire static pre-marshaled `rootBrowseJSON` in favor of dynamic root assembly; extract incoming `X-Request-ID` in `ServeHTTP` (`obs.WithRequestID`); wire `*obs.Logger`, host cooldown tracker, `NavTokenLRU`, and a tri-state RAM root descriptor cache (`unloaded` / `searchless` / `searchable`) avoiding `root.dat.gz` gunzip on repeated root `GET /v1/browse` requests and distinguishing cached searchless `opds2` roots from cold unwarmed roots.

##### 13. `internal/server/feeds_handler.go` (Modify)

* **Type / Scope:** Go Browse & Search HTTP Handlers
* **Proposed Changes:**
  * Assemble root `GET /v1/browse` dynamically from `s.cfg.Feeds` + deduplicated `search.scopes` (`activeScope` defaulting to `scopes[0].id`; omitting `BrowseResponse.search` on searchless `opds2` feeds and inside `Samples`/`atom-rss`; emitting `activeScope: "gutenberg"` inside `gutenberg-*`), with bounded `Cache-Control` (`private, no-cache` -> `max-age=300` or `30`).
  * Re-hydrate `NavTokenLRU` after `GetBrowse` and `SearchCache` hits (outside `browseMu`); on a `NavTokenLRU` miss for `n/<feedID>/<22hex>`, run O(1) `GetBrowse(feedID, "n_"+<22hex>, ...)`, revalidating stale `CanonicalURL` upstream (returning `410 browse_token_expired` on missing disk entry or legacy empty `CanonicalURL`); on `GET /v1/browse?node=<feedOrToken>&cursor=n/<feedID>/<22hex>`, fetch the cursor token URL and write disk key `"n_" + <cursor22hex>` (never overwriting `"root"` or the parent page, treating `NavTokenEntry.Kind` as informational on URL reuse); route `g/<feedID>/<parentPageKey>/<groupIdx>` inline groups (re-fetching `root` if evicted, `404 not_found` for unknown `<feedID>`, `410 browse_token_expired` when `groupIdx >= len(page.InlineGroups)` or non-root parent page is evicted); call `UpsertFeedItems` on OPDS 2.0 browse/search pages including items inside `InlineGroups`.
  * Pin the feed-ID regex `^[a-z0-9][a-z0-9_-]{0,62}$` across all `n/`/`g/`/`cursor` matchers (`^n/([a-z0-9][a-z0-9_-]{0,62})/([0-9a-f]{22})$`) with matching `<feedID>` (rejecting mismatches or non-empty cursors on `g/` inline groups with `400 invalid_request`).
  * On `/v1/search`, inspect the tri-state RAM root descriptor then `GetBrowse(feedID, "root", ...)` on disk: return `400 invalid_request` if explicit `scope` names a `searchless` `opds2`, `atom-rss`, or unknown feed; if a target `opds2` feed is `unloaded` (missing from both RAM and disk), return `503` (`error.code: "upstream_unavailable"`, `Retry-After: 5`) and trigger one deduplicated `s.feedFlight.DoChan("browse:"+feedID+":root", ...)` bound to `s.bgCtx`. On unscoped `GET /v1/search?q=...`, use `"gutenberg"` if any `gutenberg-opds` feed exists; otherwise use the first `opds2` feed (returning `503` `Retry-After: 5` + background warm of the first `opds2` feed if still `unloaded`); fall back to local-only (`Samples` + cached `atom-rss`) only when no searchable remote feed exists (e.g., all configured `opds2` feeds are `searchless` or no remote feeds are configured).
  * Expand `parseSearchQuery` (validate `field_*` against default scope when `scope == ""`, reject unknown `field_*`, duplicate `field_<qMappedVar>`, `> 8` fields, or `> 256` UTF-8 runes with `400 invalid_request`; exclude `Samples`/`atom-rss` merges on scoped `opds2` searches), switch `SearchCache` call sites to `ScopedSearchCacheKey` + `PutPage`/`GetPage`, and remove the temporary Phase B2 compatibility wrapper.
  * Emit `obs.Logger` events: `"ssrf_blocked"` (with `request_id` and per-page `dropped_count`), `upstream_rate_limited` (`limiter`, `limit_kind`, `retry_after_sec`, `route`), `upstream_concurrency_timeout` (`limiter: "feed_concurrency"`), `upstream_throttled`, `nav_token_early_eviction`, and `nav_token_expired`.

##### 14. `internal/server/content_handler.go` (Modify)

* **Type / Scope:** Go Content Download & Streaming Handler
* **Proposed Changes:** Route `FormatOPDS2` alongside `FormatAtomRSS`, share the per-host cooldown tracker with `feeds_handler.go`, and log `upstream_rate_limited` (`limiter`, `limit_kind`, `retry_after_sec`, `route`), `upstream_concurrency_timeout` (`limiter: "content_concurrency"`), `upstream_throttled`, and `"ssrf_blocked"` via `obs.Logger`.

##### 15. `internal/server/server_test.go` (Modify)

* **Type / Scope:** Go HTTP Handler & Cooldown Integration Tests
* **Proposed Changes:** Cover dynamic root browse/`Cache-Control`, O(1) disk token recovery, inline groups, cursor validation, cold `503` search guard, searchless-root vs. cold-unwarmed unscoped search behavior, scoped `field_*` validation, cooldown/half-open probe behavior, and structured log assertions.

##### 16. `cmd/longmorse-epub/main.go` (Modify)

* **Type / Scope:** Go Server Entrypoint
* **Proposed Changes:** Wire `*obs.Logger` (`os.Stdout` JSON) into `Dependencies`, emit startup `WARN` (`config_warning`) if `EPUB_FEEDS_FILE` is set with `EPUB_ENABLE_FEEDS=false`, start `server.StartBootWarm()`, cancel `bgCtx` alongside `http.Server.Shutdown` on `SIGINT`/`SIGTERM`, and keep `cmd/longmorse-epub` server-only.

##### 17. `cmd/longmorse-epub-probe/main.go` & `cmd/longmorse-epub-probe/main_test.go` (Create)

* **Type / Scope:** Standalone Companion CLI Tool & Tests
* **Proposed Changes:** Implement `probe <url>` and `validate-feeds <path> [--live]` supporting human-readable text output plus `--json` (top-level fields: `format`, `finalUrl`, `allowedHosts`, `searchUrl`, `epubCount`, `notes`, `error`) and exit codes (`0` ok, `1` probe/validation failure, `2` CLI usage), constrained by `upstream.IsBlockedIP`, `upstream.MaxFeedBytes` (`4 MiB`), redirect limit `3`, `Proxy: nil`, `DialTLSContext: nil`, and TLS `>= 1.2`:
  * Detect format: JSON with OPDS 2.0 keys/MIME -> `opds2`; XML `<feed>` with Gutenberg OPDS structure -> `gutenberg-opds`; XML `<feed>`/`<rss>` -> `atom-rss`; else exit `1` with an unsupported-format error.
  * Inspect the fetched response in one fetch (+ redirects) collecting suggested `allowedHosts` from the redirect chain, `links[rel=search]`, `navigation`/`groups` links, and open-access `application/epub+zip` acquisition links present in top-level `publications` or inline `groups[].publications` (printing an operator note if zero EPUB acquisition links appear on a navigation-only root).

##### 18. `README.md`, `docs/self-hosting/README.md`, `docs/development/README.md`, `Makefile`, & `.gitignore` (Modify)

* **Type / Scope:** Build Target, Ignore Rules & Documentation
* **Proposed Changes:** Add `longmorse-epub-probe` to `Makefile` `build` and `clean` targets alongside `longmorse-epub` (`make test` already runs `go test -race -count=1 -cover ./...`) and ignore `/longmorse-epub-probe` in `.gitignore`; document `format: "opds2"`, `{ "feeds": [...] }` `EPUB_FEEDS_FILE` + `deploy/examples/feeds.json`, `longmorse-epub-probe` usage, startup boot-warming egress, updated rate-limit defaults, per-host `429`/`503` cooldowns, and `stdout` `ERROR`/`WARN` JSON logs without referencing any non-public upstream URLs.

### Verification Plan

* **Compilation/Build:** Run `make build` (`longmorse-epub`, `longmorse-epub-probe`, and `web/dist` assets).
* **Unit Tests & Concurrency Race Checks:** Run `make test` (Go unit/server/probe tests + `TestExampleFeedsFileMatchesDefaults` + TypeScript worker tests), including `go test -race ./internal/cache/...` stressing concurrent `PutBrowse`/`GetBrowse`/`UpsertFeedItems`/`ResolveFeedItemURL`/`OpenEPUB`/`SweepOrphanTempFiles`/`Prune`/`Close` under `5s` context deadlines as an ongoing `make test` regression guard against lock-order deadlocks.
* **Static Analysis & Linting:** Run `make lint` and `make hygiene`; verify zero non-public catalog URLs and zero local filesystem paths appear in tracked files.
* **Contract Conformance:** Execute `longmorse-tck` (from `LongMorse` Milestone A) against a running `longmorse-epub` server backed by synthetic OPDS 2.0 and default OPDS 1.2 feeds.
* **E2E / Integration:** Run synthetic HTTP integration tests covering:
  * **Boot warming & cold `503` search:** Boot retries (`5s`/`25s` ±20% jitter, aborting on `*BlockError`/4xx/`429`/`503`, bypassing `feedGlobalLimiter`), cold `/v1/search` disk-first lookup, and HTTP `503` (`upstream_unavailable`, `Retry-After: 5`) triggering one `feedFlight` fetch.
  * **Warm restart & O(1) `n/<feedID>/<22hex>` recovery:** Zero upstream calls when within `FeedFreshTTL`, O(1) `n_<22hex>.dat.gz` load + `NavTokenLRU` re-hydration on LRU miss, stale `CanonicalURL` conditional `304` revalidation, and `410 browse_token_expired` on evicted pages or legacy pages with an empty `CanonicalURL`.
  * **OPDS 2.0 browse, inline groups & empty-page pagination:** Nested `groups`, synthetic `g/<feedID>/<parentPageKey>/<groupIdx>` inline groups, cursor validation, and **Load more** rendering on empty EPUB pages with non-empty `nextCursor`.
  * **Scoped `field_*` search & adaptive Filter UI parity:** Filter-only and scoped `field_*` searches excluding `Samples`/`atom-rss` merges and returning valid `facets[]` and scoped `search` metadata.
  * **`/v1/content` OPDS 2.0 EPUB download:** Streaming `FormatOPDS2` EPUB downloads (including items inside `InlineGroups`) and durable `workId` resolution.
  * **Cooldown, probe CLI & structured stdout logging:** Per-host `429`/`503` cooldown + 1-probe half-open recovery + stale cache fallback, companion `longmorse-epub-probe` CLI text/`--json`/exit codes, and `stdout` `ERROR` `"ssrf_blocked"` vs. `WARN` per-limiter `upstream_rate_limited` / `upstream_concurrency_timeout` log assertions.

--------------------------------------------------------------------------------

*Drafted with EGM*
