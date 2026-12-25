# PFAEngine service image — one Dockerfile builds every cmd/<service>
# binary (Tranche 8 hardening: multi-stage, static, non-root, healthcheck).
#
#   docker build -f deploy/Dockerfile --build-arg SERVICE=member-svc -t pfaengine/member-svc .
#
# Services read PORT (per-service defaults; compose maps host ports 1:1).
FROM golang:1.23 AS build
ARG SERVICE
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal ./internal
COPY cmd ./cmd
# Wave 16: internal/tbledger binds the TigerBeetle native client (cgo),
# and internal/store imports it transitively — the whole module graph
# now requires cgo, so binaries are dynamically linked against glibc.
RUN CGO_ENABLED=1 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" -o /bin/service ./cmd/$SERVICE

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates wget && rm -rf /var/lib/apt/lists/* \
    && useradd -r -u 10001 pfa
COPY --from=build /bin/service /service
# cmd/migrate reads SQL files from MIGRATIONS_DIR at runtime; shipping
# db/migrations in the image lets SERVICE=migrate run as a self-contained
# one-shot (`docker compose up migrate`). Harmless for other services.
COPY db /app/db
ENV MIGRATIONS_DIR=/app/db/migrations
USER 10001
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=3s --start-period=5s --retries=3 \
    CMD wget -q -O /dev/null "http://127.0.0.1:${PORT:-8080}/healthz" || exit 1
ENTRYPOINT ["/service"]
