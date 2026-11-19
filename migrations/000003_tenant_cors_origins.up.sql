-- Per-tenant CORS allow-list: browser origins (domains or IP:port) allowed for
-- this tenant, stored as a JSON array of strings (GORM []string <-> text).
-- At runtime the gateway merges these lists across all ENABLED tenants into
-- its effective browser allow-list; API keys still gate every endpoint.
ALTER TABLE tenants ADD COLUMN allowed_origins TEXT NOT NULL DEFAULT '[]';