# Self-Hosting & Deployment Documentation

Use [deploy/podman-compose.yml](../../deploy/podman-compose.yml) and [deploy/examples/plugins.json](../../deploy/examples/plugins.json) to test or deploy `LongMorse-EPUB` alongside `longmorse-core`.

By default, [deploy/podman-compose.yml](../../deploy/podman-compose.yml) enables allowlisted public feeds (`EPUB_ENABLE_FEEDS: "true"`), attaching `default` egress alongside `longmorse_internal` and mounting `./cache/epub:/cache:rw,U,Z`. The container image itself defaults to fail-closed zero-egress (`EPUB_ENABLE_FEEDS="false"`).

## Standalone Local Compose Stack

1. **Build local images:**
   ```sh
   make container
   make -C ../LongMorse container
   ```
2. **Prepare an external runtime directory (outside the git checkout):**
   ```sh
   DEPLOY_DIR="../longmorse-epub-deploy"
   mkdir -p "$DEPLOY_DIR/data" "$DEPLOY_DIR/config" "$DEPLOY_DIR/cache/epub"
   cp deploy/podman-compose.yml "$DEPLOY_DIR/podman-compose.yml"
   cp deploy/examples/plugins.json "$DEPLOY_DIR/config/plugins.json"
   cd "$DEPLOY_DIR"
   ```
   *(For plain `http://127.0.0.1:8080` local testing without TLS, uncomment `LONGMORSE_INSECURE_DEV_COOKIES: "true"` in `$DEPLOY_DIR/podman-compose.yml`.)*
3. **Start and verify:**
   ```sh
   podman compose up -d
   podman exec longmorse-core longmorse admin plugin status --refresh
   ```

## Merging into an Existing LongMorse Stack

To add `longmorse-epub` alongside other plugins (such as `longmorse-text`):
1. Copy the `longmorse-epub` service block from [deploy/podman-compose.yml](../../deploy/podman-compose.yml) into your Compose file (`networks: [default, longmorse_internal]` for feeds, or `[longmorse_internal]` with `EPUB_ENABLE_FEEDS: "false"` for zero-egress mode).
2. Append `,http://longmorse-epub:8083` to `LONGMORSE_PLUGIN_URL_ALLOWLIST` on `longmorse-core`.
3. Add the `"epub"` object from [deploy/examples/plugins.json](../../deploy/examples/plugins.json) to your `config/plugins.json` and run `podman compose up -d`.

## Environment & Static Feed Configuration

| Variable | Default | Description |
| :--- | :--- | :--- |
| `EPUB_LISTEN_ADDR` | `:8083` | HTTP listen address (`host:port`) |
| `EPUB_ENABLE_FEEDS` | `"false"` | Enable allowlisted public feeds & search (`"true"` or `"false"`) |
| `EPUB_FEEDS_FILE` | *(built-in)* | Optional path to static JSON feed allowlist replacing built-in Gutenberg defaults |
| `EPUB_CACHE_DIR` | `/cache` | Host-backupable (`0755`/`0644`) cache root used when `EPUB_ENABLE_FEEDS=true` |
| `EPUB_FEED_FRESH_TTL` | `1h` | Feed & search freshness TTL (`1m..24h`) |
| `EPUB_FEED_MIN_REFRESH_INTERVAL` | `60s` | Minimum cooldown (`10s..1h`) before `Cache-Control: no-cache` re-hits upstream |
| `EPUB_CACHE_MAX_BYTES` | `512MiB` | EPUB disk LRU cap (`>= 1MiB` with `B/KiB/MiB/GiB/KB/MB/GB`, or `off`/`never`; `0` rejected) |
| `EPUB_CACHE_INACTIVE_TTL` | `off` | Optional EPUB inactivity eviction (`s/m/h/d` where `1d=24h`, or `off`/`never`; `0` rejected) |
| `EPUB_FEED_UPSTREAM_TIMEOUT` | `7s` | Combined upstream feed/search timeout (`1s <= d < 10s`) |
| `EPUB_CONTENT_UPSTREAM_TIMEOUT` | `20s` | Combined upstream EPUB fetch timeout (`1s <= d < 30s`) |
| `EPUB_FEED_GLOBAL_RATE_LIMIT_PER_MIN` / `_BURST` / `EPUB_FEED_GLOBAL_MAX_MISSES_PER_HOUR` | `30` / `15` / `300` | Global miss-only limits for feeds and search |
| `EPUB_CONTENT_GLOBAL_RATE_LIMIT_PER_MIN` / `_BURST` / `EPUB_CONTENT_GLOBAL_MAX_MISSES_PER_HOUR` | `6` / `10` / `60` | Global miss-only limits for EPUB downloads |
| `EPUB_USER_RATE_LIMIT_PER_MIN` / `_BURST` | `6` / `8` | Authenticated per-user upstream miss rate limit |
| `EPUB_ANON_RATE_LIMIT_PER_MIN` / `_BURST` / `EPUB_ANON_MAX_MISSES_PER_HOUR` | `6` / `6` / `60` | Shared anonymous upstream miss rate limit |
| `EPUB_FEED_MAX_CONCURRENCY` / `EPUB_CONTENT_MAX_CONCURRENCY` | `2` / `1` | Separate outbound concurrency semaphores for feeds and EPUB downloads |

