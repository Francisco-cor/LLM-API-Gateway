# syntax=docker/dockerfile:1.7
# Base images are pinned by digest (the multi-arch index digest, so buildx can
# still pick the host platform). The tag stays for humans and for Dependabot,
# which tracks the `docker` ecosystem and opens chore(docker) PRs with the new
# tag+digest pair; resolve a bump with:
#   docker buildx imagetools inspect golang:1.26-alpine
# Never edit only one half: a stale digest silently keeps the old image.

FROM golang:1.27-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS builder
WORKDIR /src
ENV CGO_ENABLED=0

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY . .

ARG VERSION=dev
ARG COMMIT=unknown
# Inject the same metadata that lands in the OCI labels so `gateway -version`
# and startup logs can identify the exact build. -trimpath keeps paths out.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    go build -trimpath -buildvcs=false \
      -ldflags="-s -w -buildid= -X github.com/Francisco-cor/LLM-API-Gateway/internal/version.Version=${VERSION} -X github.com/Francisco-cor/LLM-API-Gateway/internal/version.Commit=${COMMIT}" \
      -o /out/gateway ./cmd/gateway

FROM alpine:3.21@sha256:bc21487101ae47172509130ee1092cc273a831968d64b617776d1f69c81e42ab
ARG VERSION=dev
ARG COMMIT=unknown
LABEL org.opencontainers.image.title="llm-api-gateway" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${COMMIT}"

RUN apk --no-cache add ca-certificates
WORKDIR /app
RUN addgroup -S -g 65532 appgroup && adduser -S -u 65532 -G appgroup appuser
COPY --from=builder /out/gateway ./gateway
COPY config.yaml ./config.yaml
RUN chown appuser:appgroup ./gateway ./config.yaml

USER appuser
EXPOSE 8080 8081
# Readiness covers provider checks; /health is liveness-only and can stay green
# while the gateway is not ready to serve traffic.
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8080/readyz || exit 1
ENTRYPOINT ["./gateway", "-config", "config.yaml"]
