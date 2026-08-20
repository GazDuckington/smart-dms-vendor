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

GO  := go
GOBIN_DIR := $(shell go env GOPATH)/bin

# SQLite schema managed by golang-migrate (built with the sqlite3 driver).
MIGRATIONS_DIR ?= migrations
DB_PATH       ?= gateway.db
MIGRATE_VERSION := v4.19.1
MIGRATE_BIN   := $(GOBIN_DIR)/migrate
MIGRATE       := $(MIGRATE_BIN) -path $(MIGRATIONS_DIR) -database "sqlite3://$(abspath $(DB_PATH))"

.PHONY: build up down logs test dev rebuild \
        migrate-install migrate-up migrate-down migrate-drop migrate-version migrate-create migrate-force

build:
	docker compose build

up: build migrate-up
	docker compose up -d

down:
	docker compose down

logs:
	docker compose logs -f

rebuild:
	docker compose up -d --build

test:
	go test ./... -count=1

# Native run (hot iteration); config + sqlite live in this repo. Migrations
# run against the SAME gateway.db the docker container bind-mounts.
dev: migrate-up
	GATEWAY_CONFIG_PATH=config.yaml \
	GATEWAY_DB_PATH=./gateway.db \
	PORT=8091 \
	go run .

# ---------------------------------------------------------------------------
# Migrations (golang-migrate CLI). DB_PATH is host-accessible and bind-mounted
# into the container (compose.yaml: ./gateway.db:/data/gateway.db), so these
# targets manage the schema the running gateway actually uses.
# ---------------------------------------------------------------------------
migrate-install: ## Build the migrate CLI (SQLite driver)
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