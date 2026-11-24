# Smart DMS — AI Gateway (vendor control plane)

Vendor-owned AI backend for the [Smart DMS](https://github.com/smart-dms) stack.
Every DMS tenant forwards all AI work here: chat, embeddings, summaries and
document conversion, metered + billed per tenant token spend. Fully
**standalone** — it runs its own PostgreSQL (`smart_gateway`), its own model
runtime (Ollama) and an anydoc+pandoc conversion sidecar, so it needs no DMS
stack at all.

Platform: Go + GORM + golang-migrate, Docker Compose. Runs on **any host**;
designed to live in one place while tenant DMS instances run anywhere else
(e.g. gateway in RU, tenants in SG/NZ/ID) and reach it over the network.

## Services (one compose project)

| Service | Container | Notes |
| ------- | --------- | ----- |
| `ai-gateway` | `smart-dms-vendor` | API on `:8091`, embedded superadmin console at `/` |
| `postgres` | `smart-dms-gateway-postgres` | gateway's OWN cluster (subscriptions, tenants, usage ledger); LAN port 5433 |
| `ollama` | `smart-dms-vendor-ollama` | local model runtime (vendor compute), `ollama-init.sh` pulls `config.yaml` models |
| `anydoc` | `smart-dms-vendor-anydoc` | document conversion sidecar (any → markdown via anydoc, markdown → target via pandoc), `:8082` |

Ports are published on all host interfaces (the gateway is a network service);
restrict them with a host firewall/security group. **Every API endpoint is
gated by a key** — tenant `X-API-Key` for `/v1/*` + `/api/tenant`, the vendor
`GATEWAY_ADMIN_KEY` for `/api/admin/*`.

## Quick start

```bash
cp .env.example .env    # set GATEWAY_ADMIN_KEY, POSTGRES_* etc.
make up                 # Postgres → migrate → gateway + ollama + anydoc
```

- Console: open `http://<host>:8091/`, log in with `GATEWAY_ADMIN_KEY`.
  Provision tenants → the console generates a unique key per tenant
  (share via a secure channel). Manage subscription classes, token allotments,
  prepaid balances and **per-tenant CORS allow-lists**.
- `make dev` — native hot-iteration binary against the same Postgres.
- `make model-sync` — pull every `config.yaml` model into Ollama, restart gateway.
- `make test` / `go test ./...` — suite (SQLite in-memory).
- Migrations: `make migrate-up` / `migrate-down` (golang-migrate; schema owned
  here, never GORM auto-migrate). Change tracking lives in `todo.md` of the DMS
  repo as well as git history.

## Config

- `config.yaml` (live-mounted read-only into the container and the Ollama
  container): model catalog, provider keys, vendor prompt templates, per-model
  token pricing. Edit + `make model-sync` or restart to apply — no rebuild.
- `.env`: `GATEWAY_ADMIN_KEY`, `OLLAMA_*`, `POSTGRES_*`, `ANYDOC_PORT`.
  Browser CORS has **no global env setting** — see below.

## Multi-tenant / CORS model

- **Server-to-server (usual path):** each tenant DMS backend calls
  `https://<gateway>:8091/v1/*` with **its own** `X-API-Key`. No `Origin`
  header → always allowed, CORS irrelevant.
- **Single source of truth:** set each tenant's browser origins once via
  `GET/PUT /api/admin/tenants/{id}/cors-origins` (or the tenant edit form in the
  console). The gateway's effective allow-list is the union of `allowed_origins`
  of all **enabled** tenants, read from the DB on every request. There is no
  second global list to edit; disabling a tenant drops its origins immediately
  and adding an origin to an active tenant allows it without a restart.
- **Keyless public probes work too:** because the check is DB-driven rather than
  key-driven, a browser on an active tenant's origin can call public endpoints
  such as `/healthz`. API keys still gate every protected endpoint — CORS never
  grants access by itself, and responses never set credentials.
- **Same-origin** (the embedded console) is always allowed. `"*"` in any active
  tenant's list allows any browser origin. `OPTIONS` preflights are answered
  generically; the actual request is where the origin check runs.
- **Admin API:** everything under `/api/admin/*` requires `GATEWAY_ADMIN_KEY`.

## Billing correctness

The ledger separates **attempted** cost from the amount actually debited, and
credit operations are safe to retry:

- `usage_records.charge_status` is `paid` or `insufficient`.
  `attempted_cost_micro` is what the tokens would have cost; `cost_micro`
  remains the amount actually removed from the balance so totals stay honest.
  Historical rows are backfilled to `attempted_cost_micro = cost_micro` by
  migration `000004`.
- Before a paid provider call, the gateway rejects a request with `402` when
  the estimated input cost plus any configured `num_predict` output reserve
  exceeds the prepaid balance. For tasks without `num_predict`, output is only
  known afterward; an unaffordable reply is still delivered but recorded as
  `insufficient` for reconciliation. Zero balance remains a hard stop even for
  free models.
- Top-ups and payment notifications accept an `idempotency_key`. Repeating the
  same key never credits twice. For compatibility, `transaction_id` and then
  `invoice_ref` are used as fallback keys for `POST /v1/tenant-status`.

  ```bash
  # Admin-key credit (credits immediately; retry-safe)
  curl -X POST http://localhost:8091/api/admin/tenants/1/topup \
    -H "X-API-Key: $GATEWAY_ADMIN_KEY" -H 'Content-Type: application/json' \
    -d '{"amount_micro":1000000,"idempotency_key":"PAY-2026-11-001"}'

  # Tenant-submitted proof (recorded as pending; never self-credits)
  curl -X POST http://localhost:8091/v1/tenant-status \
    -H "X-API-Key: $TENANT_KEY" -H 'Content-Type: application/json' \
    -d '{"status":"paid","invoice_ref":"INV-1","transaction_id":"TX-1","amount_micro":1000000,"proof_url":"https://pay.test/INV-1"}'

  # Operator reviews and approves exactly once
  curl http://localhost:8091/api/admin/billing-events \
    -H "X-API-Key: $GATEWAY_ADMIN_KEY"
  curl -X POST http://localhost:8091/api/admin/billing-events/1/approve \
    -H "X-API-Key: $GATEWAY_ADMIN_KEY"
  ```

  A trusted caller using `GATEWAY_ADMIN_KEY` on `/v1/tenant-status` may credit
  directly by including `tenant_key` or `tenant_id`; a tenant key only records
  a pending proof. `GET /api/tenant` and the admin tenant views also expose
  `usage_this_month.attempted_cost_micro` and `unpaid_calls`.

## Notes

- The gateway's Postgres is a *separate cluster* from the client's `smart_dms`
  DB — the client DB holds no pricing/token data. Remote SQL (DBeaver/etc.)
  connects to the host's published `5433` / `smart_gateway`.
- To point a tenant DMS here: set `GATEWAY_URL` in the tenant's `.env` to this
  host's address (LAN IP or public URL) and `GATEWAY_API_KEY` to the key from
  the console. See `../smart-dms/README.md`.