# Smart DMS AI gateway — Makefile (VENDOR side)
# ------------------------------------------------------------------------------
# Build + run the gateway independently of the DMS app stack. The gateway does
# not share docker networks with the app; the DMS talks to it over HTTP with an
# X-API-Key header per request. The SQLite schema is owned by golang-migrate:
# `make migrate-up` must run before the gateway boots (up/dev do this for you).
# ------------------------------------------------------------------------------

SHELL := /bin/bash

include .env
export
export GOTOOLCHAIN := local

GO  := go
GOPATH_VAL ?= $(shell go env GOPATH)
GOBIN_DIR := $(if $(GOPATH_VAL),$(GOPATH_VAL)/bin,$(HOME)/go/bin)

# CPU vs GPU inference. Base compose.yaml is CPU-only; setting
# OLLAMA_GPU_ENABLED=1 in .env layers compose.gpu.yaml (nvidia device
# reservation) on top for GPU hosts. Every docker compose call below goes
# through $(COMPOSE) so build/up/down/logs/rebuild all stay consistent.
ifeq ($(strip $(OLLAMA_GPU_ENABLED)),1)
COMPOSE := docker compose -f compose.yaml -f compose.gpu.yaml
else
COMPOSE := docker compose
endif

# PostgreSQL schema managed by golang-migrate. The gateway runs its OWN cluster
# (this repo's `postgres` service, database smart_gateway) — fully separate from
# the client's smart_dms database. DSN lives in .env as GATEWAY_DATABASE_URL.
MIGRATIONS_DIR  ?= migrations
# Force the gateway's OWN DSN. `:=` (not `?=`) so an inherited DATABASE_URL
# from the DMS repo's Makefile (which exports its smart_dms DSN when it recurses
# into this repo via gateway-up) can never hijack our migrations.
DATABASE_URL    := $(GATEWAY_DATABASE_URL)
MIGRATE_VERSION := v4.19.1
MIGRATE_BIN     := $(GOBIN_DIR)/migrate
MIGRATE         := $(MIGRATE_BIN) -path $(MIGRATIONS_DIR) -database "$(DATABASE_URL)"

.PHONY: build console-build up up-db down logs test dev rebuild model-sync \
        migrate-install migrate-up migrate-down migrate-drop migrate-version migrate-create migrate-force

console-build: ## build vendor console frontend
	cd console-frontend && (bun install && bun run build)

build:
	@rm -f ai-gateway
	$(COMPOSE) build

# Bring the whole gateway stack up, standalone (no DMS required): start its own
# Postgres first, migrate, then launch the gateway + Ollama.
up: build
	$(COMPOSE) up -d postgres
	@echo "waiting for gateway postgres..."
	@for i in $$(seq 1 30); do \
		docker inspect -f '{{.State.Health.Status}}' smart-dms-gateway-postgres 2>/dev/null | grep -q healthy && break; \
		sleep 1; \
	done
	$(MAKE) migrate-up
	$(COMPOSE) up -d

up-db: ## Start only the gateway's Postgres (needed before `make dev`)
	$(COMPOSE) up -d postgres

down:
	$(COMPOSE) down

logs:
	$(COMPOSE) logs -f

rebuild:
	$(COMPOSE) up -d --build

# Pull every ollama-provider model listed in config.yaml into the Ollama
# container, then restart the gateway so it reloads the live-mounted config.
# Editing config.yaml + `make model-sync` is all it takes to switch local
# models — no image rebuild required. Uses the same awk extraction (single
# source) as the ollama-init.sh entrypoint.
model-sync:
	@mods=$$(awk -f scripts/list-ollama-models.awk config.yaml | sort -u); \
	test -n "$$mods" || { echo "no ollama-provider models found in config.yaml"; exit 1; }; \
	for m in $$mods; do \
		echo "== pulling $$m =="; \
		docker exec smart-dms-vendor-ollama ollama pull "$$m" || exit 1; \
	done; \
	$(COMPOSE) restart ai-gateway

test:
	go test ./... -count=1
	cd anydoc-sidecar && npm test

# Native run (hot iteration); config + the gateway's own Postgres live locally.
# Requires the gateway Postgres to be up (`make up` or `make up-db`).
dev: migrate-up
	GATEWAY_CONFIG_PATH=config.yaml \
	GATEWAY_DATABASE_URL=$(DATABASE_URL) \
	PORT=8091 \
	go run .

# ---------------------------------------------------------------------------
# Migrations (golang-migrate CLI) against the gateway's OWN smart_gateway
# Postgres — same DB the container uses, so the running gateway's schema is
# always manageable from the host, and by any remote SQL client over TCP.
# ---------------------------------------------------------------------------
migrate-install: ## Build the migrate CLI (postgres + sqlite drivers)
	@mkdir -p $(GOBIN_DIR)
	@if [ ! -x "$(MIGRATE_BIN)" ]; then \
		echo "Installing golang-migrate $(MIGRATE_VERSION) into $(GOBIN_DIR)"; \
		$(GO) install -tags 'postgres sqlite3' github.com/golang-migrate/migrate/v4/cmd/migrate@$(MIGRATE_VERSION); \
	else \
		echo "migrate already installed at $(MIGRATE_BIN)"; \
	fi

migrate-up: migrate-install ## Apply all pending migrations
	$(MIGRATE) up

migrate-down: migrate-install ## Roll back the most recent migration
	$(MIGRATE) down 1

migrate-drop: migrate-install ## Drop every schema (WARNING: destructive)
	$(MIGRATE) drop

migrate-version: migrate-install ## Show current schema version
	$(MIGRATE) version

migrate-force: migrate-install ## Force version (usage: make migrate-force v=000001)
	@test -n "$(v)" || (echo "missing: v=version"; exit 1)
	$(MIGRATE) force $(v)

migrate-create: migrate-install ## New migration pair (usage: make migrate-create name=slug)
	@test -n "$(name)" || (echo "missing: name=slug"; exit 1)
	$(MIGRATE_BIN) create -ext sql -dir $(MIGRATIONS_DIR) -seq "$(name)"
