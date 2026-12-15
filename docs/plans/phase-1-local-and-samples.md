# Phase 1 Implementation Plan — Zero-Egress Local Import & Bundled Sample EPUBs

*   **Design Target:** [LongMorse-EPUB Technical Design](../designs/longmorse-epub.md) (`Phase 1` approved)
*   **Scope:** Standalone `web/epub/` parser library + thin `web/worker.ts` LongMorse worker + zero-egress Go plugin server (`cmd/longmorse-epub/`, `internal/config/`, `internal/samples/`, `internal/server/`) + container build & TCK verification
*   **Out of Scope (Phase 2):** Operator-allowlisted RSS/Atom feed browsing, upstream HTTP fetcher, disk cache (`internal/feeds/`, `internal/cache/`, `internal/limiter/`, `internal/upstream/`) — deferred to a separate plan pending live feed probes.
*   **Core Prerequisites:** Complete in `LongMorse` `main` (`a13df36` unpacked `clientPlugin` catalog dedup when `unitId !== pluginRef`, `9bc1ae5` `selectDefaultUnitNode` group filtering + local import title fallback, `6af5873` Sources **Open** `bodymatter` selection + thread position preservation). Phase 1 requires zero changes in `LongMorse`.

--------------------------------------------------------------------------------

## Milestone 1 — Repo Scaffolding, Tooling, Embeds & Container Packaging

### Deliverables
1. **Go tooling & metadata:**
   - `go.mod`: `module github.com/LongMorse/LongMorse-EPUB`, `go 1.27` (standard library only in Phase 1).
   - `.golangci.yml`: Match `LongMorse-BibleGateway` (`version: "2"`, standard linters + `bodyclose`, `errorlint`, `gocognit` min 15, `nestif` min 4, `nolintlint`, `rowserrcheck`, `sqlclosecheck`, `errcheck` type assertions/blank, `gofmt`, `_test.go` exclusions for `gocognit`/`nestif`).
   - `LICENSE`: MIT license.
   - `.gitignore`: Add `/dist-test/` alongside existing entries (`/longmorse-epub`, `*.out`, `.DS_Store`, `/cache/`, `/node_modules/`, `/web/node_modules/`, `/web/dist/`, `docs/ephemeral/*`, `!docs/ephemeral/.gitkeep`).
   - `.containerignore`: Exclude `.git`, `node_modules`, `web/node_modules`, `dist-test`, `web/dist`, `docs/ephemeral`, `cache`, `*.out`, `longmorse-epub`.
2. **Node/TypeScript build & test setup:**
   - `package.json` & committed **`package-lock.json`** (required by `npm ci` in `Containerfile`): `"type": "module"`, `"engines": { "node": ">=26.0.0" }`, `"dependencies": { "htmlparser2": "^10.0.0" }`, `"devDependencies": { "esbuild": "^0.25.0", "typescript": "~5.8.0", "@types/node": "^26.0.0" }` (pin exact resolved versions via `npm install`).
   - Scripts:
     - `"typecheck"`: `tsc --noEmit && tsc -p tsconfig.test.json --noEmit`
     - `"build:worker"`: `esbuild web/worker.ts --bundle --format=esm --platform=browser --target=es2022 --minify --legal-comments=none --outfile=web/dist/worker.js` (stripping library JSDoc comments so `tck.FindBareSpecifiers` never trips on comment examples).
     - `"test"`: `npm run build:worker && tsc -p tsconfig.test.json && node --test "dist-test/web/test/**/*.test.js"`
     - `"test:coverage"`: `npm run build:worker && tsc -p tsconfig.test.json && node --test --experimental-test-coverage --test-coverage-include="dist-test/web/epub/**/*.js" --test-coverage-include="dist-test/web/worker.js" "dist-test/web/test/**/*.test.js"`
   - **`tsconfig.json` (worker/library compile check — strict browser/WebWorker boundary, zero Node globals):**
     ```json
     {
       "compilerOptions": {
         "target": "ES2022",
         "module": "NodeNext",
         "moduleResolution": "NodeNext",
         "lib": ["ES2022", "WebWorker"],
         "types": [],
         "strict": true,
         "noEmit": true,
         "skipLibCheck": true
       },
       "include": ["web/epub/**/*.ts", "web/worker.ts"]
     }
     ```
     *(All relative TS imports across `web/epub/`, `web/worker.ts`, and `web/test/` MUST use explicit `.js` extensions for Node 26 `NodeNext` ESM resolution.)*
   - **`tsconfig.test.json` (Node 26 unit tests):** Extends `tsconfig.json` options with `"lib": ["ES2022", "WebWorker"]`, `"types": ["node"]`, `"noEmit": false`, `"outDir": "dist-test"`, `"rootDir": "."`, `"include": ["web/epub/**/*.ts", "web/worker.ts", "web/test/**/*.ts"]`.
3. **Go `//go:embed` packages:**
   - `samples/embed.go` (`package samplesembed`): `//go:embed *.epub` exposing `var FS embed.FS` (`samples/fall_of_the_house_of_usher_pg932.epub` and `samples/metamorphosis_pg5200.epub` are already committed in `samples/`, satisfying `//go:embed *.epub` from Milestone 1 onward).
   - `web/embed.go` (`package web`): `//go:embed dist/worker.js` exposing `var WorkerJS []byte`.
