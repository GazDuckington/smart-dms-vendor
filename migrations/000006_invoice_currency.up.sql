-- Manual invoices can be issued in IDR (default) or USD. AmountMicro stays in
-- the invoice's own micro-unit; CreditAmountMicro is always the equivalent
-- micro-USD amount written to the gateway ledger. Existing invoices were all
-- USD under migration 000005, so backfill them 1:1.

ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS exchange_rate BIGINT NOT NULL DEFAULT 1;

ALTER TABLE invoices
    ADD COLUMN IF NOT EXISTS credit_amount_micro BIGINT;

UPDATE invoices
SET credit_amount_micro = amount_micro
WHERE credit_amount_micro IS NULL;

ALTER TABLE invoices
    ALTER COLUMN credit_amount_micro SET NOT NULL;

-- New invoices default to IDR in the console/API. Existing rows keep their USD
-- face value and exchange_rate = 1 from the column default.
ALTER TABLE invoices
    ALTER COLUMN currency SET DEFAULT 'IDR';
