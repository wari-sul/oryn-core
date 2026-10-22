#!/bin/sh
# make demo: migrate + seed + start gateway and core (core serves the
# console / test inbox), then print the console URL and the login token.
# Provider: an explicit LLM_PROVIDER always wins; when it is unset, deepseek
# if DEEPSEEK_API_KEY is set, else the fake provider (the precedence lives in
# cmd/core; this script only reports which one will be used). Token: if
# ADMIN_TOKEN is unset or the .env.example placeholder, a random one is
# generated for the run, so a fresh `cp .env.example .env && make demo`
# works. Ctrl-C stops both binaries. Logs: artifacts/demo-*.log.
set -eu

cd "$(dirname "$0")/.."

go run ./cmd/core migrate
go run ./cmd/sim seed

TOKEN="${ADMIN_TOKEN:-}"
if [ -z "$TOKEN" ] || [ "$TOKEN" = "dev-admin-token-change-me" ]; then
  TOKEN="$(openssl rand -hex 32 2>/dev/null || head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n')"
  export ADMIN_TOKEN="$TOKEN"
  echo "demo: generated a random ADMIN_TOKEN for this run" >&2
fi
if [ -z "${HMAC_MOCK_SECRET:-}" ]; then
  export HMAC_MOCK_SECRET="dev-mock-secret-change-me"
  echo "demo: HMAC_MOCK_SECRET unset, using the .env.example default for this run" >&2
fi

PROVIDER="${LLM_PROVIDER:-}"
if [ -z "$PROVIDER" ]; then
  if [ -n "${DEEPSEEK_API_KEY:-}" ]; then PROVIDER="deepseek"; else PROVIDER="fake"; fi
fi

# shellcheck disable=SC2086
CONSOLE="${CONSOLE_ADDR:-127.0.0.1:8082}"
GATEWAY="${GATEWAY_URL:-http://localhost:${GATEWAY_PORT:-8081}}"

mkdir -p artifacts
go run ./cmd/gateway >artifacts/demo-gateway.log 2>&1 &
GW=$!
go run ./cmd/core >artifacts/demo-core.log 2>&1 &
CORE=$!
trap 'kill $GW $CORE 2>/dev/null; wait 2>/dev/null' INT TERM

echo "console: http://$CONSOLE"
echo "token:   $TOKEN   (paste into the console login)"
echo "gateway: $GATEWAY"
echo "provider: $PROVIDER"
echo "logs:    artifacts/demo-gateway.log artifacts/demo-core.log (Ctrl-C stops both)"
wait