4. **`Makefile`:**
   - `web-build`: runs `npm run build:worker`.
   - `build`: depends on `web-build`; builds `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o longmorse-epub ./cmd/longmorse-epub`.
   - `test`: depends on `web-build`; runs `go test -race -count=1 -cover ./...`, `npm run typecheck`, and `npm test`.
   - `lint`: depends on `web-build`; checks `gofmt -l .`, `go vet ./...`, and `golangci-lint run ./...`.
   - `container`: `podman build -t localhost/longmorse-epub:local -f Containerfile .`
   - `clean`: `rm -rf longmorse-epub web/dist dist-test`
   - `hygiene`: checks tracked files against local path leakage regex `'([/]home/[A-Za-z0-9._-]+|[/]Users/[A-Za-z0-9._-]+|C:\\Users\\[A-Za-z0-9._-]+)'` matching sibling plugins.
5. **`Containerfile`:**
   - **Stage 1 (`docker.io/library/node:26-alpine` as `web-builder`):** `COPY package.json package-lock.json tsconfig.json ./`, `RUN npm ci`, `COPY web ./web`, `RUN npm run build:worker` -> `/src/web/dist/worker.js`.
   - **Stage 2 (`docker.io/library/golang:1.27-alpine` as `go-builder`):** Copy `go.mod`, `samples/`, `cmd/`, `internal/`, `web/embed.go`, and `--from=web-builder /src/web/dist/worker.js ./web/dist/worker.js`; build `CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/longmorse-epub ./cmd/longmorse-epub`.
   - **Stage 3 (`FROM scratch`):** Copy `/out/longmorse-epub` -> `/usr/local/bin/longmorse-epub`, `ENV PATH="/usr/local/bin:/usr/bin:/bin"`, `ENV EPUB_LISTEN_ADDR=":8083"`, `ENV EPUB_ENABLE_FEEDS="false"`, `USER 65532:65532`, `EXPOSE 8083`, `ENTRYPOINT ["/usr/local/bin/longmorse-epub"]`.
6. **Compose Deployment Starter (`deploy/`):**
   - `deploy/podman-compose.yml`: Starter rootless Podman Compose stack running `longmorse-core` + zero-egress `longmorse-epub` (`internal: true` `longmorse_internal` only, `EPUB_ENABLE_FEEDS: "false"`, matching `LongMorse/deploy/podman-compose.yml` volumes and allowlist conventions).
   - `deploy/examples/plugins.json`: Starter `plugins.json` registering `id: "epub"` at `http://longmorse-epub:8083` (`visibility: "public"`).

--------------------------------------------------------------------------------

## Milestone 2 — Extraction-Ready `web/epub/` Parser Library

All modules under `web/epub/` MUST have **zero imports from `LongMorse` or `../worker`**, zero Node built-in imports, and zero references to `self`/`postMessage`, relying strictly on standard Web Worker APIs (`DecompressionStream`, `TextDecoder`, `TextEncoder`, `Blob`/`File`/`ArrayBuffer`, `DataView`, `ReadableStream`) and `htmlparser2`'s SAX `Parser` (`import { Parser } from "htmlparser2"` — never `WritableStream`, which imports `node:stream`).

1. **`web/epub/types.ts`:**
   - `EpubErrorCode`: `"invalid_format" | "limit_exceeded" | "cancelled" | "unsupported_encoding"`.
   - `EpubError` (`extends Error` with `readonly code: EpubErrorCode`).
   - `EpubRole`: `"frontmatter" | "bodymatter" | "backmatter"`.
   - `EpubRun`: `{ kind: "text"; text: string }`.
   - `EpubBlock`: heading (`level: 1..6`, `runs`), prose (`runs`), poetry (`lines: EpubRun[][]`), or divider.
   - `EpubUnit`: `{ unitSlug: string; spineIndex: number; partIndex?: number; partCount?: number; title: string; role: EpubRole; language: string; byteSizeEstimate: number; blocks: EpubBlock[]; warnings: string[] }`, normalizing `unitSlug` deterministically to ASCII `[a-z0-9_-]` (`<= 64` chars, `"section"` fallback).
   - `EpubTocNode`: raw hierarchical node (`id: string; kind: "group" | "unit"; title: string; role?: EpubRole; unitSlug?: string; spineIndex?: number; partIndex?: number; partCount?: number; language?: string; byteSizeEstimate?: number; children?: EpubTocNode[]`).
   - `RandomAccessReader`: `{ readonly byteLength: number; readRange(offset: number, length: number): Promise<Uint8Array> }`.
   - `EpubParseOptions`:
     - `languageHint?: string` (caller language fallback when OPF `<dc:language>` is missing/invalid)
     - `fileNameHint?: string`
     - `maxUnitBytes?: number` (default `1_048_576`)
     - `targetUnitBytes?: number` (default `921_600` = `900 KiB`)
     - `measureUnitBytes?: (unit: EpubUnit) => number` (optional envelope-aware byte measurer injected by caller so `web/epub/` stays LongMorse-schema-agnostic)
     - `onUnit?: (unit: EpubUnit) => Promise<void> | void`
     - `signal?: AbortSignal`
     - `isCancelled?: () => boolean`
   - `EpubParseResult`: `{ title: string; creators: string[]; language: string; tocTree: EpubTocNode[]; warnings: string[]; units?: EpubUnit[] }` — omit `units` whenever `onUnit` is provided so streaming never retains full book RAM.
