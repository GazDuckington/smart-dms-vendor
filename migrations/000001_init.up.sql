-- ai-gateway schema — tenants, subscriptions, usage ledger.
-- Schema is owned by golang-migrate (the app no longer AutoMigrates). The
-- gateway binary guards on these tables existing at boot.

CREATE TABLE IF NOT EXISTS subscriptions (
    id                   INTEGER PRIMARY KEY AUTOINCREMENT,
    name                 TEXT    NOT NULL UNIQUE,
    monthly_input_tokens INTEGER NOT NULL DEFAULT 0,
    monthly_output_tokens INTEGER NOT NULL DEFAULT 0,
    created_at           DATETIME,
    updated_at           DATETIME
);

CREATE TABLE IF NOT EXISTS tenants (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    name            TEXT    NOT NULL,
    key             TEXT    NOT NULL UNIQUE,
    balance         INTEGER NOT NULL,
    enabled         INTEGER NOT NULL DEFAULT 1,
    subscription_id INTEGER REFERENCES subscriptions(id) ON DELETE SET NULL,
    created_at      DATETIME,
    updated_at      DATETIME
);

CREATE INDEX IF NOT EXISTS idx_tenants_subscription_id ON tenants (subscription_id);

CREATE TABLE IF NOT EXISTS usage_records (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    tenant_id     INTEGER NOT NULL,
    model         TEXT    NOT NULL,
    kind          TEXT    NOT NULL,
    input_tokens  INTEGER NOT NULL,
    output_tokens INTEGER NOT NULL,
    cost_micro    INTEGER NOT NULL,
    created_at    DATETIME
);

CREATE INDEX IF NOT EXISTS idx_usage_records_tenant_id ON usage_records (tenant_id);
CREATE INDEX IF NOT EXISTS idx_usage_records_created_at ON usage_records (created_at);