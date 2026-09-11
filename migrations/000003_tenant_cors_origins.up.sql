-- Per-tenant CORS allow-list: browser origins (domains or IP:port) that may
-- call the gateway while presenting THIS tenant's API key. Stored as a JSON
-- array of strings (GORM []string <-> text). Empty/[] = only the global
-- allow-list (GATEWAY_CORS_ORIGINS) and same-origin requests apply.
ALTER TABLE tenants ADD COLUMN allowed_origins TEXT NOT NULL DEFAULT '[]';