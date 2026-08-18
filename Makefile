# Smart DMS AI gateway — Makefile (VENDOR side)
# ------------------------------------------------------------------------------
# Build + run the gateway independently of the DMS app stack. The gateway does
# not share docker networks with the app; the DMS talks to it over HTTP with an
# X-API-Key header per request.
# ------------------------------------------------------------------------------

SHELL := /bin/bash

include .env
export

.PHONY: build up down logs test dev rebuild

build:
	docker compose build

up: build
	docker compose up -d

down:
	docker compose down

logs:
	docker compose logs -f

rebuild:
	docker compose up -d --build

test:
	go test ./... -count=1

# Native run (hot iteration); config + sqlite live in this repo.
dev:
	GATEWAY_CONFIG_PATH=config.yaml \
	GATEWAY_DB_PATH=./dev-gateway.db \
	PORT=8091 \
	go run .