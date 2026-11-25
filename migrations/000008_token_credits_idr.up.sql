-- Token-credit ledger + IDR commercial fields.
-- Token credits are the primary prepaid balance unit (1,000,000 micro-credits = 1 credit).

ALTER TABLE tenants
  ADD COLUMN IF NOT EXISTS balance_token_micro BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS overage_credit_limit_token_micro BIGINT;

-- Backfill from legacy micro-USD balance: micro-USD * idr_per_usd = credit micro-units (1 credit = Rp 1).
UPDATE tenants
SET balance_token_micro = GREATEST(0, balance_micro) * 16000
WHERE balance_token_micro = 0 AND balance_micro <> 0;

ALTER TABLE subscriptions
  ADD COLUMN IF NOT EXISTS currency TEXT NOT NULL DEFAULT 'IDR',
  ADD COLUMN IF NOT EXISTS monthly_price_micro BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS included_token_credits BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS token_pack_price_micro BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS token_pack_credits BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS overage_price_micro_per_credit BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS overage_credit_limit_token_micro BIGINT NOT NULL DEFAULT 0;

ALTER TABLE billing_events
  ADD COLUMN IF NOT EXISTS token_credits_micro BIGINT NOT NULL DEFAULT 0,
  ADD COLUMN IF NOT EXISTS currency TEXT NOT NULL DEFAULT 'IDR';

ALTER TABLE invoices
  ADD COLUMN IF NOT EXISTS token_credits_micro BIGINT NOT NULL DEFAULT 0;

ALTER TABLE usage_records
  ADD COLUMN IF NOT EXISTS token_credits_micro BIGINT NOT NULL DEFAULT 0;
