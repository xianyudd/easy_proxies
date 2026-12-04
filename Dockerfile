FROM --platform=$BUILDPLATFORM node:22.20.0-bookworm-slim AS web-builder
WORKDIR /src/web
RUN corepack enable
COPY web/package.json web/pnpm-lock.yaml web/.npmrc ./
RUN pnpm install --frozen-lockfile
COPY web/index.html web/tsconfig.json web/vite.config.ts ./
COPY web/src ./src
COPY web/public ./public
COPY web/tests ./tests
RUN node --test tests/*.test.mjs && pnpm build

FROM --platform=$BUILDPLATFORM golang:1.26.10 AS builder
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
ARG GOPROXY=https://proxy.golang.org,direct
RUN go env -w GOPROXY=${GOPROXY} && go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY --from=web-builder /src/internal/monitor/assets/dist ./internal/monitor/assets/dist
RUN test -s internal/monitor/assets/dist/index.html \
    && CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} go build -mod=readonly -tags "with_utls with_quic with_grpc with_wireguard with_gvisor with_clash_api" -o easy_proxies ./cmd/easy_proxies

FROM debian:bookworm-slim AS runtime
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates gosu \
    && rm -rf /var/lib/apt/lists/* \
    && useradd -r -u 10001 easy \
    && mkdir -p /etc/easy_proxies \
    && chown -R easy:easy /etc/easy_proxies
WORKDIR /app
COPY --from=builder /src/easy_proxies /usr/local/bin/easy_proxies
COPY --chown=easy:easy config.example.yaml /etc/easy_proxies/config.yaml
COPY entrypoint.sh /usr/local/bin/entrypoint.sh
RUN chmod +x /usr/local/bin/entrypoint.sh
# Default pool and management ports, plus a sample multi-port range; EXPOSE does not publish them.
EXPOSE 2323 9091 24000-24200
ENTRYPOINT ["/usr/local/bin/entrypoint.sh"]
CMD ["--config", "/etc/easy_proxies/config.yaml"]
