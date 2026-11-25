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
  token pricing and `billing.default_output_reserve_tokens` (global chat output
  cap / spend reserve). Edit + `make model-sync` or restart to apply — no
  rebuild.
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
- Before a paid provider call, the gateway reserves the estimated worst-case
  cost against **available** balance (DB balance minus in-flight holds) and
  rejects with `402` when it does not fit. Concurrent calls therefore cannot
  all spend the same remaining credit. The hold is released and settled by the
  real token counts in `meter()`. Zero balance remains a hard stop even for
  free models.
- Every chat call reserves `billing.default_output_reserve_tokens` output
  tokens when its task does not set `num_predict`, and the same value caps the
  provider's `num_predict`. A client cannot avoid the reserve by omitting or
  changing `task`; a task override still wins. Estimates are deliberately
  coarse (bytes/4) and actual output is capped, so unusually expensive inputs
  can still settle as `insufficient` and are recorded for reconciliation.
- Token purchases and payment notifications accept an `idempotency_key`. Repeating the
  same key never credits twice. `transaction_id` and then `invoice_ref` are
  fallback keys. Tenant proofs and trusted credits use **separate namespaces**
  (`pending:<tenant>:<ref>` vs `credit:<tenant>:<ref>`), so a tenant cannot
  pre-claim the key of a later legitimate payment notification.
- Manual invoices are vendor-issued records in `invoices`. The console defaults
  to **IDR** but also supports **USD**. Amounts are micro-units of the invoice's
  currency (`amount_micro`, `lines[].unit_amount_micro`). IDR invoices are
  converted to the micro-USD ledger at a rate frozen on the invoice: pass
  `exchange_rate` explicitly or let the gateway use `billing.idr_per_usd` /
  `GATEWAY_IDR_PER_USD` (default `16000`). `credit_amount_micro` is the resulting
  ledger amount; USD invoices credit 1:1. The console creates drafts, prints a
  browser-ready invoice, sends or voids it, and `mark-paid` credits the prepaid
  token balance exactly once in the same transaction as the `billing_events` row
  (`credit:<tenant>:invoice:<ref>`). Tenants can read only their own invoice via
  `GET /v1/invoice/{ref}`; only the admin key can issue or pay one.

  ```bash
  # Admin-key token credit (credits immediately; retry-safe)
  curl -X POST http://localhost:8091/api/admin/tenants/1/token-purchases \
    -H "X-API-Key: $GATEWAY_ADMIN_KEY" -H 'Content-Type: application/json' \
    -d '{"amount_micro":1000000,"idempotency_key":"PAY-2026-11-001"}'

  # Tenant-submitted proof (recorded as pending; NEVER credits)
  curl -X POST http://localhost:8091/v1/tenant-status \
    -H "X-API-Key: $TENANT_KEY" -H 'Content-Type: application/json' \
    -d '{"status":"paid","invoice_ref":"INV-1","transaction_id":"TX-1","amount_micro":1000000,"proof_url":"https://pay.test/INV-1"}'

  # Trusted payment notification (admin key only; credits immediately)
  curl -X POST http://localhost:8091/api/admin/payment-proof \
    -H "X-API-Key: $GATEWAY_ADMIN_KEY" -H 'Content-Type: application/json' \
    -d '{"tenant_key":"...","invoice_ref":"INV-1","transaction_id":"TX-1","amount_micro":1000000}'

  # Operator reviews and approves pending proofs exactly once
  curl http://localhost:8091/api/admin/billing-events \
    -H "X-API-Key: $GATEWAY_ADMIN_KEY"
  curl -X POST http://localhost:8091/api/admin/billing-events/1/approve \
    -H "X-API-Key: $GATEWAY_ADMIN_KEY"

  # Manual IDR invoice (Rp25,000 = 25_000_000_000 micro-IDR at 16,000 IDR/USD):
  # omit exchange_rate to use the configured default; add "currency":"USD" and
  # a micro-USD amount for a USD invoice.
  curl -X POST http://localhost:8091/api/admin/invoices \
    -H "X-API-Key: $GATEWAY_ADMIN_KEY" -H 'Content-Type: application/json' \
    -d '{"ref":"INV-2026-001","tenant_id":1,"currency":"IDR","amount_micro":25000000000}'
  curl -X POST http://localhost:8091/api/admin/invoices/INV-2026-001/mark-paid \
    -H "X-API-Key: $GATEWAY_ADMIN_KEY" -H 'Content-Type: application/json' \
    -d '{"transaction_id":"TX-2026-001"}'
  ```

  `/v1/tenant-status` always authenticates with a **tenant** key and can only
  create pending proofs. Crediting lives on `/api/admin/payment-proof`, which
  requires `GATEWAY_ADMIN_KEY`; body-supplied `tenant_key`/`tenant_id` fields
  are ignored on the tenant endpoint. `GET /api/tenant` and the admin tenant
  views also expose `usage_this_month.attempted_cost_micro` and
  `unpaid_calls`.

## Notes

- The gateway's Postgres is a *separate cluster* from the client's `smart_dms`
  DB — the client DB holds no pricing/token data. Remote SQL (DBeaver/etc.)
  connects to the host's published `5433` / `smart_gateway`.
- To point a tenant DMS here: set `GATEWAY_URL` in the tenant's `.env` to this
  host's address (LAN IP or public URL) and `GATEWAY_API_KEY` to the key from
  the console. See `../smart-dms/README.md`.