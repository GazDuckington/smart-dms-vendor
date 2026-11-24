-- Billing correctness: keep the attempted charge on every meter row even when
-- the prepaid balance could not cover it, and make credit operations safe to
-- retry. The client DB never sees any of this; it lives in the gateway ledger.

ALTER TABLE usage_records
    ADD COLUMN IF NOT EXISTS attempted_cost_micro BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS charge_status TEXT NOT NULL DEFAULT 'paid';

-- Existing rows were already charged (or deliberately free), so their
-- attempted amount is their recorded cost. Without this backfill the new
-- report columns would understate historical spend.
UPDATE usage_records SET attempted_cost_micro = cost_micro
    WHERE attempted_cost_micro = 0 AND charge_status = 'paid';

CREATE TABLE IF NOT EXISTS billing_events (
    id              BIGSERIAL PRIMARY KEY,
    external_ref    TEXT NOT NULL UNIQUE,
    tenant_id       BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    kind            TEXT NOT NULL,
    amount_micro    BIGINT NOT NULL,
    status          TEXT NOT NULL DEFAULT 'pending',
    invoice_ref     TEXT,
    transaction_id  TEXT,
    proof_url       TEXT,
    note            TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    credited_at     TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_billing_events_tenant_status
    ON billing_events (tenant_id, status, created_at DESC);
