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
FROM alpine:3.20
WORKDIR /app
RUN adduser -D -u 10001 dms
RUN apk add --no-cache curl ca-certificates bash libgcc libstdc++
COPY --from=builder /app/ai-gateway /app/ai-gateway
COPY --from=builder /app/console /app/console
# COPY officecli /usr/local/bin/officecli  # rebuilt separately; binary missing from repo
# RUN chmod +x /usr/local/bin/officecli
COPY config.yaml /app/config.yaml
USER dms
EXPOSE 8091
ENV GATEWAY_CONFIG_PATH=/app/config.yaml
ENTRYPOINT ["/app/ai-gateway"]