2. **`web/epub/zip.ts`:**
   - `createArrayBufferReader(buf: ArrayBuffer)` and `createBlobReader(blob: Blob)`.
   - Archive limits upfront: reject `byteLength < 22` (`invalid_format`); reject `byteLength > 52_428_800` (`50 MiB`, `limit_exceeded`).
   - EOCD scan: search backward within trailing `min(byteLength, 65_557)` bytes for signature `0x06054b50` verifying `eocdOffset + 22 + commentLen === byteLength`. Reject multi-disk archives (`diskNumber !== 0 || cdStartDisk !== 0 || entriesOnDisk !== totalEntries`) (`invalid_format`). Reject ZIP64 sentinels (`entriesOnDisk === 0xffff || totalEntries === 0xffff || cdSize === 0xffffffff || cdOffset === 0xffffffff`) (`invalid_format`). Verify `cdOffset + cdSize <= eocdOffset`.
   - Central Directory scan: reject `totalEntries > 2_000` (`limit_exceeded`). Verify `cdBytes.byteLength === cdSize`; for each of the `totalEntries` entries, verify `cursor + 46 <= cdBytes.byteLength`, check entry signature `0x02014b50` (`invalid_format`), verify `cursor + 46 + nameLen + extraLen + commentLen <= cdBytes.byteLength` before reading `DataView` fields or slicing names, and after all entries verify `cursor === cdBytes.byteLength` (`invalid_format`, never `RangeError`):
     - Reject per-entry ZIP64 extra-field sentinel sizes/offsets (`compressedSize === 0xffffffff || uncompressedSize === 0xffffffff || lfhOffset === 0xffffffff`).
     - Reject encrypted general-purpose bits `(flags & 0x0041) !== 0` (`bit 0` / `bit 6` -> `invalid_format`).
     - Reject Unix symlinks: `(versionMadeBy >> 8) === 3 && ((externalAttrs >>> 16) & 0o170000) === 0o120000` -> `invalid_format`.
     - Decode filename via `new TextDecoder("utf-8", { fatal: true })` (matching `longmorse-epub.md` per EPUB OCF UTF-8, rejecting invalid UTF-8 with `invalid_format`). Never call `decodeURIComponent` on raw CD paths.
     - Path normalization: strip `./` prefixes; reject leading `/`, `\`, NUL `\0`, `//` empty segments, `.` or `..` segments (`invalid_format`). If filename ends with `/` after trimming: accept and ignore **only** when `compressedSize === 0 && uncompressedSize === 0 && (compressionMethod === 0 || compressionMethod === 8)`, else reject `invalid_format`. Reject duplicate normalized paths (`invalid_format`).
   - Separate URI helper `resolveArchiveUri(baseFilePath, rawHref)`: strip `#fragment` and `?query`, wrap `decodeURIComponent` in `try/catch` (`invalid_format` on `URIError`), resolve `.` and `..` relative to parent directory of `baseFilePath`, reject root escape or `\` / `\0` (`invalid_format`).
   - **Per-entry & cumulative limits + selective streaming decompression:**
     - LFH validation before payload read: verify `lfhOffset + 30 <= cdOffset`, read `30` LFH bytes at `lfhOffset` (asserting `bytes.byteLength === 30`), verify signature `0x04034b50`, `(lfhFlags & 0x0041) === 0`, `lfhMethod === cdMethod`, compute `payloadStart = lfhOffset + 30 + lfhFileNameLen + lfhExtraLen`, and verify `payloadStart + cd.compressedSize <= cdOffset` (`invalid_format`). For Stored (`0`), require `cd.compressedSize === cd.uncompressedSize`.
     - Accept only compression method `0` (Stored) or `8` (Deflate) (`unsupported_encoding` otherwise; verify `typeof DecompressionStream === "function"`).
     - Enforce per-entry uncompressed cap (`maxEntryBytes`) AND increment the archive-wide `157_286_400`-byte (`150 MiB`) cumulative counter on **every** read chunk (`limit_exceeded` on either breach).
     - Verify per-entry decompressed byte count matches `cd.uncompressedSize` (`invalid_format` on truncation or trailing mismatch). *(CRC-32 validation is intentionally omitted in favor of strict CD/LFH size bounds and DEFLATE stream verification.)*
     - **Stored (`0`) streaming helper:** read in `64 KiB` chunks yielding `await Promise.resolve()` periodically so `cancelImport` / `signal` checks stay responsive.
     - **Deflate (`8`) streaming helper:** pump compressed `64 KiB` chunks from a pull-based `ReadableStream` through `new DecompressionStream("deflate-raw")`, consuming `reader.read()` concurrently, aborting cleanly in `finally` (`await reader.cancel().catch(() => {})` + aborting source), checking `isCancelled` / `signal`, and mapping inflate `TypeError` / corrupt stream errors to `EpubError("invalid_format")` (or `"cancelled"` if aborted).
     - Decode text entries chunk-by-chunk via one persistent `new TextDecoder("utf-8", { fatal: true })` with `{ stream: true }` (plus final `.decode()` flush), mapping malformed UTF-8 to `invalid_format`.
   - **Two-stage `META-INF/encryption.xml` DRM check:**
     - Lookup entry case-insensitively (`toLowerCase() === "meta-inf/encryption.xml"`), failing closed (`invalid_format`) if ambiguous multiple case variants exist, capping read at `256 KiB`.
     - Parse using `htmlparser2.Parser` (`{ xmlMode: true }`) maintaining an explicit tag-balance stack: reject mismatched close tags, unclosed tags at EOF, non-`encryption` root local-name, nested `<EncryptedData>` within `<EncryptedData>`, multiple `<EncryptionMethod>` elements inside a single `<EncryptedData>`, or `0` `<EncryptedData>` children (`invalid_format`). For each `<EncryptedData>`, require `<EncryptionMethod Algorithm="...">` strictly matching IDPF (`http://www.idpf.org/2008/embedding`) or Adobe (`http://ns.adobe.com/pdf/enc#RC`) font obfuscation AND a valid `<CipherReference URI="...">` resolved from archive root (`resolveArchiveUri("", rawUri)`) (`invalid_format` otherwise); store normalized encrypted paths in `encryptedPaths: Set<string>`. Reject immediately if `"META-INF/container.xml"` is in `encryptedPaths`.