### Custom Static Feed File (`EPUB_FEEDS_FILE`)

Start from [deploy/examples/feeds.json](../../deploy/examples/feeds.json) and mount the JSON file read-only (e.g., `./config/feeds.json:/config/feeds.json:ro,Z`). Supported `format` values are `"gutenberg-opds"`, `"atom-rss"`, and `"opds2"` (up to 32 feeds):

```json
{
  "feeds": [
    {
      "id": "gutenberg-popular",
      "title": "Project Gutenberg — Popular",
      "format": "gutenberg-opds",
      "feedUrl": "https://www.gutenberg.org/ebooks/search.opds/?sort_order=downloads",
      "allowedHosts": ["www.gutenberg.org"]
    }
  ]
}
```

Wait-free health and startup behavior:
- When `EPUB_ENABLE_FEEDS=true`, `longmorse-epub` sequentially warms stale/missing `opds2` root catalogs in the background at boot (with bounded transient retries and zero blocking on `/v1/healthz` or `/v1/manifest`).
- When an upstream host responds with HTTP `429` or `503`, `longmorse-epub` activates a per-host `Retry-After` cooldown (`5s–300s`, default `30s`) with single-probe half-open recovery and stale-cache fallback.

### Validating & Probing Feeds (`longmorse-epub-probe`)

`longmorse-epub-probe` is a standalone companion CLI run on your host (it is not included in the `FROM scratch` server container image). Build it from the repository root with `make build`:

1. **Add or generate a `feeds.json` entry:**
   Start by copying [deploy/examples/feeds.json](../../deploy/examples/feeds.json) to `"$DEPLOY_DIR/config/feeds.json"` if you want to keep the built-in defaults, or let `add-feed` create a new file for you:
   ```sh
   make build
   ./longmorse-epub-probe add-feed https://catalog.example/opds/root.json "$DEPLOY_DIR/config/feeds.json"
   ```
   `add-feed` probes the feed URL (following up to 3 HTTPS redirects with SSRF IP blocking), detects `format` (`opds2`, `gutenberg-opds`, or `atom-rss`), discovers `allowedHosts`, validates the updated file, and writes it atomically (`0644`). Pass `--id <id>` and/or `--title <title>` to override the auto-generated `id` or title.

   Alternatively, you can generate or inspect configurations directly with `probe`:
   ```sh
   ./longmorse-epub-probe probe https://catalog.example/opds/root.json
   ./longmorse-epub-probe probe --json https://catalog.example/opds/root.json > "$DEPLOY_DIR/config/feeds.json"
   ```
   * `probe <url>` prints human-readable diagnostics plus a copy-pasteable `Suggested feeds.json entry`.
   * `probe --json <url>` outputs a complete valid `feeds.json` (`{"feeds": [...]}` using `feedUrl`) to `stdout` (with any notes on `stderr`).
   * `probe --report-json <url>` emits the machine-readable diagnostic report (`format`, `finalUrl`, `allowedHosts`, `searchUrl`, `epubCount`, `notes`, `error`).

   If an OPDS 2.0 root has `epubCount: 0` (navigation-only root), notes remind you that child collections or book download links may reference additional CDN hosts—probe a child collection URL if downloads later fail allowlist checks.

2. **Validate `feeds.json` before deploying:**
   ```sh
   ./longmorse-epub-probe validate-feeds "$DEPLOY_DIR/config/feeds.json"
   ./longmorse-epub-probe validate-feeds --live "$DEPLOY_DIR/config/feeds.json"
   ```
   `validate-feeds` checks schema, IDs, hostnames, and up to 32 feeds offline; adding `--live` also fetches each feed URL to verify its format matches `format` and all redirect/root hosts are listed in `allowedHosts`.

3. **Mount and enable it on `longmorse-epub`:**
   Mount `feeds.json` read-only into the container (for example, `./config/feeds.json:/config/feeds.json:ro,Z`), set `EPUB_FEEDS_FILE=/config/feeds.json` and `EPUB_ENABLE_FEEDS="true"`, and restart `longmorse-epub`.

**Exit codes (`longmorse-epub-probe`):** `0` on success, `1` on probe or validation failure (such as unsupported format, network/HTTP error, or missing `allowedHosts`), `2` on invalid CLI arguments.

### Structured `stdout` Logging

`longmorse-epub` emits `log/slog` JSON lines to `stdout`:
- **`ERROR` (`"alert": true`):** `ssrf_blocked` (with `stage`, `block_reason`, `target_host`, `blocked_ip_class`, `request_id`, and `dropped_count` on per-page link-filter summaries).
- **`WARN`:** `upstream_rate_limited` (`limiter`, `limit_kind`, `retry_after_sec`, `route`), `upstream_concurrency_timeout`, `upstream_throttled`, `nav_token_early_eviction`, `nav_token_expired`, and `config_warning`.
