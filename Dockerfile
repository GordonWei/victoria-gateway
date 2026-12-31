# victoria-gateway container image: receives Alertmanager webhooks, pulls the
# surrounding Loki logs for the alerting host, asks a local LLM to
# summarize what's going on, and pushes the summary to Telegram. See
# deploy/ for docker-compose wiring.

FROM golang:1.26.12@sha256:32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3 AS builder
WORKDIR /src
COPY go.mod go.sum ./
# proxy.golang.org sometimes drops a stream mid-download; what did arrive
# stays cached, so a retry only fetches the rest.
RUN go mod download || go mod download || go mod download
COPY . .
# VERSION and COMMIT end up in `victoria-gateway version` and the
# victoria_gateway_build_info metric. Pass them explicitly, e.g.
#   docker build --build-arg VERSION=v1.14.0 --build-arg COMMIT=$(git rev-parse --short HEAD) .
# Not derived from `git describe` here: the build context has no .git, and
# an untagged commit would describe as vX.Y.Z-N-gSHA anyway. Unset, they
# fall back to "docker"/"unknown", the same version string as before.
ARG VERSION=docker
ARG COMMIT=unknown
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags "-X main.version=${VERSION} -X main.commit=${COMMIT}" -o /out/victoria-gateway ./cmd/victoria-gateway/

# Alpine, not distroless: when this misbehaves in a home lab at 11pm, a
# `docker exec sh` to poke at the mounted config beats reaching for a debug
# sidecar. The image is still small (Alpine base + one static binary).
FROM alpine:3.25@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
# Ownership marker for the official MCP Registry: it reads this label from
# the published image and checks it matches the server.json name.
LABEL io.modelcontextprotocol.server.name="io.github.GordonWei/victoria-gateway"
RUN apk add --no-cache ca-certificates
RUN adduser -D -H -u 10001 victoriagw
COPY --from=builder /out/victoria-gateway /usr/local/bin/victoria-gateway
USER victoriagw

ENV VICTORIA_GATEWAY_CONFIG=/etc/victoria-gateway/config.yaml
EXPOSE 8090

ENTRYPOINT ["victoria-gateway"]