3. **`web/epub/package.ts`:**
   - Read `META-INF/container.xml` (`<= 64 KiB`), parse `<rootfile full-path="..." media-type="..."/>` (`xmlMode: true`), resolve/validate OPF path via `resolveArchiveUri("", rawFullPath)`.
   - Verify resolved OPF path is not in `encryptedPaths` (`invalid_format`), then read OPF (`<= 4 MiB`).
   - Parse OPF `<package>` (`xmlMode: true`, prefix-stripped local-name matching):
     - Extract `<dc:title>` elements; if multiple exist, prefer the ID matched by `<meta refines="#id" property="title-type">main</meta>`, else first non-empty `<dc:title>`. Truncate title metadata safely to `<= 256` Unicode code points.
     - Extract non-empty `<dc:creator>` elements joined with `", "`.
     - Extract `<dc:language>`, replace `_` with `-`, validate `^[a-zA-Z]{2,3}(-[a-zA-Z0-9]{2,8})*$`, falling back to valid `languageHint` else `"en"` with a non-fatal warning.
     - Parse `<manifest>` (`<= 2,000` items: `id`, resolved `href`, `mediaType`, `properties` tokens).
     - Parse `<spine toc="...">` (`ncxId`) and `<itemref>` entries (`idref`, `linear !== "no"`). Resolve each `idref` via manifest (warn and skip dangling `idref`s or non-HTML media types such as `image/svg+xml`); deduplicate `<spine>` entries by resolved archive path (preserving first `linear === "yes"` status if repeated); cap deduplicated spine items at `<= 2,000`.
4. **`web/epub/toc.ts`:**
   - Locate EPUB 3 nav item (`properties.includes("nav")` in manifest) and verify it is not in `encryptedPaths`. Parse with `htmlparser2.Parser` (`{ xmlMode: false, recognizeSelfClosing: true }`), concatenating consecutive `ontext` slices per element before whitespace collapsing. Extract `<nav epub:type~="toc">` tree and `<nav epub:type~="landmarks">` role map (capping ToC nodes `<= 10,000` and nesting depth `<= 32` using iterative pruning/filtering).
   - Fallback to EPUB 2 NCX (`manifest.get(spine.ncxId)` else first item with `mediaType === "application/x-dtbncx+xml"`, cap `<= 8 MiB`, verify not in `encryptedPaths`) parsed with `Parser` (`{ xmlMode: true }`) when `nav.xhtml` is absent or yields `0` `toc` entries.
   - Last resort: synthesize flat entries in OPF `<spine>` order (`<title>` / first `<h1>` / filename fallback) with a non-fatal warning.
   - Ignore external-scheme URIs (`http://`, `https://`, `mailto:`, `data:`, etc.) and bare `#fragment` links cleanly before resolution; for internal links, strip `#fragment` via `resolveArchiveUri`, emit **one unit entry per spine file** with `spineIndex` set (first ToC label wins), promote parent-with-children links as first child unit inside their group, prune empty groups iteratively, include unlisted linear spine items in OPF `<spine>` order, append `linear="no"` spine items last forcing `role: "backmatter"`, and cap total emitted units `<= 5,000`.
