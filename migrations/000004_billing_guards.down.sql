DROP TABLE IF EXISTS billing_events;

ALTER TABLE usage_records
    DROP COLUMN IF EXISTS charge_status,
    DROP COLUMN IF EXISTS attempted_cost_micro;
