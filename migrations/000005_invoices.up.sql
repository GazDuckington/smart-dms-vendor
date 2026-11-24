-- Vendor-issued manual invoices. Metering and balance debits are automatic,
-- but issuing an invoice and moving money into the prepaid balance stay
-- operator actions. Marking an invoice paid writes a billing_events row through
-- the same idempotent credit path as trusted payment proofs.

CREATE TABLE IF NOT EXISTS invoices (
    id              BIGSERIAL PRIMARY KEY,
    ref             TEXT NOT NULL UNIQUE,
    tenant_id       BIGINT NOT NULL REFERENCES tenants(id) ON DELETE CASCADE,
    status          TEXT NOT NULL DEFAULT 'draft',
    currency        TEXT NOT NULL DEFAULT 'USD',
    amount_micro    BIGINT NOT NULL CHECK (amount_micro > 0),
    period_start    TEXT,
    period_end      TEXT,
    due_date        TEXT,
    lines           TEXT NOT NULL DEFAULT '[]',
    note            TEXT,
    billing_event_id BIGINT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    sent_at         TIMESTAMPTZ,
    paid_at         TIMESTAMPTZ,
    void_at         TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_invoices_tenant_status
    ON invoices (tenant_id, status, created_at DESC);