5. **`web/epub/xhtml.ts`:**
   - Read each spine document (`<= 16 MiB`, verifying not in `encryptedPaths`) through streaming `TextDecoder` -> `htmlparser2.Parser` (`{ xmlMode: false, recognizeSelfClosing: true }`) with `ontext` buffering across entities, maintaining a balanced `elementDepth` counter across every open/close tag (even past the `512` content-extraction cap) plus `*StartDepth` markers (`headStartDepth`, `hiddenStartDepth`, `skipStartDepth`, `noterefStartDepth`, `navStripStartDepth`, `poemStartDepth`, `blockquoteStartDepth`, `listItemStartDepth`, `tableCellStartDepth`—clearing each only when `elementDepth < startDepth` on `onclosetag`, or storing flags on the `<= 512`-entry tag stack) so nested generic tags like `<div hidden><div>inner</div> exposed</div>` never prematurely exit hidden/skip/poetry mode.
   - Capture `<head><title>` text for unit-title fallback while excluding `<head>`, `<title>`, `<style>`, `<script>`, `<noscript>`, `<template>`, `[hidden]`, `[aria-hidden="true"]`, `<img>`, `<svg>`, and `[epub:type~="noteref"]`/`[role="doc-noteref"]` (plus `<sup>` containing only stripped noteref/whitespace) from blocks.
   - Handle `properties="nav"` spine files: strip `<nav>` subtrees when `epub:type` includes `toc`, `landmarks`, or `page-list` (or `role="doc-toc"`); if zero non-`<nav>` playable blocks remain, skip the spine item; otherwise assign `role: "frontmatter"`.
   - Role resolution precedence: (1) `linear="no"` -> `"backmatter"`, (2) file-level landmarks `epub:type`, (3) explicit `<body>` `epub:type`, (4) single primary top-level `<section>` only when `<body>` declares no role, (5) fallback `"bodymatter"`.
   - Block mapping & nesting rules:
     - `<h1..h6>` -> `heading` (`level: 1..6`).
     - `<hr>`, `<p>` with class matching `asterism|break|scene-break|separator`, or `<p>` whose trimmed raw text matches `^(\*\s*\*\s*\*|[*❧⁂—]{1,5})$` (never `<p>` emptied by stripped images/`noteref`) -> `divider`.
     - Inside `epub:type~="z3998:poem"` / `z3998:verse`: `<p>` split on `<br>` -> `poetry` (`lines: EpubRun[][]`).
     - `<p>` -> `prose` (flushed inside container before closing/nested blocks); direct-text `<blockquote>` (without nested block tags) -> `prose`; `<li>`/`<dt>`/`<dd>` -> emit inline text as `prose` only if not wrapping child `<p>`/block elements (avoiding double emission); `<table>` `<tr>` -> `prose` joining non-empty `<th>`/`<td>` text runs with `" — "` (suppressing redundant nested `<p>` double emission inside cells); leaf `<div>` (no child block elements) -> `prose`.
   - **Playable check:** A spine file is playable iff it yields `>= 1` non-empty `prose`, `poetry`, or `heading` block (skipping divider-only, image-only, `wrap0000.html` cover wrappers with a capped book warning). Emit `EpubError("invalid_format")` if zero playable units exist across the entire archive.
   - **Unit splitting (`<= 1 MiB` JSON budget):**
     - Cap unit `title` (`<= 256` code points) and unit `warnings[]` (`<= 20` entries, `<= 256` code points each) so envelope overhead cannot blow past `1 MiB`.
     - Accumulate blocks incrementally estimating serialized UTF-8 byte cost (`TextEncoder.encode(JSON.stringify(block)).byteLength + 1` plus envelope overhead), flushing before `targetUnitBytes` (`900 KiB`) when possible and always verifying the finalized serialized document (with `measureUnitBytes` if supplied, else JSON UTF-8 byte length of `unit`) is `<= maxUnitBytes` (`1,048,576` bytes).
     - Sub-block fallback split (when one block exceeds budget): poetry lines -> sentences -> words -> surrogate-safe Unicode code-point slices measuring **JSON-serialized UTF-8 bytes** (accounting for `\uXXXX`/`\"`/`\\` escaping). Assign sequential `unit` split suffixes (`partIndex: 1..N`, `partCount: N`, unit title suffix ` (Part k/N)` when split).
6. **`web/epub/index.ts`:**
   - Orchestrate two-stage check and streaming parse: `openZip` -> parse `META-INF/encryption.xml` & verify `container.xml` -> parse `container.xml` & verify OPF -> parse OPF & verify `nav`/`ncx`/spine paths -> parse `nav.xhtml`/`toc.ncx` -> sequential spine extraction emitting split units via `onUnit` while recording emitted per-`spineIndex` unit summaries (`unitSlug`, `spineIndex`, `partIndex`, `partCount`, `title`, `role`, `language`, `byteSizeEstimate`).
   - After spine extraction finishes, reconcile the raw `tocTree` against emitted unit summaries per `spineIndex`: drop any `unit` node for skipped/non-playable spine files (`wrap0000.html`, nav-only `toc.xhtml`, divider-only), prune empty groups iteratively, expand multi-part chapters (`partCount > 1`) into sibling `unit` nodes with `(spineIndex, partIndex, partCount, title, role, language, byteSizeEstimate)`, and propagate resolved `role`/`language`/`byteSizeEstimate` onto unsplit `unit` nodes. Return metadata + reconciled `tocTree` + capped warnings (omitting `units` when `onUnit` was supplied).

--------------------------------------------------------------------------------

## Milestone 3 — Thin LongMorse Web Worker Adapter (`web/worker.ts`)

1. **Testability & Lifecycle Isolation:**
   - Export `createWorkerHandler(postFn: (msg: WorkerToClientMessage) => void)` returning an async/sync message dispatcher `(msg: ClientToWorkerMessage) => Promise<void>` (handling errors internally so callers never see unhandled rejections).
   - Register browser worker listener under guard: `if (typeof self !== "undefined" && typeof self.addEventListener === "function") { self.addEventListener("message", (ev) => { void handler(ev.data); }); }` so `web/test/worker.test.ts` imports cleanly under Node 26.
   - Maintain a per-`importId` session map `Map<string, ImportSession>` (`state: "active" | "cancelled" | "done"`, `abortController: AbortController`, `pendingAck: { unitId: string; resolve: () => void; reject: (err: Error) => void } | null`). Remove the session cleanly in `finally`.
   - Enforce an idempotent `finishImport(importId, terminalMsg)` helper guaranteeing **at most one terminal message** (`parseComplete` or `parseError`) per `importId`, and check `session.state === "active"` immediately before every `postFn({ type: "emitDocument", ... })`. Treat `cancelImport` for unknown or completed `importId` as a silent no-op.
   - Catch any unexpected non-`EpubError` exception inside `handler` and finish with `parseError` (`code: "internal_error"`).
