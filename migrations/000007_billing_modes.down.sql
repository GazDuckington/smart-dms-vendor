ALTER TABLE invoices DROP COLUMN IF EXISTS settlement_amount_micro;
ALTER TABLE invoices DROP COLUMN IF EXISTS billing_period_end;
ALTER TABLE invoices DROP COLUMN IF EXISTS billing_period_start;
ALTER TABLE invoices DROP COLUMN IF EXISTS kind;

DROP INDEX IF EXISTS idx_usage_records_billing_bucket;
ALTER TABLE usage_records DROP COLUMN IF EXISTS billed_at;
ALTER TABLE usage_records DROP COLUMN IF EXISTS billed_invoice_id;
ALTER TABLE usage_records DROP COLUMN IF EXISTS billing_bucket;

ALTER TABLE tenants DROP COLUMN IF EXISTS overage_credit_limit_micro;

ALTER TABLE subscriptions DROP COLUMN IF EXISTS overage_credit_limit_micro;
ALTER TABLE subscriptions DROP COLUMN IF EXISTS monthly_fee_micro;
ALTER TABLE subscriptions DROP COLUMN IF EXISTS billing_mode;
