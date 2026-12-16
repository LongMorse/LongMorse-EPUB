# Stage 1: Build self-contained TypeScript Web Worker bundle
FROM docker.io/library/node:26-alpine AS web-builder
WORKDIR /src

COPY package.json package-lock.json tsconfig.json ./
RUN npm ci

COPY web ./web
RUN npm run build:worker

# Stage 2: Build static CGO_ENABLED=0 Go plugin binary with embedded samples and worker
FROM docker.io/library/golang:1.27-alpine AS go-builder
WORKDIR /src

RUN apk add --no-cache ca-certificates

COPY go.mod go.sum ./
RUN go mod download

COPY samples ./samples
COPY cmd ./cmd
COPY internal ./internal
COPY web/embed.go ./web/embed.go
COPY --from=web-builder /src/web/dist/worker.js ./web/dist/worker.js

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/longmorse-epub ./cmd/longmorse-epub

# Stage 3: Minimal scratch runtime running directly as non-root 65532:65532
FROM scratch

COPY --from=go-builder /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=go-builder /out/longmorse-epub /usr/local/bin/longmorse-epub

ENV PATH="/usr/local/bin:/usr/bin:/bin"
ENV EPUB_LISTEN_ADDR=":8083"
ENV EPUB_ENABLE_FEEDS="false"
ENV EPUB_CACHE_DIR="/cache"
USER 65532:65532
EXPOSE 8083

ENTRYPOINT ["/usr/local/bin/longmorse-epub"]
