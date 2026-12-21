# Multi-stage build for the MySync Go server.
# modernc.org/sqlite is pure Go: CGO_ENABLED=0, no C toolchain, static binary.
# Base images pinned by tag + digest (resolved from Docker Hub).
FROM golang:1.25.14-alpine3.24@sha256:1ae0735f00daffa3aaf1363a5184c0d2dc55c78e3db4ec70241cdac97bf84b59 AS builder

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Version metadata injected at build time (Makefile / compose build args).
ARG VERSION=v0.0.0-dev
ARG COMMIT=unknown

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath \
    -ldflags "-s -w -X mysync-server/internal/api.Version=${VERSION} -X mysync-server/internal/api.Commit=${COMMIT}" \
    -o mysync-server ./cmd

FROM alpine:3.24@sha256:f59abe656b692d901e184be3445e084786602108599d2a51d229c0f5a48c71bf

RUN apk --no-cache add ca-certificates wget

WORKDIR /app
RUN mkdir -p /app/data
COPY --from=builder /app/mysync-server .

RUN addgroup -g 1001 appuser && \
    adduser -D -u 1001 -G appuser appuser && \
    chown -R appuser:appuser /app
USER appuser

EXPOSE 8787

# Port is fixed at 8787 inside the container (SERVER_ADDRESS=:8787 in
# compose); publish/map a different host port if you need one.
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
  CMD wget --no-verbose --tries=1 --spider http://localhost:8787/healthz || exit 1

CMD ["./mysync-server"]
