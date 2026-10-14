# Orphis — command surface (BUILD-PLAN §5 + AGENTS.md).
# Stubs print "not implemented — lands in T<n>" and exit 1: a stub must never look like success.

-include .env
export

.DEFAULT_GOAL := help

define stub
	@echo "$@: not implemented — lands in $(1)" >&2; exit 1
endef

.PHONY: help up down migrate test run-gateway run-core simulate burst smoke-live

help: ## list targets
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-12s %s\n", $$1, $$2}'

up: ## start postgres + redis (docker compose), wait until healthy
	docker compose up -d --wait

down: ## stop postgres + redis
	docker compose down

migrate: ## apply migrations
	$(call stub,T2)

test: ## all tests — must be green before any commit
	go vet ./...
	go test ./...

run-gateway: ## run the channel gateway
	go run ./cmd/gateway

run-core: ## run the core (workers + agent runtime + orchestrator)
	go run ./cmd/core

simulate: ## 300-customer flash-sale simulation → artifacts/report.json
	$(call stub,T11)

burst: ## stock-race test (must pass: exactly 20 of 100 commits)
	$(call stub,T8)

smoke-live: ## OPTIONAL real-model smoke (needs DEEPSEEK_API_KEY)
	$(call stub,T13)
