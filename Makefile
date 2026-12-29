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
	@python3 -c 'import re, sys; \
		cf = open("Containerfile").read(); \
		go_cf = re.search(r"FROM\s+\S*golang:(\d+\.\d+)", cf); \
		nd_cf = re.search(r"FROM\s+\S*node:(\d+)", cf); \
		assert go_cf and nd_cf, "Missing golang/node FROM lines in Containerfile"; \
		expected = {"go": go_cf.group(1), "node": nd_cf.group(1)}; \
		errs = []; \
		[errs.append(f"{f}: {k}-version={v} != Containerfile {expected[k]}") \
		 for f in (".github/workflows/ci.yml", ".github/workflows/release.yml") \
		 for k, pat in (("go", r"go-version:\s*\"?(\d+\.\d+)\"?"), ("node", r"node-version:\s*\"?(\d+)\"?")) \
		 for v in re.findall(pat, open(f).read()) if v != expected[k]]; \
		errs and (print("\n".join(errs), file=sys.stderr), sys.exit(1)); \
		print("Toolchain versions aligned: go=%s, node=%s" % (expected["go"], expected["node"]))'
