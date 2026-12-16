# LongMorse-EPUB — Phase 2 Implementation Plan (Allowlisted Public Feeds, Search, Disk Cache & Core Pagination)

*   **Status:** Proposed Implementation Plan (Pass-1 Audit Fixes Applied)
*   **Date:** 2026-12-16
*   **Design Reference:** [LongMorse-EPUB Technical Design Document](../designs/longmorse-epub.md)
*   **Sibling Patterns:** `LongMorse-BibleGateway` (`internal/limiter`, `internal/config`), `LongMorse` (`web/`, `contracts/`, `internal/tck/`)

--------------------------------------------------------------------------------

## Overview & Sequencing

Phase 2 upgrades `LongMorse-EPUB` from offline samples-only browsing to **operator-allowlisted public RSS/Atom catalog browsing, search, and cached EPUB delivery**, paired with a co-requirement in `LongMorse` core (`nextCursor` / **Load more** pagination in Sources UI).

Live probes on 2026-12-16 verified that:
*   Standard Ebooks' free `.epub?source=feed` links serve an HTML patron appeal page rather than `application/epub+zip`, and Gutenberg's `today.rss` is empty on quiet days, so neither belongs in automated built-in defaults.
*   Project Gutenberg's open OPDS/Atom feeds (`ebooks/search.opds/?sort_order=downloads`, `?sort_order=release_date`, and `?query=...`) return clean `25`-item Atom pages with `<link rel="next" ... start_index=...>`, and `.epub.noimages` (`~609 KB` vs `24.8 MB` for `.epub3.images`) streams `application/epub+zip` from `www.gutenberg.org`.

Execute Milestones 0–6 in order:

