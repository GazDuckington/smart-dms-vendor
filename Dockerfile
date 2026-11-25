# ============================================================================
# ai-gateway — vendor-controlled token metering + billing gateway. Ships as a
# second container alongside the DMS backend; the DMS only ever talks to this
# API. Owns models, prompt templates, provider keys and the metering ledger.
# ============================================================================

FROM oven/bun:1 AS frontend
WORKDIR /app/console-frontend
COPY console-frontend/package.json console-frontend/bun.lock* ./
RUN bun install --frozen-lockfile || bun install
COPY console-frontend/ ./
RUN bun run build

FROM golang:1.26-alpine AS builder
WORKDIR /app
ENV CGO_ENABLED=0 GOOS=linux GOARCH=amd64
COPY go.mod ./
RUN go mod download
COPY . .
COPY --from=frontend /app/console/dist ./console/dist
RUN go build -trimpath -ldflags="-s -w" -o ai-gateway .

FROM debian:bookworm-slim
RUN apt-get update -qq && apt-get install -y -qq curl ca-certificates bash libgcc-s1 libstdc++6 libicu72 && rm -rf /var/lib/apt/lists/*
WORKDIR /app
RUN useradd -m -u 10001 dms
COPY --from=builder /app/ai-gateway /app/ai-gateway
COPY --from=builder /app/console /app/console
COPY officecli /usr/local/bin/officecli
COPY config.yaml /app/config.yaml
RUN chmod +x /usr/local/bin/officecli && chown -R dms:dms /app /usr/local/bin/officecli
USER dms
EXPOSE 8091
ENV GATEWAY_CONFIG_PATH=/app/config.yaml
ENTRYPOINT ["/app/ai-gateway"]