ALTER TABLE invoices ALTER COLUMN currency SET DEFAULT 'USD';
ALTER TABLE invoices DROP COLUMN IF EXISTS credit_amount_micro;
ALTER TABLE invoices DROP COLUMN IF EXISTS exchange_rate;