2. **Input validation & `emitDocument` / `emitAck` backpressure:**
   - On `parseStream`: normalize `const mime = msg.contentType.split(";")[0]?.trim().toLowerCase() ?? ""` and accept `"application/epub+zip"` or `"application/zip"` (else `parseError("invalid_format")`). Parse via `createArrayBufferReader(msg.buffer)`.
   - On `parseLocalFile`: check `msg.file.size > 0` and `.toLowerCase().endsWith(".epub")` on `(msg.extension || msg.file.name)` (else `parseError("invalid_format")`). Parse via `createBlobReader(msg.file)`.
   - Strip `.epub` (case-insensitive) from `msg.file.name` as `fileTitleFallback`.
   - Standardize `workIdPrefix = (msg.type === "parseStream" ? msg.metadata?.workId : undefined) || \`local:${importId}\``.
   - Inside `onUnit(unit)`: build collision-free `unitId = \`${workIdPrefix}/u-${String(unit.spineIndex + 1).padStart(4, "0")}-${unit.unitSlug}${unit.partCount && unit.partCount > 1 ? \`-part-${unit.partIndex}\` : ""}\``, `doc.title` (trimmed non-empty `unit.title`, capped `<= 256` code points), `schemaVersion: 1`, `parserVersion: 1`, `pluginId: msg.pluginId || "epub"`, omitted `header`, sequential `blockId` (`b-0001`, ... **assigned fresh per emitted unit**), and `warnings`. Measure full `LongMorseDocument` UTF-8 JSON bytes inside `measureUnitBytes` so envelope + warnings always fit `<= 1,048,576` bytes. Post `emitDocument` and await `emitAck` (rejecting cleanly on `cancelImport`).
3. **`parseComplete.catalogTree` Mapping (Depth 0/1/2 + IDB compliance):**
   - Transform raw `tocTree` into `CatalogTreeNode[]` for LongMorse:
     - Flatten ToC depth `>= 3` into depth `2` groups; unwrap single-group (`=== 1` group) trees to depth `1`.
     - If `>= 2` non-empty `"group"` nodes exist (depth `2`), wrap **every** ungrouped contiguous unit run into a synthetic `"group"` (`"Front Matter"` for leading frontmatter, `"Back Matter"` for trailing backmatter, or synthetic section group `"Other Sections"` / run title for any ungrouped bodymatter/unlisted run) so **zero units have `parentId: null` at depth `2`** (matching `buildTopBarNavModel`). Sum descendant `byteSizeEstimate` on groups.
   - Assign deterministic unique `nodeId`s (`${workIdPrefix}/u-...` for units matching `unitId`, `${workIdPrefix}/g-${String(idx).padStart(4, "0")}-${slug}` for groups; ASCII `[a-z0-9_-]`, `<= 64` chars).
   - Set `workTitle = (msg.type === "parseStream" ? msg.metadata?.workTitle : undefined) || opfTitle || fileTitleFallback || "EPUB Book"` explicitly on every `CatalogTreeNode`.
   - Omit `workId` on `parseLocalFile` (and on `parseStream` if `msg.metadata?.workId` is absent); preserve `msg.metadata.workId` on `parseStream` when present. Always **omit `pluginRef`**. Set `role`, `language`, and `byteSizeEstimate`.

--------------------------------------------------------------------------------

## Milestone 4 — Go Server Plugin (`cmd/`, `internal/`)

1. **`internal/config/config.go`:**
   - Validate `EPUB_LISTEN_ADDR` (default `":8083"`) using `net.SplitHostPort` + numeric TCP port `1..65535`.
   - Parse `EPUB_ENABLE_FEEDS` strictly fail-closed: only unset, empty, or `"false"` (trimmed, case-insensitive) succeeds in Phase 1; any other value (`"true"`, `"1"`, `"maybe"`, etc.) fails startup with an explicit error.
2. **`internal/samples/samples.go`:**
   - Walk `samplesembed.FS`, ignoring `.gitkeep` / non-`.epub` entries; validate `^([a-z0-9][a-z0-9_-]*)\.epub$`, reject duplicates, enforce `<= 52_428_800` bytes (`50 MiB`) per embedded sample.
   - Inspect in memory via `archive/zip` + `encoding/xml`:
     - Parse `META-INF/container.xml` (`io.LimitReader` `64 KiB` cap) -> resolve & clean `rootfile/@full-path` (percent-decode + archive-root `path.Clean`, reject traversal).
     - Parse OPF (`io.LimitReader` `4 MiB` cap) using `xml.Decoder` token inspection matching `Name.Local` + Dublin Core namespace (`http://purl.org/dc/elements/1.1/`) for `title`/`creator`/`language` and `Name.Local == "meta"` for `refines`/`property` (preferring `title-type="main"`, failing startup if normalized `<dc:title>` is empty). Join creators with `", "`; convert `_` -> `-` and validate `<dc:language>` against BCP-47 with `"en"` fallback.
   - Sort deterministically by `Title` then `Slug`.
