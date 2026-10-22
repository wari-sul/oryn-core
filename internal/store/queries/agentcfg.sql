-- Agent config v1 (T15; BUILD-PLAN §7.4). tenant_settings.version is the
-- active (latest) config version; tenant_config_versions is the append-only
-- history. Every query names its tenant explicitly (A3-5) and runs under
-- store.WithTenant — RLS fails closed when the scope is missing.

-- name: GetActiveConfigVersion :one
SELECT version FROM tenant_settings WHERE tenant_id = $1;

-- name: GetConfigVersion :one
SELECT config, version FROM tenant_config_versions
WHERE tenant_id = $1 AND version = $2;

-- name: InsertConfigVersion :exec
INSERT INTO tenant_config_versions (tenant_id, version, config, created_by)
VALUES ($1, $2, $3, $4);

-- Optimistic save: WHERE version = the expected version — 0 rows means
-- another save moved the active version first (agentcfg.ErrConflict).
-- name: UpdateTenantSettingsVersion :execrows
UPDATE tenant_settings SET config = $1, version = $2
WHERE tenant_id = $3 AND version = $4;

-- name: ListConfigVersions :many
SELECT version, created_at, created_by FROM tenant_config_versions
WHERE tenant_id = $1 ORDER BY version DESC;

-- name: InsertAgentTurn :one
INSERT INTO agent_turns (tenant_id, conversation_id, in_message_ids,
    config_version, provider, model, system_prompt_sha256, request,
    state_before, state_after, tool_calls, guardrail, reply_text,
    latency_ms, prompt_tokens, completion_tokens)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16)
RETURNING id;

-- Cross-tenant tenant picker: the SECURITY DEFINER function (migration 0005)
-- is the only path that lists tenants before any tenant is known; it returns
-- ids only and the caller reads each name under WithTenant.
-- name: ListTenantIDs :many
SELECT * FROM public.orphis_list_tenant_ids();

-- Seed: one v1 history row per tenant, idempotent on the (tenant, version) PK.
-- name: SeedConfigVersion :exec
INSERT INTO tenant_config_versions (tenant_id, version, config, created_by)
VALUES ($1, $2, $3, $4)
ON CONFLICT (tenant_id, version) DO NOTHING;