```
Milestone 0 (LongMorse core)         -> Sources UI `nextCursor` / Load more pagination + unit tests (separate core commit)
Milestone 1 (LongMorse-EPUB config)  -> Env vars, split limiters/timeouts, built-in Gutenberg feeds, `EPUB_FEEDS_FILE` validation
Milestone 2 (LongMorse-EPUB net)     -> `internal/upstream` (SSRF dialer control + redirect allowlist + streaming) & `internal/limiter`
Milestone 3 (LongMorse-EPUB feeds)   -> `internal/feeds` (`gutenberg-opds` + generic `atom-rss` parsers, canonical cursors)
Milestone 4 (LongMorse-EPUB cache)   -> `internal/cache` (os.OpenRoot `0644` atomic browse/item/EPUB disk caches + in-mem search LRU)
Milestone 5 (LongMorse-EPUB server)  -> `/v1/browse`, `/v1/search`, `/v1/content/*`, `no-cache` refresh, `Containerfile`, Compose & docs
Milestone 6 (Verification)           -> Offline `httptest` TCK-mirror suite, CLI `longmorse-tck`, Compose smoke test
```

--------------------------------------------------------------------------------

## Milestone 0 — Core Co-Requirement: Sources UI `nextCursor` Pagination (`LongMorse` Repository)

*   **Scope:** `LongMorse` core (`web/` only; Go `internal/pluginproxy` already forwards `cursor` query parameters and `contracts/` already defines `nextCursor?: string` in `BrowseResponse.schema.json`).
*   **Files to modify:**
    1.  `LongMorse/web/src/core/storage.ts`:
        *   Extend `buildPluginBrowseParams(..., parentId?: string, query?: string, cursor?: string): URLSearchParams` to set `params.set("cursor", cursor)` when `cursor` is non-empty.
    2.  `LongMorse/web/src/ui/app.ts`:
        *   Change `handleBrowsePlugin(pluginId, parentId, query, noCache = false, cursor?: string): Promise<BrowseResponse>` so it passes `cursor` to `buildPluginBrowseParams` and returns `{ nodes: res.nodes, nextCursor: res.nextCursor }` from `http.searchPlugin` / `http.browsePlugin`.
        *   On browse responses, pass `append = Boolean(cursor)` into `this.recordBrowseNodes(pluginId, parentId, res.nodes, append)` so `cursor` appends deduplicated `unit` nodes to `this.remoteWorkUnits` instead of overwriting page 1.
        *   Update `NavDrawerController`'s `onBrowsePlugin` wiring (`app.ts:525-526`) AND `reloadActiveUnitForVariantChange` (`app.ts:2529-2534`) so `reloadActiveUnitForVariantChange` unwraps `.nodes` before calling `pickMatchingVariantUnit` / `.filter(...)`.
    3.  `LongMorse/web/src/ui/drawer_nav.ts`:
        *   Update `NavDrawerCallbacks.onBrowsePlugin` to return `Promise<BrowseResponse>`.
        *   Track `private browseNextCursor: string | null = null`, `private browseLoadingMore = false`, `private browseLoadMoreError: string | null = null`, and monotonic `private browseRequestSeq = 0` alongside `browseNodes`.
        *   Clear `this.browseQuery = ""` in both breadcrumb button handlers (`567-570`) and non-library-entry / `libraryEntry` group **Browse** button handlers (`635-638`, `670-673`) before calling `loadBrowse(..., undefined, ...)`.
        *   In `loadBrowse(pluginId, parentId, query, noCache = false, cursor?: string)`:
            *   If `cursor` is set and `(this.browseLoading || this.browseLoadingMore)`, return early (ignore duplicate **Load more** clicks).
            *   Increment `const seq = ++this.browseRequestSeq`.
            *   When `!cursor` (initial browse, folder drill, breadcrumb click, search submit, **Refresh catalog**, `invalidateBrowseCache`): set `this.browseLoading = true`, `this.browseLoadingMore = false`, `this.browseError = null`, `this.browseLoadMoreError = null`, `this.browseNextCursor = null`, `this.browseStale = false`. On completion (`seq === this.browseRequestSeq`), replace `this.browseNodes = res.nodes` and set `this.browseNextCursor = res.nextCursor || null`; on error set `this.browseError` and `this.browseNodes = []`.
            *   When `cursor` is non-empty (**Load more**): set `this.browseLoadingMore = true` and `this.browseLoadMoreError = null` (keeping already rendered `this.browseNodes` visible). On completion (`seq === this.browseRequestSeq`), append `[...this.browseNodes, ...res.nodes]` deduplicated by `node.id` and update `this.browseNextCursor = res.nextCursor || null`. On error (`seq === this.browseRequestSeq`), keep existing `this.browseNodes` and `this.browseNextCursor` untouched and set `this.browseLoadMoreError` (never setting `this.browseError`).
            *   In `finally`, update loading flags and re-render only when `seq === this.browseRequestSeq` (switching sources/folders increments `browseRequestSeq`, preventing stale page-2 responses from mutating the active view).
        *   In `renderBrowseResults`:
            *   Render `this.browseNodes` whenever `!this.browseLoading && !this.browseError && this.browseNodes.length > 0`.
            *   Below the node list, if `this.browseLoadMoreError`, render an inline `<p class="field-error">` with `this.browseLoadMoreError`.
            *   If `!this.browseLoading && !this.browseError && this.browseNextCursor`, render a secondary button below (`"Load more"` / `"Cargar más"`, or `"Loading…"` / `"Cargando…"` and `disabled = true` while `this.browseLoadingMore` is true) calling `loadBrowse(plugin.id, this.browseQuery ? undefined : topCrumb?.id, this.browseQuery, false, this.browseNextCursor)`.
    4.  `LongMorse/web/test/core/storage_i18n.test.ts` & `LongMorse/web/test/ui/drawer_nav.test.ts`:
        *   Update existing `onBrowsePlugin` mocks in `drawer_nav.test.ts` to return `{ nodes: [...] }`.
        *   Add tests verifying `buildPluginBrowseParams` encodes `cursor`, clicking **Load more** sends `cursor=nextCursor` while keeping folder/search context, failed **Load more** keeps page 1 visible with retryable **Load more**, breadcrumb/folder navigation clears `browseQuery`, stale in-flight page-2 completions are ignored after folder navigation, and switching folders / clicking **Refresh catalog** resets `nextCursor`.
*   **Verify & Commit (separate `LongMorse` core commit before Phase 2 container testing):**
    *   Run `npm run typecheck && npm run build && npm test && make hygiene` in `LongMorse`, then stop for review and commit.

--------------------------------------------------------------------------------

## Milestone 1 — Configuration & Static Feed Allowlist (`LongMorse-EPUB/internal/config`)

*   **Files to modify:**
    *   `internal/config/config.go`
    *   `internal/config/config_test.go`
*   **Environment Variables & Validated Defaults:**
    *   `EPUB_LISTEN_ADDR`: default `":8083"` (integer port `1..65535`).
    *   `EPUB_ENABLE_FEEDS`: strictly `""`, `"false"`, or `"true"` (case-insensitive; `"false"` default; rejects `"1"`, `"0"`, etc.).
    *   `EPUB_FEEDS_FILE`: optional path to static `:ro` JSON feed-allowlist file overriding `DefaultFeeds()`. Syntax validated when non-empty (clean path, no NUL bytes, regular file `<= 1 MiB`); loaded strictly even when `EPUB_ENABLE_FEEDS=false` so misconfigurations fail fast at startup.
    *   `EPUB_CACHE_DIR`: syntax-validated unconditionally (clean non-empty path without NUL bytes, default `"/cache"`). Disk directories are created/opened **only** when `EPUB_ENABLE_FEEDS=true` so zero-egress Phase 1 deployments without a `/cache` mount continue working cleanly.
    *   `EPUB_FEED_FRESH_TTL`: duration string (`s/m/h`), default `"1h"`, hard bounds `1m <= d <= 24h` (`"off"` / `"0"` rejected).
    *   `EPUB_FEED_MIN_REFRESH_INTERVAL`: duration string (`s/m/h`), default `"60s"`, hard bounds `10s <= d <= 1h` (minimum cooldown before `Cache-Control: no-cache` can re-hit upstream on the same feed/search key).
    *   `EPUB_CACHE_MAX_BYTES`: dedicated case-insensitive size-unit parser (`B`, `KiB`, `MiB`, `GiB`, `KB`, `MB`, `GB`, positive integer) or `"off"` / `"never"` (`-> 0`, rejecting numeric `"0"` and `< 1 MiB` non-zero caps; default `"512MiB"`).
    *   `EPUB_CACHE_INACTIVE_TTL`: duration string supporting `s`/`m`/`h`/`d` (where `1d = 24h`) or `"off"` / `"never"` (default `"off"`; rejects numeric `"0"` and `<= 0`).
    *   `EPUB_FEED_UPSTREAM_TIMEOUT`: default `"7s"`, hard bounds `1s <= d < 10s` (strictly `< LongMorse` core's `10s` `ProxyMetadataTimeout`).
    *   `EPUB_CONTENT_UPSTREAM_TIMEOUT`: default `"20s"`, hard bounds `1s <= d < 30s` (strictly `< LongMorse` core's `30s` `ProxyContentIdleTimeout`).
    *   **Split miss-only rate-limit & concurrency knobs** (all must be `> 0`, matching `LongMorse-BibleGateway` validation discipline):
        *   Feeds & Search global limiter: `EPUB_FEED_GLOBAL_RATE_LIMIT_PER_MIN` (`12`), `EPUB_FEED_GLOBAL_RATE_LIMIT_BURST` (`15`), `EPUB_FEED_GLOBAL_MAX_MISSES_PER_HOUR` (`120`).
        *   Content (EPUB) global limiter: `EPUB_CONTENT_GLOBAL_RATE_LIMIT_PER_MIN` (`6`), `EPUB_CONTENT_GLOBAL_RATE_LIMIT_BURST` (`10`), `EPUB_CONTENT_GLOBAL_MAX_MISSES_PER_HOUR` (`60`).
        *   Authenticated per-user limiter: `EPUB_USER_RATE_LIMIT_PER_MIN` (`3`), `EPUB_USER_RATE_LIMIT_BURST` (`5`).
        *   Anonymous shared limiter: `EPUB_ANON_RATE_LIMIT_PER_MIN` (`2`), `EPUB_ANON_RATE_LIMIT_BURST` (`3`), `EPUB_ANON_MAX_MISSES_PER_HOUR` (`15`).
        *   Separate semaphores: `EPUB_FEED_MAX_CONCURRENCY` (`1`), `EPUB_CONTENT_MAX_CONCURRENCY` (`1`).
*   **Built-In Default Feeds (`DefaultFeeds()`):**
    1.  `id: "gutenberg-popular"`, `title: "Project Gutenberg — Popular"`, `format: "gutenberg-opds"`, `feedUrl: "https://www.gutenberg.org/ebooks/search.opds/?sort_order=downloads"`, `allowedHosts: ["www.gutenberg.org"]`.
    2.  `id: "gutenberg-latest"`, `title: "Project Gutenberg — Latest"`, `format: "gutenberg-opds"`, `feedUrl: "https://www.gutenberg.org/ebooks/search.opds/?sort_order=release_date"`, `allowedHosts: ["www.gutenberg.org"]`.
    *   Derive `HasGutenbergSearch`: `true` whenever at least one configured feed uses `format: "gutenberg-opds"` (disabled cleanly if an `EPUB_FEEDS_FILE` replaces defaults with generic `atom-rss`-only feeds).
*   **`EPUB_FEEDS_FILE` Schema & Validation (fail closed at startup):**
    *   Single JSON object schema `{"feeds": [...]}` decoded via `json.NewDecoder` with `DisallowUnknownFields()` plus trailing-token rejection (`dec.Decode(&extra)` must return `io.EOF`), capped at `1 MiB` before read, and requiring `len(feeds) >= 1`. Replaces `DefaultFeeds()`.
    *   Entry fields: `id`, `title`, `format` (`"gutenberg-opds" | "atom-rss"`), `feedUrl`, `allowedHosts`.
    *   `id` must match `^[a-z0-9][a-z0-9-]{0,62}$`, must be unique, and must NOT be `"samples"` or `"gutenberg"`.
    *   `title` must trim to `1..200` UTF-8 runes with no ASCII control characters (`< 0x20` or `0x7f`).
    *   `allowedHosts` must be non-empty; each host normalized lowercase (trailing `.` rejected) and validated against: `netip.ParseAddr(host) != nil` rejected (no raw IP literals), DNS label regex `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$` (`<= 253` bytes), and final TLD label must contain at least one `[a-z]` (rejecting numeric TLDs/octal tricks).
    *   When `format == "gutenberg-opds"`, require `allowedHosts` == `["www.gutenberg.org"]` and `feedUrl` host == `"www.gutenberg.org"`.
    *   `feedUrl` must pass `ValidateAllowedHTTPSURL(feedUrl, allowedHosts)` (scheme `"https"`, `Opaque == ""`, empty `User`, port empty/`"443"`, and no empty port colon).

--------------------------------------------------------------------------------

## Milestone 2 — Hardened Upstream Client & Miss-Only Limiters (`internal/upstream`, `internal/limiter`)

*   **Dependencies (`go.mod`):** Add `golang.org/x/sync` (`singleflight`) and `golang.org/x/time` (`rate`), matching `LongMorse-BibleGateway`.
*   **`internal/upstream` (`client.go` & `client_test.go`):**
    *   **URL validation (`ValidateAllowedHTTPSURL(rawURL string, allowedHosts map[string]struct{}) (*url.URL, error)`):**
        *   Reject empty URLs, whitespace/control chars, `u.Scheme != "https"`, `u.Opaque != ""`, non-nil `u.User`, `strings.Contains(u.Host, "@")`, trailing `:` (empty port syntax `https://host:/`), non-empty port other than `"443"`, trailing DNS dot on hostname, or normalized lowercase `Hostname()` missing from `allowedHosts`.
    *   **Post-DNS SSRF blocking (`net.Dialer.Control`):**
        *   Parse `netip.ParseAddrPort(address)`, normalize via `ip := ap.Addr().Unmap()`.
        *   Reject `!ip.IsGlobalUnicast()`, `ip.IsLoopback()`, `ip.IsPrivate()`, `ip.IsLinkLocalUnicast()`, `ip.IsLinkLocalMulticast()`, `ip.IsMulticast()`, `ip.IsUnspecified()`, plus explicit denied prefixes: `0.0.0.0/8` (RFC 1122 "this network"), `100.64.0.0/10` (CGNAT), `192.0.0.0/24` (IETF protocol), `192.0.2.0/24`, `198.51.100.0/24`, `203.0.113.0/24` (TEST-NETs), `198.18.0.0/15` (benchmarking), `240.0.0.0/4` (Class E), `64:ff9b::/96` and `64:ff9b:1::/48` (NAT64), `100::/64` (discard), `2001::/32` (Teredo), `2002::/16` (6to4), and `::ffff:0:0:0/96` (SIIT).
    *   **Hardened `http.Transport` & `http.Client`:**
        *   `http.Transport{DialContext: dialer.DialContext, Proxy: nil, DialTLSContext: nil, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, ForceAttemptHTTP2: true, ResponseHeaderTimeout: 0, IdleConnTimeout: 30 * time.Second}` (allowing test injection of a custom `RoundTripper` only in `_test.go` helpers, never via env flags).
        *   `http.Client{Transport: tr, Jar: nil, Timeout: 0, CheckRedirect: ...}` (per-request timeouts are governed by the caller's `ctx`).
        *   `CheckRedirect`: extract `allowedHosts` from a private `context.Context` key attached by `doWithAllowedHosts` (fail closed with `ErrRedirectBlocked` if absent); enforce `len(via) > 3` (allowing at most 3 redirect hops); run `ValidateAllowedHTTPSURL` on `req.URL`; strip `Referer`, `Cookie`, `Authorization`, and `X-LongMorse-*`; return typed `ErrRedirectBlocked` on any rejection (never `http.ErrUseLastResponse`).
    *   **`User-Agent`:** Passed via `Options.UserAgent` derived from `server.PluginVersion`: `"LongMorse-EPUB/0.1.0 (+https://github.com/LongMorse/LongMorse-EPUB)"`.
    *   **`FetchFeed(ctx, feedURL, allowedHosts, cond Headers{ETag, LastModified}) (FeedFetchResult, error)`:**
        *   Sends `If-None-Match` / `If-Modified-Since` if non-empty.
        *   On `304 Not Modified`: returns `NotModified: true`, preserving caller's prior `ETag` / `LastModified` if the `304` omits them.
        *   On `200 OK`: reads via `io.LimitReader(resp.Body, 4*1024*1024+1)`; returns `ErrFeedTooLarge` (`502 upstream_error`) if exceeded.
        *   Any other status code (including `429`) maps to `*UpstreamError` (`502 upstream_error`; timeouts map to `504 upstream_timeout`).
    *   **`FetchEPUBToFile(ctx, rawURL, allowedHosts, dst *os.File) (EPUBFetchResult, error)`:**
        *   Maps `404` to `ErrUpstreamNotFound`; any other non-`200` status maps to `*UpstreamError` (`502 upstream_error`).
        *   Fast-rejects `resp.ContentLength > maxEPUBBytes` (`50 MiB = 52,428,800` bytes) upfront before reading the body.
        *   Reads the first 4 bytes via `io.ReadFull` and verifies exact ZIP local-header magic `PK\x03\x04` immediately (rejecting HTML/interstitial bodies with `ErrInvalidEPUBPayload` -> `502 upstream_error`).
        *   Streams the remaining bytes directly into `dst` via `io.LimitReader` capped at `50 MiB` (`52,428,800 - 4` remaining bytes + 1 sentinel byte), returning `ErrEPUBTooLarge` (`502 upstream_error`) if exceeded — keeping peak RAM flat regardless of EPUB size or concurrent fetches.
*   **`internal/limiter` (`limiter.go` & `limiter_test.go`):**
    *   `UserLimiter`: bounded `4096`-user map with `1h` idle eviction.
    *   `GlobalLimiter`: atomic `Peek()` + `Allow()` mutex coordinating per-minute token bucket + UTC rolling 1-hour miss cap (zero quota consumed on rejection; computes exact `Retry-After` seconds `>= 1`). Reused for `feedGlobalLimiter`, `contentGlobalLimiter`, and `anonLimiter`.
    *   `Semaphore`: separate `feedSem` and `contentSem` instances.

--------------------------------------------------------------------------------

## Milestone 3 — Feed Parser & Paginated Normalizer (`internal/feeds`)

*   **Files to add:**
    *   `internal/feeds/feeds.go`
    *   `internal/feeds/feeds_test.go`
*   **Canonical Model (`FeedItem` & `ParsedPage`):**
    *   `FeedItem{WorkRef, Title, Subtitle, Language, ByteSizeEstimate, DirectEPUBURL}` (capped at `<= 1,000` entries per parsed feed; reject empty title, trim whitespace, truncate stored string fields safely on rune boundaries to `<= 1024` bytes to bound feed memory/disk size).
    *   `ParsedPage{SchemaVersion int, Items []FeedItem, NextCursor string}` (`SchemaVersion: 1`).
*   **Canonical Cursor Helpers (`ParseGutenbergCursor` / `ParseOffsetCursor`):**
    *   Gutenberg: match `^p([2-9]|[1-9][0-9]{1,3}|10000)$` (accepts `p2..p10000`; rejects `p1`, `p02`, `p+2`; empty `""` -> `1`). Invalid non-empty cursor -> `400 invalid_request`.
    *   Generic offset: match `^o([1-9][0-9]{0,5})$` (accepts `o1..o999999`; rejects `o0`, `o01`, `o+1`; empty `""` -> `0`). Invalid non-empty cursor -> `400 invalid_request`.
*   **1. `gutenberg-opds` Parser (`ParseGutenbergOPDS(xmlBytes []byte, currentStart int) (ParsedPage, error)`):**
    *   Uses Go `encoding/xml` on root `<feed>` (fail with `upstream_error` on malformed XML or non-`<feed>` root).
    *   Matches entry `<id>` strictly against `^https?://(?:www\.)?gutenberg\.org/ebooks/([1-9][0-9]{0,7})\.opds$` (skipping non-book Facebook/Bluesky/Mastodon/subjects entries).
    *   Extracts `Title = strings.TrimSpace(entry.Title)` (skip entry if empty), `Subtitle` = `", "`-joined trimmed `<author><name>` values if non-empty else trimmed `<content>` unless empty or matching `^[0-9]+ downloads$`, and optional valid BCP-47 `<dcterms:language>` if present.
    *   Emits `WorkRef = "gutenberg/" + bookID`.
    *   Extracts `<link rel="next" href="...">` `start_index` query parameter; if strictly in `[2, 10000]` and `> currentStart`, sets `NextCursor = "p" + strconv.Itoa(nextStart)`.
*   **2. Generic `atom-rss` Parser (`ParseGenericFeed(feedID, feedURL string, xmlBytes []byte, allowedHosts map[string]struct{}) ([]FeedItem, error)`):**
    *   Accepts Atom 1.0 `<feed>` or RSS 2.0 `<rss>` (`<channel><item>`), rejecting unexpected roots with `upstream_error`.
    *   Resolves relative enclosure/link URLs against `<feed>`/`<entry>` `xml:base` when valid relative/absolute URL, falling back to `feedURL`, then validates with `upstream.ValidateAllowedHTTPSURL(..., allowedHosts)`. Ignores HTML/XHTML links.
    *   **EPUB link tiering & tie-breaking (Atom 1.0):** Require `mime.ParseMediaType(link.Type) == "application/epub+zip"`. Partition candidates into Tier 1 (lowercase `u.Path` does NOT end in `_advanced.epub` or `.kepub.epub`) before Tier 2 (fallback `_advanced.epub`/`.kepub.epub` when no Tier 1 link exists). Within the winning tier, select strictly by relation rank: `rel="enclosure"` (1) > `rel="http://opds-spec.org/acquisition"` (2) > `rel=""` (3), breaking ties by first occurrence in XML order.
    *   **RSS 2.0:** Inspect `<enclosure>` with `type="application/epub+zip"`, applying the same Tier 1 preference and host check, extracting positive integer `length` into `ByteSizeEstimate`.
    *   Compute `itemKey = sha256Hex(resolvedURL.String())[:24]`, emit `WorkRef = feedID + "/" + itemKey`.
    *   **Pagination helper `SliceGenericPage(items []FeedItem, offset int) BrowsePage`:** Page size `25`. If `offset >= len(items)` (e.g., empty feed on `offset == 0`, or shrunken rolling feed on page 2+), returns empty non-nil `items` and empty `NextCursor` (`200 OK {"nodes": []}`); otherwise returns `items[offset : min(offset+25, len(items))]` and `NextCursor = "o" + strconv.Itoa(offset+25)` if more remain.

--------------------------------------------------------------------------------

## Milestone 4 — Backup-Safe Atomic Disk Cache (`internal/cache`)

*   **Files to add:**
    *   `internal/cache/cache.go`
    *   `internal/cache/cache_test.go`
*   **Directory & Isolation Architecture (symlink-free `os.OpenRoot`, host-backupable `0755`/`0644`):**
    *   Open cache root via `os.MkdirAll(rootDir, 0o755)` and `root, err := os.OpenRoot(rootDir)`. All file/directory operations use `root` / sub-roots (`feeds/browse`, `feeds/items`, `epubs/gutenberg`, `epubs/feeds`) so symlinks cannot escape `rootDir`.
    *   Strict path-segment validation (`^[a-z0-9][a-z0-9_-]*$` for feed/item segments and numeric Gutenberg IDs) on subdirectory components — avoiding `-`-delimiter collisions completely.
    *   **Three isolated budgets + search in-memory LRU:**
        1.  **Browse Feed Page Cache (`/cache/feeds/browse/<feedID>/<pageKey>.dat.gz` + `.meta.json`):** `pageKey` is `"index"` (for `atom-rss`) or `"p1".."p10000"` (for `gutenberg-opds`). `.dat.gz` stores gzipped JSON `feeds.ParsedPage` (`schemaVersion: 1`), always read through `io.LimitReader(zr, 4*1024*1024+1)`; corrupt/wrong-schema files are treated as cache misses and deleted. `.meta.json` exact schema: `{"etag":"...","lastModified":"...","fetchedAt":"...","lastAccessAt":"...","sizeBytes":123}` (`RFC3339Nano` UTC timestamps). Dedicated **`8 MiB`** cap, pruned LRU by `lastAccessAt`.
        2.  **Persistent Generic Item-URL Index (`/cache/feeds/items/<feedID>.json`):** **One** atomic JSON map file per generic feed (`{"entries": {"<itemKey>": {"url":"...","title":"...","lastAccessAt":"..."}}}`), capped at `<= 2,000` entries per feed and **`8 MiB`** total across feeds, pruned LRU by `lastAccessAt` (touched when an item appears in a live feed refresh OR is accessed for content download). Completely isolated from browse/search cache churn and unaffected by `EPUB_CACHE_MAX_BYTES=off`.
        3.  **Search LRU Cache (in-memory only):** Bounded `container/list` + `map` holding at most `64` entries and `<= 4 MiB` total encoded bytes, keyed by `<strings.ToLower(collapsedQuery)>\x00<canonicalCursor>` — zero disk writes or item-map eviction risk.
        4.  **EPUB Disk Cache (`/cache/epubs/gutenberg/<id>.epub` & `/cache/epubs/feeds/<feedID>/<itemKey>.epub` + `.meta.json`):** `.meta.json` fields: `{"workRef":"...","sourceHost":"...","sizeBytes":123,"fetchedAt":"...","lastAccessAt":"..."}`. Governed by `EPUB_CACHE_MAX_BYTES` (`512MiB` default, `0` = unlimited when `off`) and `EPUB_CACHE_INACTIVE_TTL`.
*   **Atomic Write Protocol & Streaming Cache Hits:**
    *   `CreateTempFile` creates a `*.tmp` file in the target subdirectory, streams/writes bytes -> `f.Sync()` -> `f.Chmod(0o644)` -> `f.Close()` -> `subRoot.Rename(tmpName, finalName)` (with mutex guarding metadata writes, throttled `lastAccessAt` updates `>= 1h`, and `Prune()`).
    *   When `MaxBytes > 0` and an EPUB exceeds `MaxBytes`, do NOT store it in `/cache/epubs/` (never share a mutable `*os.File` FD across `singleflight` waiters: track a `workRef`-scoped refcounted temp-file lease acquired before `DoChan` and released in `defer` on both completion and `r.Context().Done()`, give each waiter its own read-only FD via `subRoot.Open` / `io.NewSectionReader`, and unlink the temp file as soon as the producer and all active waiters reach refcount `0`).
    *   **EPUB cache hit (`OpenEPUB`):** Returns an open `*os.File` FD (`O_RDONLY`) + verified regular-file size + `sourceHost` after re-checking `f.Stat()`, validating `size <= 50 MiB` and leading 4 bytes `PK\x03\x04` (rewinding offset `0` before returning); corrupt/truncated cache entries unlink and fail open (triggering a fresh fetch). On `<feedID>/<itemKey>` hits, caller verifies `meta.SourceHost` is still in `feed.AllowedHosts` before serving.
    *   **Maintenance:** `SweepOrphanTempFiles(5 * time.Minute)` across browse, items, and epub directories; `Prune()` uses `slices.SortFunc` (`O(N log N)`).

--------------------------------------------------------------------------------

## Milestone 5 — Server Integration, Containerfile, Compose & Docs (`LongMorse-EPUB`)

*   **Files to modify:**
    *   `internal/server/server.go` & `internal/server/server_test.go`
    *   `cmd/longmorse-epub/main.go`
    *   `Containerfile`
    *   `deploy/podman-compose.yml`
    *   `docs/self-hosting/README.md` & `README.md`
*   **Server Details (`internal/server/server.go`):**
    1.  **Manifest & Version:** Keep `PluginVersion = "0.1.0"` and set `Capabilities.Search = true`. Keep `New(sampleEntries, workerJS)` thin wrapper around `NewWithOptions(Dependencies{...})` so `EnableFeeds=false` stays clean to construct in Phase 1 tests and `cmd/longmorse-epub`.
    2.  **Schema Invariants:** Initialize all `BrowseResponse.Nodes` to `make([]BrowseNode, 0)` (never `nil`/`null`). Populate required non-empty `WorkID` (`= ID`) and `WorkTitle` (`= Title`) on all `"group"` nodes (`samples`, `<feedID>`). Omit `Subtitle`, `Language`, `ContentType`, `ByteSizeEstimate`, `Acquisition` on group nodes (`LibraryEntry: &libFalse`). On `"unit"` feed nodes: `ID = item.WorkRef`, `Kind = "unit"`, `Title = item.Title`, `Subtitle = item.Subtitle`, `WorkID = item.WorkRef`, `WorkTitle = item.Title`, `Language = item.Language`, `ContentType = "application/epub+zip"`, `ByteSizeEstimate = item.ByteSizeEstimate`, `LibraryEntry = &libTrue`, `Acquisition = "download"`.
    3.  **`ServeHTTP` Routing & Deadlines:**
        *   Add route `case p == "/v1/search": s.handleSearch(w, r)`.
        *   Use `http.ResponseController`: set write deadline `time.Now().Add(9 * time.Second)` on `/v1/browse` and `/v1/search`, and refresh write deadline `25 * time.Second` per copy chunk when streaming `/v1/content/*` (with `http.Server.WriteTimeout = 0`).
        *   Handle `HEAD` cleanly on every endpoint (sending headers + `Content-Length`, skipping body writes cleanly).
    4.  **`GET /v1/browse` Exact Decision Tree:**
        *   Parse `?node` & `?cursor` (at most 1 each, else `400 invalid_request`).
        *   If `!EnableFeeds`: exact Phase 1 behavior (`cursor != ""` -> `400`; `node != ""` -> `400`/`404`; `node == ""` -> flat sample `"unit"` list).
        *   If `EnableFeeds`:
            *   `node == ""` (`cursor != ""` -> `400`): return `"samples"` `"group"` **first**, followed by enabled feeds in config order (`Cache-Control: private, max-age=300`).
            *   `node == "samples"` (`cursor != ""` -> `400`): return flat embedded sample `"unit"` list (`Cache-Control: private, max-age=300`).
            *   `node == "<feedID>"`: validate `feedID` (else `404 not_found`), validate canonical cursor for `feed.Format` (else `400 invalid_request`). Serve fresh browse cache (when `!effectiveNoCache`) with `Cache-Control: private, max-age=<remainingTTLSeconds>`. Otherwise run `serveLiveFeedOrSearch(...)`.
            *   Other `node` -> `404 not_found` (or `400` if invalid syntax).
    5.  **`GET /v1/search` Exact Decision Tree:**
        *   Parse `q` (required, trimmed `1..200` printable UTF-8 runes without ASCII control chars) and optional `cursor` (max 1 each, else `400 invalid_request`).
        *   Page 1 (`cursor == ""`): collect case-insensitive substring matches (`Title`, `Subtitle`, `ID`) from embedded `samples/` (plus cached generic `atom-rss` feeds from `/cache/feeds/browse/<feedID>/index.dat.gz` when `EnableFeeds == true`, without triggering live generic feed fetches).
        *   If `!EnableFeeds || !HasGutenbergSearch`: reject non-empty `cursor` with `400 invalid_request`; return local/cached matches (`Cache-Control: private, max-age=300`, `Nodes` initialized non-nil `[]`).
        *   If `EnableFeeds && HasGutenbergSearch`: validate cursor (`""` or `^p([2-9]|[1-9][0-9]{1,3}|10000)$`, else `400`). Check in-memory search LRU (enforcing anonymous `no-cache` ignore when fresh and `EPUB_FEED_MIN_REFRESH_INTERVAL` cooldown); on fresh hit prepend local sample + cached generic matches on page 1 (dedup by `BrowseNode.ID`) and return with `Cache-Control: private, max-age=<remainingTTLSeconds>`. On miss/allowed refresh, execute shared live pipeline below and return `502`/`504`/`429` consistently on cold failure (or stale search cache with `private, no-store` if present).
    6.  **Shared Upstream Fetch, Limiter Ordering & `singleflight` Pattern (Both Feeds/Search and Content):**
        *   **Step A (Outside `singleflight`, miss-only):** Determine caller class: if `userID := strings.TrimSpace(r.Header.Get("X-LongMorse-User-Id")) != ""`, check `userLimiter.Allow(userID)`; otherwise check `anonLimiter.Allow()`. Check `globalLimiter.Peek()`. On rejection, if stale cached browse/search exists return stale fallback (`Cache-Control: private, no-store`); on cold miss return `429 rate_limited` with `Retry-After` header.
        *   **Step B (`singleflight.DoChan` derived from server `bgCtx` canceled on shutdown, `timeout = FeedUpstreamTimeout` or `ContentUpstreamTimeout`):** Wait on `select { case res := <-ch: ... case <-r.Context().Done(): return }` so client disconnects don't abort a shared cache fill, while `SIGINT`/`SIGTERM` aborts cleanly.
        *   **Step C (Inside `singleflight`):** Re-check fresh cache (skipped ONLY when `effectiveNoCache` is `true`, preventing duplicate upstream fetches while allowing valid refreshes). Acquire semaphore (`feedSem` or `contentSem` using bounded `sfCtx`), then call `globalLimiter.Allow()` right before outbound HTTP (recording an extra `contentGlobalLimiter.Allow()` if Gutenberg triggers its `.epub3.images` `404` fallback, sharing the same single `20s` `sfCtx` and `contentSem` hold).
        *   **`no-cache` helper:** Ignore `Cache-Control: no-cache` completely if `X-LongMorse-User-Id == ""` or `strings.EqualFold(X-LongMorse-Role, "anonymous")` whenever a fresh cache entry exists, or if `now.Sub(fetchedAt) < minRefreshInterval`.
    7.  **`GET /v1/content/{workRef...}` Decision Tree:**
        *   `samples/<slug>` -> embedded sample bytes.
        *   If `EnableFeeds == false` -> `404 not_found` (`400` on invalid syntax).
        *   `gutenberg/<numericId>` (`^[1-9][0-9]{0,7}$`, when `HasGutenbergSearch` or any Gutenberg feed is configured):
            *   Check disk EPUB cache first (stream `*os.File` directly).
            *   Check bounded negative cache (`5m` TTL, max `256` entries) -> return cached deterministic `404 not_found` (`ErrUpstreamNotFound`) or `502 upstream_error` (`ErrEPUBTooLarge` / `ErrInvalidEPUBPayload`) without hitting upstream.
            *   Miss -> acquire refcounted passthrough lease (for `> MaxBytes`) + run `contentSingleflight` -> try `.epub.noimages`, on `404` try `.epub3.images` under same `sfCtx`/`contentSem` (charging `contentGlobalLimiter`). If `<= CacheMaxBytes` (or `off`), commit atomically to `/cache/epubs/` so each non-cancelled waiter opens its own `*os.File` FD via `cache.OpenEPUB(...)`; if `> CacheMaxBytes`, serve from per-waiter read-only temp FD and unlink when refcount reaches `0`. Cache ONLY deterministic `ErrUpstreamNotFound` (`404`), `ErrEPUBTooLarge`, or `ErrInvalidEPUBPayload` negatively (never cache transient `5xx`/`429`/timeout errors).
        *   `<feedID>/<itemKey>` (`feedID` in configured `atom-rss` feeds, `itemKey` `^[0-9a-f]{24}$`):
            *   Check disk EPUB cache first; re-verify cached `sourceHost` is in `feed.AllowedHosts` before streaming `*os.File`.
            *   Miss -> look up `itemKey` in `/cache/feeds/items/<feedID>.json` (`404 not_found` if absent), re-validate URL against `feed.AllowedHosts`, run `contentSingleflight`, verify `PK\x03\x04` & `<= 50 MiB`, commit/stream.
*   **`cmd/longmorse-epub/main.go`, `Containerfile`, Compose & Docs:**
    *   `main.go`: `WriteTimeout: 0`, create shutdown `bgCtx` canceled on signal and passed to `server`, start `15m` cache maintenance loop (`SweepOrphanTempFiles(5*time.Minute)` + `Prune()`) when `cfg.EnableFeeds` is `true`.
    *   `Containerfile`: add `apk add --no-cache ca-certificates` in builder; `COPY go.mod go.sum ./` + `go mod download`; `COPY --from=go-builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt`; add `ENV EPUB_CACHE_DIR="/cache"`; keep `ENV EPUB_ENABLE_FEEDS="false"` fail-closed.
    *   `deploy/podman-compose.yml`: update `longmorse-epub` service with `EPUB_ENABLE_FEEDS: "true"`, `EPUB_CACHE_DIR: "/cache"`, `./cache/epub:/cache:rw,U,Z`, and `networks: [default, longmorse_internal]` (with comments showing how to switch back to zero-egress `EPUB_ENABLE_FEEDS: "false"` + `longmorse_internal`-only).
    *   Update `docs/self-hosting/README.md` with full Phase 2 environment reference, `/cache` volume instructions, and static `EPUB_FEEDS_FILE` format.

--------------------------------------------------------------------------------

## Milestone 6 — Verification Plan

1.  **`LongMorse` Core Verification (Milestone 0):**
    *   `make lint && go test -race ./... && npm run typecheck && npm run build && npm test && make hygiene` in `LongMorse`.
2.  **Offline Unit & Integration Tests (`LongMorse-EPUB`):**
    *   Zero live network calls in `go test`. Use local `httptest.Server` / `httptest.NewTLSServer` + `_test.go` transport hooks:
    *   `internal/config/config_test.go`: env defaults, size-unit parsing (`512MiB`/`off`/`0`), `EPUB_FEEDS_FILE` `DisallowUnknownFields` + trailing token rejection, raw-IP/numeric-TLD/wildcard/port/non-Gutenberg `gutenberg-opds` rejections, timeout bounds, cache-dir-not-opened when `EPUB_ENABLE_FEEDS=false`.
    *   `internal/upstream/client_test.go`: full denied CIDR matrix (`0.0.0.1`, `100.64.0.1`, `64:ff9b::127.0.0.1`, `::ffff:169.254.169.254`, `192.0.2.1`, RFC1918, loopback), `CheckRedirect` (`<= 3` hops, cross-host rejection, header stripping, non-`ErrUseLastResponse`), `304` header preservation, `> 4 MiB` feed abort, `> 50 MiB` early `Content-Length` + stream abort, `PK\x03\x04` upfront check rejecting HTML `200 OK`, Gutenberg `.epub.noimages` `404` -> `.epub3.images` fallback.
    *   `internal/limiter/limiter_test.go`: `UserLimiter` eviction, `AnonLimiter` / `GlobalLimiter` `Peek`/`Allow` atomicity, zero quota leak, `feedSem`/`contentSem` independence.
    *   `internal/feeds/feeds_test.go`: Gutenberg OPDS filtering (Facebook/Bluesky/Mastodon/subjects/zero-ID skipped), subtitle fallback (`downloads` filtered out), generic Atom & RSS 2.0 EPUB link tiering (`_advanced.epub` fallback, relation tie-break, `feedURL` relative resolution), strict canonical cursor validation (`p1`/`o0`/`p02`/`o+1` -> `400`), shrunken-feed `o<offset>` -> empty `200`.
    *   `internal/cache/cache_test.go`: `os.OpenRoot` symlink rejection, `0755`/`0644` perms, `*.tmp` sweep, budget isolation (search LRU vs `8 MiB` browse vs `8 MiB` per-feed item map vs `EPUB_CACHE_MAX_BYTES`), corrupt/non-ZIP EPUB self-healing, `sourceHost` re-check on hit, `> MaxBytes` uncached passthrough, `slices.SortFunc` LRU + `InactiveTTL`.
    *   `internal/server/server_test.go`:
        *   Phase 1 parity when `EPUB_ENABLE_FEEDS=false` (including `/v1/search` offline sample matching & cursor rejection).
        *   Root `samples`-first ordering, `BrowseResponse.schema.json`-compliant group `workId`/`workTitle` and empty `"nodes": []`, browse/search pagination, `/v1/content/gutenberg/<id>` + `<feedId>/<itemKey>`, `HEAD` behavior, `no-cache` cooldown + anonymous `no-cache` bypass protection, `UserLimiter` cross-user `429` isolation, cold `429`/`502`/`504`, Gutenberg double-`404` -> `404` + negative cache, and stale fallback.
        *   **Offline Contract-Compliance Test (mirroring `LongMorse` `internal/tck` checks):** Against `httptest.NewServer(srv)` wired with `EPUB_ENABLE_FEEDS=true` and a test-injected mock TLS upstream transport in `server_test.go` (since Go prevents importing `LongMorse/internal/tck`), verify `/v1/healthz`, `/v1/manifest` (`ETag`/`304`), `/v1/browse` (`samples` first-group descent + pagination), `/v1/search?q=test`, `/v1/content/*` streaming, `/v1/client/*` SHA-256 + `nosniff`, and JSON conformance against `BrowseNode` required fields.
3.  **Build, Lint, Hygiene & CLI `longmorse-tck`:**
    *   `make lint && make test && make build && make hygiene` in `LongMorse-EPUB`.
    *   Run standalone `longmorse-tck --url http://127.0.0.1:8083` against `longmorse-epub` with `EPUB_ENABLE_FEEDS=false` (verifies zero-egress offline conformance cleanly against `/v1/search?q=test` as well as `/v1/browse` and `/v1/content/*`).
4.  **Host Container & Compose End-to-End Smoke Test:**
    *   Build `localhost/longmorse-core:local` and `localhost/longmorse-epub:local`, start Compose stack with `EPUB_ENABLE_FEEDS=true`, verify CLI `longmorse-tck` against the running container, then verify in the browser: Sources -> **Browse Source** (`samples`, `Project Gutenberg — Popular`, `Project Gutenberg — Latest`), **Load more** page 2, **Search**, **Refresh catalog** (`Cache-Control: no-cache`), and **Add** + play both an embedded sample and a `.epub.noimages` Gutenberg book.