3. **`internal/server/server.go`:**
   - **Manual `ServeHTTP` dispatch (do NOT use `http.ServeMux`):**
     - Inspect **both** `r.URL.EscapedPath()` (rejecting `//`, `/./`, `/../`, trailing `/.` or `/..`, and case-insensitive `%2f`, `%5c`, `%7f`, `%00`–`%1f`) **and** decoded `r.URL.Path` (rejecting `\` and raw ASCII control chars `< 0x20` / `0x7f`) with JSON `400 invalid_request` (zero automatic `301` redirects).
     - Enforce `GET` or `HEAD` only: return JSON `405 method_not_allowed` with `Allow: GET, HEAD` for any other method; suppress response body on `HEAD` while preserving headers/status.
     - Route `/v1/healthz`, `/v1/manifest`, `/v1/browse`, `/v1/content/...`, `/v1/client/...`; return JSON `404 not_found` on all other paths. All error responses use `{"error":{"code":"...","message":"..."}}`.
   - `/v1/healthz`: `200 OK {"status":"ok"}`.
   - `/v1/manifest`: compute 64-hex `sha256` of `web.WorkerJS` (`entry = "/v1/client/worker." + sha256[:16] + ".js"`), quoted manifest `ETag` (`"<manifest-sha256>"`) supporting RFC 9110 `If-None-Match` (`*`, comma-separated list, `W/"..."` weak comparison -> `304 Not Modified` with `ETag` preserved). Required JSON fields: `apiVersion: 1`, `id: "epub"`, `version: "0.1.0"`, `displayName: "EPUB Books"`, `minCoreDocumentSchemaVersion: 1`, `maxCoreDocumentSchemaVersion: 1`, `requiresAuthenticatedUser: false`, `capabilities: { browse: true, search: false, workOutline: false, localExtensions: [".epub"], userCleanup: false }`, `clientPlugin: { entry, sha256, assets: [entry] }`.
   - `/v1/browse`: parse query with `url.ParseQuery(r.URL.RawQuery)` (rejecting malformed percent-encoding, unknown keys, or duplicate `node`/`cursor` keys with `400 invalid_request`); validate `?node` syntax (`^[A-Za-z0-9][A-Za-z0-9_./-]{0,127}$` without `..` or `//`); return `400 invalid_request` on any non-empty `?cursor` in Phase 1; return `404 not_found` on valid non-empty `?node`. Empty `?node` returns `{"nodes": [...]}` where each sample emits `{ id: "samples/<slug>", kind: "unit", title, workId: "samples/<slug>", workTitle, libraryEntry: true, acquisition: "download", contentType: "application/epub+zip", byteSizeEstimate }` plus `omitempty` `subtitle` and `language` (no deprecated `downloadable` field).
   - `/v1/content/<workRef>`: trim `/v1/content/` prefix; require clean non-empty segments matching `^[a-z0-9][a-z0-9_-]*(/[a-z0-9][a-z0-9_-]*)*$` (`400 invalid_request` otherwise); map `samples/<slug>` to embedded bytes (`404 not_found` for well-formed unknown `workRef`s); serve `200 OK` with `Content-Type: application/epub+zip`, `Content-Length`, `Cache-Control: private, max-age=86400`, `X-Content-Type-Options: nosniff`.
   - `/v1/client/<asset>`: exact match `/v1/client/worker.<16hex>.js` (`Content-Type: application/javascript; charset=utf-8`, `Cache-Control: public, max-age=31536000, immutable`, `X-Content-Type-Options: nosniff`), else `404 not_found`.
4. **`cmd/longmorse-epub/main.go`:**
   - Configure `http.Server` with `ReadHeaderTimeout: 5s`, `ReadTimeout: 15s`, `WriteTimeout: 30s`, `IdleTimeout: 60s`, `MaxHeaderBytes: 64 << 10`, and `SIGINT`/`SIGTERM` graceful shutdown.

--------------------------------------------------------------------------------

## Milestone 5 — Verification & End-to-End Acceptance

### TypeScript Tests (`web/test/`)
1. **Boundary & Architecture Checks:**
   - Fail test if any file under `web/epub/` imports `../worker`, `node:*`, `@longmorse`, or references `self` / `postMessage`.
   - Inspect built `web/dist/worker.js` using the exact `FindBareSpecifiers` regexes from `LongMorse/internal/tck/checks.go` plus zero `eval(`, `new Function(`, or `require(`.
2. **Synthetic ZIP / EPUB Builder Tests:**
   - Archive & security limits (`limit_exceeded` on `> 50 MiB` compressed, `> 2,000` CD entries, chunk-counted `> 150 MiB` cumulative decompressed, and per-entry caps; `invalid_format` on ZIP64 CD/EOCD sentinels, truncated CD/LFH headers never throwing `RangeError`, EOCD spoof bytes, LFH-vs-CD mismatches, bit 0/6 flags, Unix symlinks, non-zero `/` dirs, malformed/unbalanced/nested/multi-method `META-INF/encryption.xml`, non-font-obfuscation `<EncryptionMethod>`, encrypted `container.xml`/OPF/`nav`/spine vs allowed font obfuscation, path traversal / invalid UTF-8 / literal `%` CD filenames vs `../` relative OPF URIs, bit-3 data descriptors, `unsupported_encoding`).
   - Package & ToC tests: multi-`<dc:title>` `title-type="main"`, `dc:creator` join, BCP-47 `_` -> `-` & `languageHint` fallback, EPUB 3 `nav.xhtml` + landmarks, EPUB 2 `toc.ncx` (`<spine toc>` & manifest fallback), `<spine>` fallback, external `https://` / `#`-only links in ToC ignored cleanly, `#fragment` dedup, duplicate `<spine>` dedup, parent-with-children promotion, post-extraction `tocTree` reconciliation (dropping skipped spine files & expanding `-part-N` splits), empty group pruning, `linear="no"` `backmatter`, `properties="nav"` in `<spine>` (skip nav-only vs strip `<nav>` + `frontmatter`).
   - XHTML & splitting tests: role precedence, headings, dividers (`<hr>`, `.asterism`, never image-only `<p>`), self-closing raw-text tags (`<title/>`, `<script/>`, `<style/>`, `<svg/>` in `recognizeSelfClosing: true`), nested `<div hidden><div>inner</div> exposed</div>` remaining hidden, poetry (`z3998:poem`/`verse`), `<table>` (including `<td><p>` without double emission), `<li>`/`<dt>`/`<dd>` (including `<li><p>`), leaf `<div>`, `noteref` + `<sup>` stripping, empty/`wrap0000.html` cover skipping, zero-playable-units error, deep tag nesting cap, `900 KiB` paragraph-boundary splitting + JSON-escaped surrogate-safe sub-block split (`<= 1,048,576` bytes verified).
3. **Worker Harness (`web/test/worker.test.ts`):**
   - Import `createWorkerHandler` in Node 26 cleanly; test `parseStream` (including MIME params `; charset=binary`) and `parseLocalFile` (`.EPUB` uppercase) with 1-in-flight `emitAck` backpressure, collision-free `u-0001-` unit IDs, depth `0`/`1`/`2` trees (wrapping ungrouped bodymatter runs at depth `2` so zero units have `parentId: null`), `workId` omission on `parseLocalFile`, `pluginRef` omission, fresh `b-0001` numbering per split unit, ` (Part k/N)` titles, `cancelImport` race-free single terminal message (`cancelled`) + completed-import no-op, and unexpected-throw `internal_error`.
4. **Real Fixture Tests:**
   - Parse both embedded samples (`samples/fall_of_the_house_of_usher_pg932.epub`, `samples/metamorphosis_pg5200.epub`).
   - Conditionally test `.epub` files present in `docs/ephemeral/` (`minimal.epub` — confirming zero-byte dir skip and `toc.xhtml` nav-only skip — plus Standard Ebooks fixtures locally, skipping cleanly in CI when absent).

### Go Tests & Acceptance Commands
1. **Unit & HTTP tests (`internal/config`, `internal/samples`, `internal/server`):** cover fail-closed `EPUB_ENABLE_FEEDS`, `EPUB_LISTEN_ADDR` validation, Dublin Core namespace OPF parsing, `title-type="main"`, BCP-47 normalization, manual `ServeHTTP` dispatching (`400` uncleaned/`%2F`/malformed query, `405` + `Allow`, JSON `404`, `HEAD`, RFC 9110 weak/list/`*` `If-None-Match` -> `304`, `/v1/content/samples/...`, `/v1/client/...` SHA-256).
2. **Repository checks:**
   ```bash
   make lint && make test && make build && make hygiene
   ```
3. **Container & `longmorse-tck`:**
   ```bash
   make container
   go -C ../LongMorse run ./cmd/longmorse-tck --url http://127.0.0.1:8083
   ```
4. **Core Compose Verification:** Attach `localhost/longmorse-epub:local` on `longmorse_internal` only, test **Sources -> EPUB Books -> Add** (`parseStream`) and **Import Local File** (`.epub` via `parseLocalFile`), top-bar navigation, playback, and Library delete cleanup.

--------------------------------------------------------------------------------

## Post-Phase 1 Follow-Up — Plugin Help (`capabilities.help` / `GET /v1/help`)

Gated on `LongMorse` core implementing [In-App Help & Plugin Documentation (`docs/designs/help-and-documentation.md`)](https://github.com/LongMorse/LongMorse/blob/main/docs/designs/help-and-documentation.md) (`HelpDocument.schema.json`, `longmorse-tck help compile`, `GET /plugins/{id}/api/help`, eager IndexedDB help caching, and **Help & About** rendering):

1. **Author plugin help Markdown (`docs/user/help.en.md`, `docs/user/help.es.md`):**
   - Document local `.epub` importing, embedded sample / feed browsing, and format limitations (DRM-encrypted, fixed-layout, images/footnotes omitted).
   - Provide a dedicated **Reporting EPUB Loading Bugs** section linking to `https://github.com/LongMorse/LongMorse-EPUB/issues` and telling users what to include (error message/code shown in LongMorse, EPUB publisher/source and EPUB 2/3 version, public-domain link or minimal sanitized reproducer, reminding users not to attach copyrighted `.epub` files).
2. **Build-time compilation & embedding:** Run `longmorse-tck help compile` in `Makefile` / `Containerfile` (producing `<= 64 KB` validated `HelpDocument` JSON per supported locale) and embed via `//go:embed`.
3. **Manifest & HTTP handler:** Declare `capabilities.help: true` in `/v1/manifest`, serve `GET /v1/help` (honoring `X-LongMorse-Language` with `"en"` fallback and quoted `ETag` / `If-None-Match` -> `304`), and verify with `longmorse-tck`.
