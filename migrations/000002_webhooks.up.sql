-- WebhookURL stores per-tenant alert callback URLs triggered on usage thresholds.
CREATE TABLE IF NOT EXISTS webhook_urls (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   BIGINT NOT NULL,
    url         TEXT NOT NULL,
    secret      TEXT NOT NULL,
    enabled     BOOLEAN NOT NULL DEFAULT true,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- AlertLog records webhook dispatch history for audit/compliance.
CREATE TABLE IF NOT EXISTS alert_logs (
    id          BIGSERIAL PRIMARY KEY,
    tenant_id   BIGINT NOT NULL,
    webhook_id  BIGINT,
    event       TEXT NOT NULL,
    payload     TEXT NOT NULL,
    http_status INT,
    error_msg   TEXT,
    sent_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS idx_alert_logs_tenant ON alert_logs(tenant_id, sent_at DESC);