-- ai-gateway schema — subscriptions, tenants, usage ledger (PostgreSQL).
-- Schema is owned by golang-migrate (the app never AutoMigrates). The gateway
-- binary guards on these tables existing at boot.

CREATE TABLE IF NOT EXISTS subscriptions (
    id                    BIGSERIAL PRIMARY KEY,
    name                  TEXT NOT NULL UNIQUE,
    monthly_input_tokens  BIGINT NOT NULL DEFAULT 0,
    monthly_output_tokens BIGINT NOT NULL DEFAULT 0,
    created_at            TIMESTAMPTZ,
    updated_at            TIMESTAMPTZ
);

CREATE TABLE IF NOT EXISTS tenants (
    id              BIGSERIAL PRIMARY KEY,
    name            TEXT NOT NULL,
    key             TEXT NOT NULL UNIQUE,
    balance         BIGINT NOT NULL,
    enabled         BOOLEAN NOT NULL DEFAULT true,
    subscription_id BIGINT REFERENCES subscriptions(id) ON DELETE SET NULL,
    created_at      TIMESTAMPTZ,
    updated_at      TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_tenants_subscription_id ON tenants (subscription_id);

CREATE TABLE IF NOT EXISTS usage_records (
    id            BIGSERIAL PRIMARY KEY,
    tenant_id     BIGINT NOT NULL,
    model         TEXT NOT NULL,
    kind          TEXT NOT NULL,
    input_tokens  BIGINT NOT NULL,
    output_tokens BIGINT NOT NULL,
    cost_micro    BIGINT NOT NULL,
    created_at    TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_usage_records_tenant_id ON usage_records (tenant_id);
CREATE INDEX IF NOT EXISTS idx_usage_records_created_at ON usage_records (created_at);