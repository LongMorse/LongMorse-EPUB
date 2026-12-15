# LongMorse-EPUB — Technical Design Document

*   **Status:** Approved (Phase 1); Draft (Phase 2)
*   **Date:** 2026-12-15
*   **Scope:** Public external LongMorse `server plugin` + `client plugin` Web Worker (`manifest.id: "epub"`, MIT-licensed)
*   **Parent Design & Contract Target:** [LongMorse Technical Design (`docs/designs/longmorse.md`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/longmorse.md) and Four-Part Plugin Contract v1 (`docs/designs/plugin-contract.md` in `LongMorse`)

--------------------------------------------------------------------------------

## Problem & Overview

Reading ebooks in `.epub` format inside LongMorse requires browser-side ZIP decompression and XHTML/ToC parsing because `server core` and `client core` never ship archive or markup parsers, and `client plugin` Web Workers run offline (`connect-src 'none'`). At the same time, paid catalog feeds (such as credentialed OPDS catalogs) add unnecessary cost and core-auth complexity when users already possess local `.epub` files or want free public ebook feeds.

`LongMorse-EPUB` solves this in two clean, self-contained phases:

1.  **Phase 1 — Stripped-Down, Zero-Egress Local & Bundled Sample EPUB Plugin:**
    *   Runs strictly on `longmorse_internal` (`internal: true`, zero outbound internet access, zero disk cache needed).
    *   Ships an embedded ES-module Web Worker supporting **offline local `.epub` file imports** (`Sources -> Import Local File`) AND **1–2 small embedded public-domain sample `.epub` files** served via `/v1/browse` and `/v1/content/*`, exercising both `parseLocalFile` and `parseStream` (and full `longmorse-tck` content checks) out of the box.
    *   Parses Standard Ebooks' clean semantic EPUB 3 conventions (`epub:type`, `nav.xhtml`, poetry markup) **and includes EPUB 2 `toc.ncx` navigation fallback** from day one, structured cleanly inside `web/epub/` so broader third-party EPUB markup quirks can be augmented incrementally.
2.  **Phase 2 — Operator-Allowlisted Public RSS / Atom Feed Browsing:**
    *   Attaches `default` outbound bridge network (alongside `longmorse_internal`) and a host-backupable cache volume (`:rw,U,Z`) to browse operator-allowlisted public RSS/Atom ebook feeds—defaulting to known free public sources (Standard Ebooks **New Releases** Atom feed and Project Gutenberg feeds)—without opening arbitrary user-supplied URLs or SSRF risk.
    *   Uses short feed caching (`1h` default) with conditional `Cache-Control: no-cache` refresh, stale fallback only on upstream error/rate limit, and a shared bounded LRU `.epub` cache (`512MiB` default).

--------------------------------------------------------------------------------

## Goals & Non-Goals

### Goals
*   Ship Phase 1 cleanly against `LongMorse` core (`manifest.id: "epub"`, `displayName: "EPUB Books"`, `requiresAuthenticatedUser: false`, `FROM scratch` `USER 65532:65532`, zero host ports, zero outbound internet on `longmorse_internal` only), paired with 3 small core archive-worker bugfixes noted under [Deployment, Configuration & Core Dependencies](#deployment-configuration--core-dependencies).
*   Exercise both local imports (`localExtensions: [".epub"]` -> `parseLocalFile`) and streamed remote downloads (`browse: true`, `/v1/content/samples/{slug}` -> `parseStream`) in Phase 1 using 1–2 small public-domain `.epub` samples embedded from `samples/`.
*   Isolate all EPUB parsing inside a standalone, zero-LongMorse-import TypeScript module (`web/epub/`) wrapped by a thin `web/worker.ts` LongMorse adapter (`emitDocument` / `emitAck` 1-in-flight backpressure, zero bare npm specifiers):
    *   Streaming ZIP Central Directory + selective text-only `DecompressionStream("deflate-raw")` enforcing `<= 50 MiB` compressed, `<= 150 MiB` cumulative decompressed text bytes (actual stream count), `<= 2,000` entries, and `META-INF/encryption.xml`-parsed DRM rejection.
    *   `htmlparser2` (`xmlMode: true` with prefix-stripped local-name matching for XML metadata/OPF/`toc.ncx`/`encryption.xml`; HTML mode `{ xmlMode: false, recognizeSelfClosing: true }` for `nav.xhtml` and chapter XHTML/HTML) parsing `container.xml` -> OPF -> **EPUB 3 `nav.xhtml` primary + EPUB 2 `toc.ncx` fallback**.
    *   Semantic `<body>`-scoped block mapping (`epub:type` roles, headings, dividers, `z3998:poem`/`verse` poetry, `table`/`li`/leaf-`div` support, `900 KiB` serialized JSON splitting with sub-block fallback, and clean `parseComplete.catalogTree` hierarchy so `client core` derives `topBarNavDepth: 0 | 1 | 2`), followed by an augmentation pass for third-party EPUB quirks.
*   Extend in Phase 2 to operator-allowlisted public RSS/Atom feed browsing (including Standard Ebooks New Releases and Project Gutenberg defaults), short `1h` feed TTL with `Cache-Control: no-cache` conditional refresh and stale-on-error fallback, shared backup-safe `0644` atomic bounded LRU `.epub` disk cache, and miss-only upstream rate limits.
*   Validate conformance with standalone `cmd/longmorse-tck` and offline deterministic unit/fixture tests covering both `nav.xhtml` (EPUB 3) and `toc.ncx` (EPUB 2) books (`testdata/epubs/`).

### Non-Goals
*   **Credentialed or paid OPDS catalogs (`clientAuth`):** Excluded; defer OPDS/Patron auth to dedicated plugins (`LongMorse-StandardEbooks` design remains archived separately).
*   **Arbitrary user-entered feed URLs:** Phase 2 accepts only a static operator-configured feed/host allowlist so public deployments never create an open SSRF proxy.
*   **Footnote presentation & inline audio keying:** Deferred indefinitely until footnote UX is designed; inline `noteref` superscripts are stripped from keyed text runs, and separate endnote sections receive `role: "backmatter"` so `autoAdvance` stops cleanly before them.
*   **Non-EPUB ebook formats, DRM & visual rendering:** Kindle `.azw3`, Kobo `.kepub.epub`, DRM-encrypted EPUBs, fixed-layout comics, and OCR/image rendering are out of scope.

--------------------------------------------------------------------------------

## Repository & Extraction-Ready Module Layout

Matching sibling LongMorse plugins while isolating EPUB parsing for future package extraction:

```text
LongMorse-EPUB/
├── README.md
├── Makefile                        # lint, test, build, container, clean, hygiene
├── Containerfile                   # Multi-stage builder -> FROM scratch (65532:65532)
├── deploy/
│   ├── podman-compose.yml          # Phase 1 starter Compose stack (longmorse_internal-only)
│   └── examples/
│       └── plugins.json            # Starter core plugin registry entry ("epub")
├── samples/                        # 1-2 small public-domain .epub files embedded in Phase 1
│   └── embed.go                    # //go:embed *.epub
├── testdata/
│   └── epubs/                      # Test-only EPUB 3 (nav.xhtml) & EPUB 2 (toc.ncx) fixtures (not embedded)
├── cmd/
│   └── longmorse-epub/             # Server CLI entrypoint
├── internal/
│   ├── samples/                    # Embedded sample catalog discovery & OPF metadata summary
│   ├── server/                     # /v1/* HTTP handlers, manifest, browse, content, /v1/client/*
│   ├── feeds/                      # [Phase 2] Operator-allowlisted Atom/RSS feed parser & normalizer
│   ├── cache/                      # [Phase 2] Backup-safe 0644 atomic feed + EPUB LRU disk cache
│   ├── limiter/                    # [Phase 2] Per-user, global, & concurrency upstream protection
│   ├── upstream/                   # [Phase 2] Host allowlist HTTP client
│   └── config/                     # Env / feed-allowlist configuration
├── web/
│   ├── embed.go                    # //go:embed dist/worker.js
│   ├── epub/                       # Extraction-ready TS EPUB parser (ZERO LongMorse core/worker imports)
│   │   ├── zip.ts
│   │   ├── package.ts
│   │   ├── toc.ts
│   │   └── xhtml.ts
│   └── worker.ts                   # Thin LongMorse ClientToWorkerMessage / WorkerToClientMessage adapter
└── docs/
    ├── designs/
    ├── development/
    ├── plans/
    ├── self-hosting/
    └── ephemeral/
```

*   **Sample vs. Test Fixture Separation:**
    *   `samples/` holds compact public-domain `.epub` files shipped inside the Phase 1 binary via `//go:embed` (initially `fall_of_the_house_of_usher_pg932.epub` and `metamorphosis_pg5200.epub`, `~268 KB` total—both Project Gutenberg EPUB 2.0 books that immediately exercise `toc.ncx` fallback, cover wrapper skipping, `#fragment` NCX matching, and Gutenberg XHTML in Phase 1). Keep total embedded sample size small (for example `<= 1–2 MiB` combined) to avoid bloating the container image.
    *   `testdata/epubs/` (kept with `.gitkeep` initially) is reserved for test-only EPUB 3 (`nav.xhtml`) and EPUB 2 (`toc.ncx`) regression fixtures that should not be embedded into the production binary, alongside programmatic minimal synthetic ZIP/EPUB fixtures generated in unit tests for boundary and failure cases (`> 50 MiB`, `> 2,000` entries, `> 150 MiB` cumulative uncompressed abort, DRM `encryption.xml`, and `> 1 MiB` chapter splitting).

--------------------------------------------------------------------------------

## Standalone `web/epub/` Parser Architecture & Augmentation Path

`web/epub/` depends strictly on standard Web Worker APIs (`DecompressionStream`, `TextDecoder`, `Blob`/`File`/`ArrayBuffer`) and `htmlparser2`, importing nothing from LongMorse so it can be reused or extracted into a standalone TypeScript library cleanly later.

### Phase 1 Baseline (`web/epub/` + `web/worker.ts`)

1.  **Streaming ZIP Reader (`web/epub/zip.ts`):**
    *   Reads End-of-Central-Directory (`min(size, 65557)` backward scan enforcing `eocdOffset + 22 + commentLen === size` and `cdOffset + cdSize <= eocdOffset`) and Central Directory headers first (over transferred `ArrayBuffer` for `parseStream`, or incremental `Blob.slice` chunks for `parseLocalFile`), checking `0x02014b50` CD entry signatures, per-entry buffer bounds (`cursor + 46 + nameLen + extraLen + commentLen <= cdBytes.byteLength`, `cursor === cdBytes.byteLength`), multi-disk archives (`diskNumber !== 0`, `cdStartDisk !== 0`, `entriesOnDisk !== totalEntries`), and ZIP64 sentinels (`0xFFFF` / `0xFFFFFFFF` in EOCD or any CD entry) with `invalid_format` rather than `DataView` `RangeError`.
    *   Checks **compressed archive size `<= 50 MiB`** (`52,428,800` bytes) and **central-directory entry count `<= 2,000`** upfront before any decompression (both emitting `limit_exceeded`, alongside `150 MiB` cumulative uncompressed bytes).
    *   **Path normalization & safety:** Decode raw Central Directory filenames via UTF-8 (`{ fatal: true }`), ignoring explicit zero-byte directory entries ending in `/` (e.g., `META-INF/`, `OEBPS/`, `OEBPS/CSS/`), and rejecting non-zero-byte entries ending in `/`, Unix symlinks (`versionMadeBy >> 8 === 3` with mode `0o120000`), leading `/`, empty `//` segments, `..` or `.` segments, backslashes `\`, NUL bytes, and duplicate entry names with `invalid_format` (never applying `decodeURIComponent` to raw CD filenames). Separately resolve relative OPF `manifest/@href` and ToC `src` URIs against their parent directory (stripping `#fragment`/`?query`, resolving `../` cleanly within archive root, wrapping `decodeURIComponent` in `try/catch` -> `invalid_format`).
    *   **Data descriptors, Per-Entry Caps & Selective Streaming Decompression:** Reads compressed/uncompressed sizes and compression methods strictly from the Central Directory while cross-checking `lfhOffset + 30 <= cdOffset`, Local File Header signature (`0x04034b50`), flags (bits `0`/`6` rejected), matching compression method, exact bounds (`payloadStart + cd.compressedSize <= cdOffset`), Stored (`0`) size equality (`compressedSize === uncompressedSize`), and LFH payload offset (`fileNameLength + extraFieldLength`) for bit-3 (`0x0008`) data descriptors. **Skips all non-textual assets (images, fonts, audio, CSS) before decompression**, enforcing per-entry uncompressed caps (`container.xml <= 64 KiB`, `encryption.xml <= 256 KiB`, OPF `<= 4 MiB`, `nav.xhtml`/`toc.ncx <= 8 MiB`, spine XHTML `<= 16 MiB`) and counting **actual decompressed output bytes** on every chunk across every read against the **`150 MiB`** (`157,286,400` bytes) cumulative cap (`limit_exceeded`). Feeds `DecompressionStream("deflate-raw")` via a pull-based `64 KiB`-chunk `ReadableStream` with `pipeThrough` and `reader.cancel()` cleanup in `finally`, decoding through a single persistent `TextDecoder("utf-8", { fatal: true })` (`{ stream: true }`), yielding asynchronously every few chunks on Stored (`0`) entries so `cancelImport` isn't starved, mapping corrupt-stream `TypeError`s to `invalid_format`, and emitting `unsupported_encoding` for methods other than `0`/`8` or missing `DecompressionStream("deflate-raw")`.
    *   **DRM check (`META-INF/encryption.xml`):** Rejects ZIP general-purpose bit flags `0` / `6` (`invalid_format`). Looks up `META-INF/encryption.xml` case-insensitively (`<= 256 KiB`); when present, parses it with `htmlparser2` (`xmlMode: true`) using an explicit strict tag-balance stack (rejecting mismatched/unclosed tags, nested `<EncryptedData>`, or multiple `<EncryptionMethod>` children; requiring root local-name `encryption`, `>= 1` `<EncryptedData>`, valid archive-root `<CipherReference URI="...">`, and `<EncryptionMethod Algorithm="...">` strictly allowlisted to IDPF `http://www.idpf.org/2008/embedding` or Adobe `http://ns.adobe.com/pdf/enc#RC` font obfuscation on non-structural/non-spine files, failing closed with `invalid_format` otherwise). Evaluates encrypted URIs in two stages: immediately against `META-INF/container.xml`, then against the resolved OPF, `nav.xhtml`/`toc.ncx`, and all spine paths prior to decompressing them.
2.  **OPF Metadata & Navigation (`web/epub/package.ts`, `web/epub/toc.ts`):**
    *   Parses XML metadata (`META-INF/container.xml`, OPF `<package>`, `toc.ncx`, `META-INF/encryption.xml`) using `htmlparser2`'s SAX `Parser` (`xmlMode: true`, never importing `WritableStream`) with **local-name matching** (stripping any XML namespace prefix like `opf:`, `dc:`, `ncx:` before `:`). Extracts `dc:title`, `dc:creator`, `dc:language`, `<manifest>` (`<= 2,000` items), `<spine toc="...">` (`ncxId`), and `<spine>` `itemref`s (deduplicated by resolved archive path, `<= 2,000`). When multiple `<dc:title>` elements exist (such as Standard Ebooks main + subtitle + full title), prefers the entry targeted by `<meta refines="#id" property="title-type">main</meta>`, falling back to the first `<dc:title>`. Joins multiple `<dc:creator>` elements with `", "`. Validates and normalizes `<dc:language>` against BCP-47 (`^[a-zA-Z]{2,3}(-[a-zA-Z0-9]{2,8})*$`, converting underscores like `en_US` -> `en-US`), falling back to `languageHint` (only if valid BCP-47) else `"en"` with a non-fatal warning.
    *   Parses **EPUB 3 `nav.xhtml`** (`properties="nav"`, `epub:type="toc"` and `epub:type="landmarks"`) using `htmlparser2` `Parser` (`{ xmlMode: false, recognizeSelfClosing: true }`) as primary ToC (capping ToC nodes `<= 10,000` and nesting depth `<= 32` iteratively), and **falls back cleanly to EPUB 2 `toc.ncx`** (via `<spine toc="...">` or first `application/x-dtbncx+xml`, parsing `<navMap>`/`<navPoint>`) whenever `nav.xhtml` is absent or empty. If both `nav.xhtml` and `toc.ncx` are missing, falls back to OPF `<spine>` order (deriving unit titles from `<title>`, first `<h1>`, or filename) with a warning.
    *   **ToC `#fragment` deduplication, group construction & OPF `linear="no"`:** Both Standard Ebooks (`toc.xhtml` entries such as `#quatrain-1`..`#quatrain-101` inside one spine file) and Project Gutenberg (`toc.ncx` entries pointing multiple `#pgepubid*` anchors into one HTML file) use fragment links. Skip external-scheme URIs (`http://`, `https://`, `mailto:`, etc.) and `#`-only fragment links cleanly; otherwise strip `#fragment` when matching ToC entries to OPF spine items and emit **one readable unit per spine file** (using the first matching ToC label, falling back to XHTML `<title>` or spine filename, capping total emitted units `<= 5,000`)—never duplicating chapters per intra-file anchor. If a parent ToC group links directly to a readable spine file *and* has child entries, promote the parent file as the first child `"unit"` inside that group; prune any group with zero readable child units after dedup/empty-skipping. Reconcile the raw hierarchical ToC tree after spine extraction finishes so skipped/non-playable spine files drop cleanly and split `-part-N` chapters expand into sibling unit nodes. Include any readable unlisted spine items in OPF `<spine>` order, and append OPF `<spine>` items marked `linear="no"` last with `role: "backmatter"`.
3.  **Semantic XHTML Extraction & `<= 1 MiB` Splitting (`web/epub/xhtml.ts`):**
    *   **Skip empty / divider-only / image-only / nav-only spine files:** Skip spine documents whose manifest item has `properties="nav"` whenever their `<body>` contains only `<nav>` markup (no non-`<nav>` readable prose, poetry, list, or table content); if non-`<nav>` readable content is present alongside `<nav>`, strip `<nav>` elements with `epub:type` containing `toc`, `landmarks`, or `page-list` (or `role="doc-toc"`) and assign `role: "frontmatter"`. Also skip any spine document yielding zero playable text blocks (such as Project Gutenberg `wrap0000.html` cover-image wrappers, divider-only pages, or image-only titlepages) with a warning; if *zero* playable units remain across the entire EPUB, emit `parseError` (`invalid_format`).
    *   **HTML parser mode & `<body>` scoping:** Parses chapter XHTML/HTML using `htmlparser2` with **`{ xmlMode: false, recognizeSelfClosing: true }`** so both unclosed EPUB 2 void tags (`<br>`, `<hr>`, `<img>`, `<meta>`, `<link>`) and XHTML self-closing non-void tags (`<title/>`, `<script/>`, `<style/>`, `<svg/>`, `<a id="..."/>`, `<span/>`) close safely without swallowing subsequent text. Tracks element nesting using balanced `elementDepth` + `*StartDepth` markers (or per-tag stack flags) so nested generic elements (`<div hidden><div>...</div> exposed</div>`, nested `<nav>`) cannot prematurely exit skip/hidden/poetry mode. Extracts content strictly inside `<body>` (ignoring `<head>`, `<title>`, `<style>`, `<script>`, `<noscript>`, `<template>`, `[hidden]`, and `[aria-hidden="true"]`, while capturing `<head><title>` text for unit-title fallback).
    *   **Roles, Project Gutenberg Boilerplate Separation & `LongMorseDocument` fields:** Assigns `role` (`"frontmatter" | "bodymatter" | "backmatter"`, defaulting omitted roles to `"bodymatter"`) with strict precedence: (1) file-level `nav.xhtml` landmarks, (2) explicit `<body>` `epub:type` tokens (including `"frontmatter"`, `"bodymatter"`, `"backmatter"`), (3) single primary top-level `<section>` only when `<body>` declares no role (never letting nested `<section>` tags such as child epigraphs/footnotes override chapter role). Splits Project Gutenberg boilerplate containers (`#pg-header` / `.pg-boilerplate.header` -> `"frontmatter"`, `#pg-footer` / `.pg-boilerplate.footer` -> `"backmatter"`) and falls back to in-band `*** (START|BEGINNING) OF (THE|THIS) PROJECT GUTENBERG ... ***` / `*** END OF (THE|THIS) PROJECT GUTENBERG ... ***` markers into distinct `frontmatter`/`backmatter` units so opening a Gutenberg EPUB skips directly to the body and `autoAdvance` stops before the license. Classifies leading heading-only EPUB 2 titlepages (without explicit role, prior to any `bodymatter` prose/poetry) as `"frontmatter"`. Backmatter tokens (`endnotes`, `footnotes`, `rearnotes`, `colophon`, `copyright-page`, `afterword`, `appendix`, `glossary`, `bibliography`, `index`) map to `"backmatter"`; frontmatter tokens (`cover`, `titlepage`, `halftitlepage`, `imprint` unless `<body>` specifies `backmatter`, `toc`, `dedication`, `epigraph`, `foreword`, `preface`, `introduction`) map to `"frontmatter"`. Sets `schemaVersion: 1`, `parserVersion: 1`, **omits `header`** (avoiding double-keying leading `<h1>` chapter titles), sets deterministic `blockId` (`b-0001`, `b-0002`, ... per unit), and records non-fatal fallbacks in `warnings`.
    *   Maps `<h1..h6>` -> `"heading"` (`level: 1..6`, including headings inside poetry containers), `<hr>` and Standard Ebooks scene-break markers (`<hr>`, `<p class="asterism">`, explicit spacer breaks—never `<p>` emptied only because `<img>`/`<svg>`/`noteref` was stripped) -> `"divider"`, poetry (`<p>` inside `epub:type~="z3998:poem"` / `z3998:verse` splitting `<br>`-separated lines including `<span>`-wrapped lines) -> `"poetry"` line arrays, `<p>` -> `"prose"`, and `<blockquote>` -> `"prose"` only when containing direct inline text (processing child `<p>`/poetry blocks normally without flattening).
    *   Extracts `<table>` rows (`<tr>`, joining non-empty `<th>`/`<td>` cells with `" — "` into `"prose"` blocks), list items (`<li>`, `<dt>`, `<dd>` -> `"prose"` blocks), and leaf `<div>` blocks containing direct text (not wrapping nested block tags).
    *   **Deferred footnotes & non-text:** Strips inline `[epub:type~="noteref"]` and `[role="doc-noteref"]` elements (and surrounding `<sup>` wrappers when only containing a noteref) until footnote presentation is designed, and drops `<img/>`, `<svg/>`, and visual fallback markup cleanly.
    *   **Unit splitting (`<= 1 MiB` hard cap):** Splits long chapters cleanly at paragraph boundaries targeting **`900 KiB` serialized UTF-8 JSON** (accounting for document envelope and `warnings[]`, verified `<= 1,048,576` bytes), with a deterministic sub-block fallback split (by poetry line -> sentence -> word/UTF-8 byte boundary) if any single block exceeds the unit budget. Split units use sequential `-part-1`, `-part-2` IDs (never `#part-N`, keeping `unitId`s URL-safe).
4.  **Thin Worker Adapter & `parseComplete.catalogTree` Contract (`web/worker.ts`):**
    *   Implements `ClientToWorkerMessage` (`parseStream`, `parseLocalFile`, `emitAck`, `cancelImport`), checks `contentType` (`application/epub+zip` / `application/zip`) on `parseStream` and `.epub` / non-empty checks on `parseLocalFile`, awaits `emitAck` for `1`-in-flight backpressure, and **immediately rejects pending `emitAck` waits and cancels active `ReadableStream` readers** on `cancelImport` (`parseError` `cancelled`).
    *   **IndexedDB keying & `topBarNavDepth` (`worker_host.ts` / `idb.ts` compliance):** Because IndexedDB `documents` is keyed by `["pluginId", "parserVersion", "unitId"]` (without `workId`), standardize `workIdPrefix = metadata.workId || \`local:${importId}\`` so every `unitId` is scoped deterministically (`${workIdPrefix}/u-${spineIdxPadded}-${slug}[-part-${k}]`), and every `CatalogTreeNode.nodeId` is unique (`${workIdPrefix}/u-${spineIdxPadded}-${slug}[-part-${k}]` for units, `${workIdPrefix}/g-${groupIdxPadded}-${slug}` for groups).
        *   **On `parseLocalFile`:** `core` passes no `workId`/`workTitle` in `metadata` and uses `fallbackWorkId = "local:<importId>"`, `fallbackWorkTitle = ""`. Therefore `web/worker.ts` MUST **omit `workId`** on every `CatalogTreeNode` in `parseComplete.catalogTree` (inheriting `"local:<importId>"` so `library_works`/`catalog_nodes`/`documents` align cleanly for deletion) and MUST **explicitly set `workTitle`** (normalized OPF title, falling back to `file.name` without `.epub`).
        *   **On `parseStream`:** Preserve `metadata.workId` (omit `workId` if absent) and set `CatalogTreeNode.workTitle` to `metadata.workTitle || normalizedOpfTitle || fallbackTitle` (so cross-device `hydrateThreadWork` without `nodeHint` never persists `""`); always **omit `CatalogTreeNode.pluginRef`** (so `worker_host.ts` inherits `"samples/<slug>"` or item key for remote streams, or `file.name` for local files—never substituting a split `unitId`).
        *   **`topBarNavDepth` & 2-level `catalogTree` rules:** Neither `CatalogTreeNode`, `LongMorseDocument`, nor `WorkerToClientMessage` defines `topBarNavDepth` (`client core` computes it from `catalogTree` via `resolveEffectiveTopBarNavDepth`, and derives `orderIndex` from DFS order). Emit `catalogTree` in OPF `<spine>` order; keep `-part-N` splits as sibling `"unit"` children inside their parent level; flatten ToC trees deeper than `2` levels down to depth `2`; unwrap single-group (`=== 1`) trees to depth `1`; emit `"group"` parents **only** when `>= 2` non-empty Parts/Volumes remain after dedup (depth `2`), wrapping **every** ungrouped contiguous unit run into a synthetic `"group"` (`"Front Matter"` for leading frontmatter, `"Back Matter"` for trailing backmatter, or a synthetic section group for ungrouped `bodymatter`/unlisted runs) so **zero units have `parentId: null` at depth `2`** (matching `buildTopBarNavModel`). Set `role` and `byteSizeEstimate` on every `CatalogTreeNode`.
    *   Compiled via `esbuild` (`--bundle --format=esm --platform=browser --target=es2022 --minify --legal-comments=none`) in the multi-stage `Containerfile` / `Makefile` into a single zero-bare-specifier ES module bundle (`web/dist/worker.js`) embedded into Go (`//go:embed`).

### Planned Augmentation Pass for General Third-Party EPUBs (Post-Phase 1)
Once Phase 1 works end-to-end against `samples/` and initial `testdata/epubs/` fixtures, expand `web/epub/` cleanly without breaking core contracts:
*   **OPF `<guide>` semantic fallback:** Map EPUB 2 `<guide><reference type="..."/></guide>` entries to `frontmatter`/`bodymatter`/`backmatter` when `epub:type` and EPUB 3 landmarks are absent.
*   **Non-semantic block heuristics:** Support `<br><br>` pseudo-paragraph breaks, `<center>`/`class="chapter"` pseudo-headings, and legacy CSS-class poetry conventions.
*   **Legacy encoding recovery:** Detect XML/meta encoding declarations (`ISO-8859-1` / `windows-1252`) when legacy EPUB 2 content files are not UTF-8.

--------------------------------------------------------------------------------

## Plugin Contract v1 Surface (`/v1/*`)

### 1. `GET /v1/healthz` & `GET /v1/manifest`
*   `GET /v1/healthz` -> `200 OK { "status": "ok" }`.
*   `GET /v1/manifest` supports `ETag` / `If-None-Match` (`304 Not Modified`):

```json
{
  "apiVersion": 1,
  "id": "epub",
  "version": "0.1.0",
  "displayName": "EPUB Books",
  "minCoreDocumentSchemaVersion": 1,
  "maxCoreDocumentSchemaVersion": 1,
  "requiresAuthenticatedUser": false,
  "capabilities": {
    "browse": true,
    "search": false,
    "workOutline": false,
    "localExtensions": [".epub"],
    "userCleanup": false
  },
  "clientPlugin": {
    "entry": "/v1/client/worker.<hash>.js",
    "sha256": "<64-hex>",
    "assets": ["/v1/client/worker.<hash>.js"]
  }
}
```
*(In Phase 2, `capabilities.search` may be enabled to filter allowlisted feed items, or remain `false` while feeds are browsed by source.)*

### 2. `GET /v1/browse?node={id}&cursor={c}`
*   **Phase 1 (`samples/`):**
    *   `internal/samples/` scans embedded `samples/*.epub` files strictly (ignoring `.gitkeep` / non-`.epub` files), validates each filename stem as a strict slug (`^[a-z0-9][a-z0-9_-]*$`, failing fast at startup on duplicate slugs or corrupt/unreadable sample archives), and extracts `<dc:title>`, `<dc:creator>`, and normalized BCP-47 `<dc:language>` in-memory via Go `archive/zip` + `encoding/xml` (matching `title-type="main"`, `", "`-joined creators, and `"en"` fallback if non-BCP-47).
    *   Root browse (`node` empty) returns the embedded samples sorted by title as Library-addable `"unit"` `BrowseNode`s (`id: "samples/<slug>"`, `kind: "unit"`, `title: "<Title>"`, `libraryEntry: true`, `acquisition: "download"`, `contentType: "application/epub+zip"`, `workId: "samples/<slug>"`, `workTitle: "<Title>"`, optional `subtitle: "<Author>"` omitted when absent, optional `language: "<bcp47>"`, `byteSizeEstimate: <bytes>`). Malformed `?node`/`?cursor` (or non-empty `?cursor`) returns `400 invalid_request`; valid non-empty `?node` returns `404 not_found` in Phase 1.
*   **Phase 2 (Samples + Allowlisted Feeds):**
    *   Root browse places `samples` **first** as a `"group"` node (`libraryEntry: false`) so `longmorse-tck`'s first-group descent stays deterministic offline even when `EPUB_ENABLE_FEEDS=true`, followed by `"group"` nodes for enabled allowlisted feeds (`standardebooks-new`, `gutenberg-today`, etc.), drilling down into paginated `BrowseNode` `"unit"` lists (`libraryEntry: true`, `acquisition: "download"`, `contentType: "application/epub+zip"`).

### 3. `GET /v1/content/{workRef...}`
*   **Phase 1:** Maps `samples/<slug>` strictly onto the embedded `samples/` archive map (`Content-Type: application/epub+zip`, `Cache-Control: private, max-age=86400`), returning `400 invalid_request` on invalid syntax or `404 not_found` for unknown slugs.
*   **Phase 2:** Continues serving `samples/<slug>`, and maps `<feedId>/<itemKey>` onto allowlisted feed targets cleanly without relying solely on volatile in-memory feed items (so Added Library books never `404` after rotating off rolling feeds or restarting containers): resolve deterministic validated IDs onto `allowedHosts[]` (e.g., strict Gutenberg numeric ID `^[0-9]+$` / Standard Ebooks slug `^[a-z0-9-]+/[a-z0-9-]+(/[a-z0-9-]+)?$`) backed by a persistent `/cache/feeds/` item-URL index for general feeds. Uses `singleflight` (`context.WithoutCancel`) on cache misses, checks the shared `.epub` disk cache first, verifies `<= 50 MiB` + ZIP magic bytes (`PK\x03\x04`) before disk commit, and streams `application/epub+zip` into `client core`'s Web Worker.

### 4. `GET /v1/client/{path...}`
*   Computes the 64-hex `sha256` hash of embedded `web/dist/worker.js` bytes dynamically at Go startup (`manifest.clientPlugin.entry = "/v1/client/worker.<16hex>.js"`), and serves `/v1/client/worker.<16hex>.js` (`Content-Type: application/javascript; charset=utf-8`, `Cache-Control: public, max-age=31536000, immutable`, `X-Content-Type-Options: nosniff`). Unknown paths return `404 not_found`.

### 5. Planned `GET /v1/help` (`capabilities.help`)
*   Once `LongMorse` core implements [In-App Help & Plugin Documentation (`help-and-documentation.md`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/help-and-documentation.md) (`HelpDocument.schema.json`, `longmorse-tck help compile`, `GET /plugins/{id}/api/help`, and eager IndexedDB help caching), `LongMorse-EPUB` will declare `"help": true` under `manifest.capabilities` and serve pre-compiled `HelpDocument` JSON (`<= 64 KB`, `ETag`/`304`, honoring `X-LongMorse-Language` with `"en"` fallback) on `GET /v1/help`.
*   Help content (`docs/user/help.en.md` / `help.es.md`, compiled at build time via `longmorse-tck help compile`) will document local `.epub` importing, sample/feed browsing, DRM/non-EPUB limitations, and clear instructions (linking to `https://github.com/LongMorse/LongMorse-EPUB/issues`) on how to file bug reports for EPUBs that fail to load or parse incorrectly without uploading copyrighted files.

### Error Envelope & Status Codes
Dispatch `/v1/*` manually in `ServeHTTP` (avoiding Go `http.ServeMux` automatic `301` redirects and plain-text `404`/`405` responses). All HTTP error responses return the canonical Plugin Contract v1 JSON envelope `{"error": {"code": "<code>", "message": "<human message>"}}`:

| Status | Error `code` | Phase | Trigger Condition |
| :--- | :--- | :--- | :--- |
| `400` | `invalid_request` | 1 & 2 | Malformed `?node`/`?cursor`, invalid uncleaned/`%2F` path, or invalid `{workRef}` syntax |
| `404` | `not_found` | 1 & 2 | Unknown sample/feed item, non-empty `?node` in Phase 1, or unknown `/v1/client/*` asset |
| `405` | `method_not_allowed` | 1 & 2 | HTTP method other than `GET` or `HEAD` (includes `Allow: GET, HEAD`) |
| `429` | `rate_limited` | 2 | Per-user or global upstream miss limiter tripped (includes `Retry-After`) |
| `502` | `upstream_error` | 2 | Non-200/304 upstream feed/EPUB error, blocked redirect/SSRF IP, XML > `4 MiB` or parse error, or corrupt/`> 50 MiB` EPUB (falls back to stale cache on prior hit) |
| `504` | `upstream_timeout` | 2 | Upstream fetch or outbound semaphore wait exceeded deadline (falls back to stale cache on prior hit) |

--------------------------------------------------------------------------------

## Phase 2: Allowlisted RSS / Atom Browsing, Caching & Refresh

### 1. Static Operator Feed Allowlist & Built-In Public Defaults
Phase 2 never fetches arbitrary user-supplied URLs. Operators start with vetted built-in public feeds (overridable/extensible via static `:ro` config such as `EPUB_FEEDS_FILE`):

| Feed ID | Title | Feed URL | Format & EPUB Link Selection | Allowed Hosts |
| :--- | :--- | :--- | :--- | :--- |
| `standardebooks-new` | Standard Ebooks — New Releases | `https://standardebooks.org/feeds/atom/new-releases` | Atom XML (`application/atom+xml`); select `application/epub+zip` Compatible `.epub` (exclude `_advanced.epub`, `.kepub.epub`) | `standardebooks.org` |
| `gutenberg-today` | Project Gutenberg — Recent Releases | `https://www.gutenberg.org/cache/epub/feeds/today.rss` *(or OPDS Atom `https://www.gutenberg.org/ebooks/search.opds/` if richer EPUB links needed; probe live)* | RSS 2.0 / Atom XML; map entry book ID or acquisition link to `.epub3.images` / `.epub.noimages` (`application/epub+zip`) | `www.gutenberg.org` |

*(Adding extra public RSS/Atom feeds later requires adding `(id, title, feedUrl, allowedHosts[])` in static config, rejecting non-HTTPS schemes, non-`443` ports, embedded `userinfo`, wildcard hosts, and the reserved feed ID `"samples"` at startup. URLs on config, parsed feed items, and up to `<= 3` HTTPS redirects require exact lowercase host match in `allowedHosts[]`, empty/`443` port, empty `userinfo`, plus a `net.Dialer` `Control` check normalizing via `netip.Addr.Unmap()` and rejecting any non-global-unicast, loopback, RFC1918, IPv4/IPv6 link-local (`169.254.0.0/16`, `fe80::/10`), ULA (`fc00::/7`), CGNAT (`100.64.0.0/10`), unspecified (`0.0.0.0/8`, `::/128`), or multicast IP post-DNS.)*

### 2. Short Feed Cache, `Cache-Control: no-cache` Refresh & Shared EPUB Cache
*   **Short feed TTL (`EPUB_FEED_FRESH_TTL=1h`), bounded XML reads & persistent feed cache:** Upstream RSS/Atom responses are capped at `<= 4 MiB` via `io.LimitReader(resp.Body, 4*1024*1024+1)`. Parsed feed data and bounded item-URL index entries persist under `/cache/feeds/` (`0644` atomic `.dat.gz` + `.meta.json`), budgeted separately (`16 MiB` cap, unaffected by `EPUB_CACHE_MAX_BYTES=off`) so EPUB cache eviction never wipes rolling-feed item-URL resolution.
*   **Refresh behavior (`Cache-Control: no-cache`):** When `server core` forwards `Cache-Control: no-cache` (for browser reload / Sources **Refresh**), Phase 2 bypasses the fresh-TTL short-circuit and runs a conditional upstream fetch (`If-None-Match` / `If-Modified-Since`) with `singleflight` (`context.WithoutCancel`):
    *   Upstream `200` / `304`: updates cached feed metadata (`fetchedAt`, `etag`) and returns fresh `BrowseResponse` (`Cache-Control: private, max-age=3600`).
    *   Upstream error, timeout, or rate limit: when a cached feed exists, falls back to the cached feed (`Cache-Control: private, no-store`) cleanly without invalid schema fields (`BrowseResponse` omits `warnings`).
*   **Split proxy deadlines & separate semaphores:** Each upstream request shares a **single combined deadline** (covering semaphore wait + HTTP request + full body read) aligned strictly with `LongMorse` core's proxy timeouts: `EPUB_FEED_UPSTREAM_TIMEOUT=7s` (`0 < d < 10s`, completing well inside core's `10s` `ProxyMetadataTimeout` on `/v1/browse`) and `EPUB_CONTENT_UPSTREAM_TIMEOUT=20s` (`0 < d < 30s`, completing inside core's `30s` `ProxyContentIdleTimeout` on `/v1/content/*`), backed by separate feed (`1`) and EPUB (`1`) outbound semaphores so feed refreshes never stall behind large `50 MiB` EPUB downloads.
*   **Shared backup-safe EPUB disk cache (`EPUB_CACHE_DIR=/cache`, `EPUB_CACHE_MAX_BYTES=512MiB` default, `off` supported):** Identical `0755` dir / same-dir `*.tmp` -> `Sync()` -> `Close()` -> `Chmod(0644)` -> `Rename()` atomic layout under `:rw,U,Z` as `LongMorse-BibleGateway`, sweeping `*.tmp > 5m`, tracking explicit UTC `lastAccessAt` throttled `<= 1/hr`. Miss-only rate limits enforce global caps for all callers and per-user caps whenever `X-LongMorse-User-Id` is non-empty (skipping per-user limits on anonymous `"public"` browsing so one anonymous caller cannot exhaust a shared bucket, while enforcing global caps).

--------------------------------------------------------------------------------

## Deployment, Configuration & Core Dependencies

*   **Phase 1 Container, Compose Stack & `LongMorse` Core Bugfixes:** Configure `EPUB_LISTEN_ADDR` (`:8083`) and `EPUB_ENABLE_FEEDS` (`false` default, fail-closed), attach `longmorse-epub` strictly to `longmorse_internal` (`internal: true`), `FROM scratch` (`65532:65532`), no host ports, no `/cache` volume required, and ship starter [podman-compose.yml](../../deploy/podman-compose.yml) + [plugins.json](../../deploy/examples/plugins.json) (`"visibility": "public"` — or `"authenticated"` / `"admin-gated"`). While Phase 1 needs zero schema/API changes in `LongMorse`, contract review surfaced three small core fixes needed for multi-unit `parseStream`/`parseLocalFile` archives (all three now implemented and committed on `LongMorse` `main` at `a13df36`, `9bc1ae5`, and `6af5873`, leaving zero remaining core prerequisites for Phase 1):
    1.  Skip `ensureRemoteWorkOutline` and archive container `BrowseNode` merging in `getUnitListForActiveWork` / `mergeWorkUnitsForNavigation` when a `clientPlugin` work has unpacked `catalog_nodes` whose `unitId !== pluginRef` (avoiding a phantom `samples/<slug>` first chapter in `#top-bar`, which relies on EPUB `unitId`s never equaling `pluginRef`).
    2.  Filter `res.catalogNodes` to `kind === "unit" && unitId` before `selectDefaultUnitNode` in `handleImportLocalFile` (fixing auto-open of Part/Volume `group`-nested local EPUBs).
    3.  Prefer exact `unitId === node.id` before `selectDefaultUnitNode` across `pluginRef === node.id` matches when reopening from Sources (retaining thread position).
*   **Phase 2 Core Dependency (`LongMorse`):** Phase 2's hard-refresh cache revalidation relies on `Cache-Control: no-cache` forwarding in `LongMorse` `internal/pluginproxy` + the Sources **Refresh** control in `web/` (already specified in `LongMorse` `docs/designs/plugin-contract.md` and `docs/plans/client-ui-and-state.md`).
*   **Plugin Help Core Dependency (`LongMorse`):** Contributing plugin help (`capabilities.help: true` and `GET /v1/help`) waits on `LongMorse` implementing [In-App Help & Plugin Documentation (`docs/designs/help-and-documentation.md`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/help-and-documentation.md) (`HelpDocument.schema.json`, `longmorse-tck help compile`, core help proxy, and **Help & About** rendering). Phase 1 ships cleanly without it.
*   **Phase 2 Container & Env Reference:** Extends the `longmorse-epub` service in `podman-compose.yml` to attach `default` alongside `longmorse_internal` (matching `LongMorse/deploy/podman-compose.yml`), mounts `./cache/epub:/cache:rw,U,Z`, and exposes `EPUB_LISTEN_ADDR` (`:8083`), `EPUB_ENABLE_FEEDS` (`false` default -> `true` in Phase 2), `EPUB_FEEDS_FILE`, `EPUB_CACHE_DIR` (`/cache`), `EPUB_FEED_FRESH_TTL` (`1h`), `EPUB_CACHE_MAX_BYTES` (`512MiB`), `EPUB_CACHE_INACTIVE_TTL` (`off`), `EPUB_FEED_UPSTREAM_TIMEOUT` (`7s`), `EPUB_CONTENT_UPSTREAM_TIMEOUT` (`20s`), and rate-limit knobs.

--------------------------------------------------------------------------------

## Testing & Empirical Verification Plan

### Phase 1 Offline Verification
1.  **Fixture coverage (`testdata/epubs/` + `samples/` + generated synthetic ZIPs):**
    *   Embedded `samples/` (`fall_of_the_house_of_usher_pg932.epub`, `metamorphosis_pg5200.epub`): verifies EPUB 2 `toc.ncx` fallback, `wrap0000.html` cover skipping, `#fragment` NCX matching, leaf-`<div>` extraction, and both `parseStream` and `parseLocalFile`.
    *   Curated `testdata/epubs/` (added as fixtures are assembled) & programmatic synthetic ZIP/EPUB builders in unit tests: verifies EPUB 3 `nav.xhtml`, `epub:type` `frontmatter`/`bodymatter`/`backmatter`, `z3998:poem`/`z3998:verse`, `<table>` row extraction, `noteref` stripping, `> 50 MiB` compressed cap, `> 2,000` entries cap, ZIP bomb `> 150 MiB` cumulative uncompressed abort, `META-INF/encryption.xml` DRM rejection, and `> 1 MiB` chapter paragraph-boundary splitting.
2.  **`cmd/longmorse-tck`:** Run offline against `longmorse-epub` (`--url http://127.0.0.1:8083`), validating `/v1/manifest`, `/v1/browse`, `/v1/content/*` streaming ZIP payload, and `/v1/client/*` SHA-256 hash + zero bare ESM specifiers.
3.  **End-to-End Browser Verification:** Load into `longmorse-core` compose stack, verify both **Sources -> Add** (embedded samples via `parseStream`) and **Sources -> Import Local File** (`.epub` via `parseLocalFile`).

### Phase 2 Empirical Probes (`[⚠️ UNVERIFIED]` Before Feed Parser Implementation)
*   `[⚠️ UNVERIFIED]` **Standard Ebooks New Releases (`https://standardebooks.org/feeds/atom/new-releases`):** Confirm exact Atom XML elements, Compatible `.epub` `application/epub+zip` link rel/href pattern, `ETag`/`Last-Modified` headers, and acceptable `User-Agent`.
*   `[⚠️ UNVERIFIED]` **Project Gutenberg Feeds (`https://www.gutenberg.org/cache/epub/feeds/today.rss` & `https://www.gutenberg.org/ebooks/search.opds/`):** Inspect live RSS vs. OPDS Atom payload structure, determine the cleanest `.epub` download URL resolution without extra HTML scraping, and confirm `ETag`/`Last-Modified` and rate-limit posture.
