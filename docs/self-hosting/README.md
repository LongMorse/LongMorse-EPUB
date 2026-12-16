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
| `EPUB_FEED_GLOBAL_RATE_LIMIT_PER_MIN` / `_BURST` / `EPUB_FEED_GLOBAL_MAX_MISSES_PER_HOUR` | `12` / `15` / `120` | Global miss-only limits for feeds and search |
| `EPUB_CONTENT_GLOBAL_RATE_LIMIT_PER_MIN` / `_BURST` / `EPUB_CONTENT_GLOBAL_MAX_MISSES_PER_HOUR` | `6` / `10` / `60` | Global miss-only limits for EPUB downloads |
| `EPUB_USER_RATE_LIMIT_PER_MIN` / `_BURST` | `3` / `5` | Authenticated per-user upstream miss rate limit |
| `EPUB_ANON_RATE_LIMIT_PER_MIN` / `_BURST` / `EPUB_ANON_MAX_MISSES_PER_HOUR` | `2` / `3` / `15` | Shared anonymous upstream miss rate limit |
| `EPUB_FEED_MAX_CONCURRENCY` / `EPUB_CONTENT_MAX_CONCURRENCY` | `1` / `1` | Separate outbound concurrency semaphores for feeds and EPUB downloads |

### Custom Static Feed File (`EPUB_FEEDS_FILE`)

Mount the JSON file read-only (e.g., `./config/feeds.json:/config/feeds.json:ro,Z`):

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
