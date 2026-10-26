# ============================================================================
# ai-gateway — vendor-controlled token metering + billing gateway. Ships as a
# second container alongside the DMS backend; the DMS only ever talks to this
# API. Owns models, prompt templates, provider keys and the metering ledger.
# ============================================================================

FROM golang:1.26-alpine AS builder
WORKDIR /app
ENV CGO_ENABLED=0 GOOS=linux GOARCH=amd64
COPY go.mod ./
RUN go mod download
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o ai-gateway .

FROM alpine:3.20
WORKDIR /app
RUN adduser -D -u 10001 dms
COPY --from=builder /app/ai-gateway /app/ai-gateway
# OfficeCLI — agentic document editing (binary, no model)
RUN apk add --no-cache curl ca-certificates bash && bash -c 'curl -fsSL https://officecli.ai/install.sh | bash' && cp /root/.local/bin/officecli /usr/local/bin/officecli || cp /home/*/.local/bin/officecli /usr/local/bin/officecli || true && ls -la /usr/local/bin/officecli
COPY config.yaml /app/config.yaml
USER dms
EXPOSE 8091
ENV GATEWAY_CONFIG_PATH=/app/config.yaml
ENTRYPOINT ["/app/ai-gateway"]