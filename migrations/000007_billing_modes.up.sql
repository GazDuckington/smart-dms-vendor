ALTER TABLE subscriptions
  ADD COLUMN IF NOT EXISTS billing_mode TEXT NOT NULL DEFAULT 'prepaid';
ALTER TABLE subscriptions
  ADD COLUMN IF NOT EXISTS monthly_fee_micro BIGINT NOT NULL DEFAULT 0;
ALTER TABLE subscriptions
  ADD COLUMN IF NOT EXISTS overage_credit_limit_micro BIGINT NOT NULL DEFAULT 0;

ALTER TABLE tenants
  ADD COLUMN IF NOT EXISTS overage_credit_limit_micro BIGINT;

ALTER TABLE usage_records
  ADD COLUMN IF NOT EXISTS billing_bucket TEXT NOT NULL DEFAULT 'prepaid';
ALTER TABLE usage_records
  ADD COLUMN IF NOT EXISTS billed_invoice_id BIGINT;
ALTER TABLE usage_records
  ADD COLUMN IF NOT EXISTS billed_at TIMESTAMPTZ;

CREATE INDEX IF NOT EXISTS idx_usage_records_billing_bucket
  ON usage_records(tenant_id, created_at, billing_bucket, billed_invoice_id);

ALTER TABLE invoices
  ADD COLUMN IF NOT EXISTS kind TEXT NOT NULL DEFAULT 'manual';
ALTER TABLE invoices
  ADD COLUMN IF NOT EXISTS billing_period_start TEXT;
ALTER TABLE invoices
  ADD COLUMN IF NOT EXISTS billing_period_end TEXT;
ALTER TABLE invoices
  ADD COLUMN IF NOT EXISTS settlement_amount_micro BIGINT NOT NULL DEFAULT 0;
