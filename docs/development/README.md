# Local Development Documentation

See [LongMorse-EPUB Technical Design](../designs/longmorse-epub.md) and [OPDS 2.0 Feed Reader Design](../designs/opds2-feeds.md) for current architecture, package boundaries (`internal/opds2` separable from `LongMorse` core/cache/upstream), and offline fixture testing workflows.

## Building & Testing

```sh
make build   # builds longmorse-epub and longmorse-epub-probe plus web/dist/worker.js
make test    # runs go test -race -count=1 -cover ./..., tsc --noEmit, and TypeScript worker tests
make lint    # runs gofmt, go vet, and golangci-lint
make hygiene # checks tracked files for disallowed local filesystem paths
```
