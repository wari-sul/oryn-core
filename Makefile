# Orphis — command surface (BUILD-PLAN §5 + AGENTS.md).
# Stubs print "not implemented — lands in T<n>" and exit 1: a stub must never look like success.

-include .env
DATABASE_URL ?= postgres://orphis:orphis@localhost:5432/orphis?sslmode=disable
export

.DEFAULT_GOAL := help

define stub
	@echo "$@: not implemented — lands in $(1)" >&2; exit 1
endef

.PHONY: help up down migrate seed sqlc test run-gateway run-core ack-smoke simulate burst smoke-live demo demo-check

help: ## list targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

up: ## start postgres + redis (docker compose), wait until healthy
	docker compose up -d --wait

down: ## stop postgres + redis
	docker compose down

migrate: ## apply migrations (owner connection; idempotent)
	go run ./cmd/core migrate

seed: ## load fixtures/catalog_seed.json — 2 tenants + catalog (owner connection; idempotent)
	go run ./cmd/sim seed

sqlc: ## regenerate internal/store/db from migrations + queries (pinned sqlc image)
	docker run --rm -u "$$(id -u):$$(id -g)" -v "$(CURDIR):/src" -w /src sqlc/sqlc:1.31.1 generate

test: ## all tests — needs Postgres (make up); must be green before any commit
	go vet ./...
	go test -count=1 ./...

run-gateway: ## run the channel gateway
	go run ./cmd/gateway

run-core: ## run the core (workers + agent runtime + orchestrator)
	go run ./cmd/core

ack-smoke: ## CP1: 300 req/s signed webhooks against a running gateway (no core running) → artifacts/cp1_ack.json
	go run ./cmd/sim ack-smoke

simulate: ## 300-customer flash-sale simulation → artifacts/report.json
	$(call stub,T11)

burst: ## stock-race test (T8, CP2): exactly 20 of 100 commits
	go test -run 'TestBurst' -count=1 -v ./internal/tools/

smoke-live: ## OPTIONAL real-model smoke (needs DEEPSEEK_API_KEY)
	$(call stub,T13)

demo: ## gateway + core (core serves the console / test inbox)
	./scripts/demo.sh

demo-check: ## scripted demo walk-through, fake provider (CI)
	@token=$${ADMIN_TOKEN:-}; \
	if [ -z "$$token" ] || [ "$$token" = "dev-admin-token-change-me" ]; then \
	  token=$$(openssl rand -hex 32 2>/dev/null || head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n'); \
	fi; \
	ADMIN_TOKEN="$$token" \
	LLM_PROVIDER=fake FAKE_MODE=scripted FAKE_SCRIPT=fixtures/demo_script.yaml \
	GATEWAY_PORT=18081 CONSOLE_ADDR=127.0.0.1:18082 CORE_METRICS_PORT=18090 GATEWAY_URL=http://127.0.0.1:18081 \
	HMAC_MOCK_SECRET="$${HMAC_MOCK_SECRET:-dev-demo-check-secret}" \
	go run ./cmd/sim demo-check
