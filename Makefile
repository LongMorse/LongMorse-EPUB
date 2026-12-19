.PHONY: web-build build test lint container clean hygiene

web-build:
	npm run build:worker

build: web-build
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o longmorse-epub ./cmd/longmorse-epub
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o longmorse-epub-probe ./cmd/longmorse-epub-probe

test: web-build
	go test -race -count=1 -cover ./...
	npm run typecheck
	npm test

lint: web-build
	@unformatted=$$(gofmt -l .); \
	if [ -n "$$unformatted" ]; then \
		echo "Unformatted Go files:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi
	go vet ./...
	golangci-lint run ./...

container:
	podman build -t localhost/longmorse-epub:local -f Containerfile .

clean:
	rm -rf longmorse-epub longmorse-epub-probe web/dist dist-test

hygiene:
	@bad=$$(git ls-files | xargs -r grep -nE '([/]home/[A-Za-z0-9._-]+|[/]Users/[A-Za-z0-9._-]+|C:\\Users\\[A-Za-z0-9._-]+)' || true); \
	if [ -n "$$bad" ]; then \
		echo "Disallowed local filesystem paths in tracked files:"; \
		echo "$$bad"; \
		exit 1; \
	fi
