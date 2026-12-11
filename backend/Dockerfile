# Copyright The Linux Foundation and each contributor to LFX.
# SPDX-License-Identifier: MIT

# ── Build stage ──────────────────────────────────────────────────────────────
FROM golang:1.26-alpine AS builder

WORKDIR /build

# Cache dependencies separately from source code
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags "-s -w" \
    -o /build/initiatives-api ./cmd/initiatives-api \
 && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags "-s -w" \
    -o /build/ledger-stats-sync ./cmd/ledger-stats-sync \
 && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags "-s -w" \
    -o /build/mentorship-sync ./cmd/mentorship-sync \
 && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags "-s -w" \
    -o /build/migrate ./cmd/migrate \
 && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags "-s -w" \
    -o /build/fga-backfill ./cmd/fga-backfill \
 && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags "-s -w" \
    -o /build/b2b-org-backfill ./cmd/b2b-org-backfill \
 && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags "-s -w" \
    -o /build/ledger-reconcile ./cmd/ledger-reconcile

# ── Final stage ───────────────────────────────────────────────────────────────
FROM alpine:3.20

# ca-certificates is required for outbound TLS (Auth0 JWKS, Stripe, Ledger, OTLP).
# Security: run as non-root user
RUN apk add --no-cache ca-certificates \
    && addgroup -S appgroup && adduser -S appuser -G appgroup -u 65532

WORKDIR /app
COPY --from=builder /build/initiatives-api ./initiatives-api
COPY --from=builder /build/ledger-stats-sync ./ledger-stats-sync
COPY --from=builder /build/mentorship-sync ./mentorship-sync
COPY --from=builder /build/migrate ./migrate
COPY --from=builder /build/fga-backfill ./fga-backfill
COPY --from=builder /build/b2b-org-backfill ./b2b-org-backfill
COPY --from=builder /build/ledger-reconcile ./ledger-reconcile
COPY cmd/mentorship-sync/testdata/ /app/testdata/

USER appuser

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD wget -qO- http://localhost:8080/livez || exit 1

ENTRYPOINT ["/app/initiatives-api"]
