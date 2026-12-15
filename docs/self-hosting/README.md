# Self-Hosting & Deployment Documentation

Use [deploy/podman-compose.yml](../../deploy/podman-compose.yml) and [deploy/examples/plugins.json](../../deploy/examples/plugins.json) to test or deploy `LongMorse-EPUB` alongside `longmorse-core` with zero outbound network egress (`longmorse_internal` only).

## Standalone Local Compose Stack

1. **Build local images:**
   ```sh
   make container
   make -C ../LongMorse container
   ```
2. **Prepare an external runtime directory (outside the git checkout):**
   ```sh
   DEPLOY_DIR="../longmorse-epub-deploy"
   mkdir -p "$DEPLOY_DIR/data" "$DEPLOY_DIR/config"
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
1. Copy the `longmorse-epub` service block from [deploy/podman-compose.yml](../../deploy/podman-compose.yml) into your Compose file (`networks: [longmorse_internal]`).
2. Append `,http://longmorse-epub:8083` to `LONGMORSE_PLUGIN_URL_ALLOWLIST` on `longmorse-core`.
3. Add the `"epub"` object from [deploy/examples/plugins.json](../../deploy/examples/plugins.json) to your `config/plugins.json` and run `podman compose up -d`.
