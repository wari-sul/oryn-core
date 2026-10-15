-- 0004_resolve_channel_account — webhook → tenant resolution for the gateway (T4; BUILD-PLAN §6 A3-4).
--
-- A webhook names its channel account (e.g. a Page id), not a tenant, so the
-- gateway must look the account up before any tenant is known. channel_accounts
-- is RLS-scoped like every tenant table; the only cross-tenant read is this
-- SECURITY DEFINER function, with the same hygiene as orphis_claim_jobs (0003):
-- owned by orphis_system, pinned search_path, EXECUTE revoked from PUBLIC and
-- granted to orphis_app only. It returns the account id, its tenant and the
-- secret reference (a name such as env:HMAC_MOCK_SECRET, never the secret) —
-- everything else is read afterwards under WithTenant(tenant_id).

-- +goose Up

-- Only the column-level read this function needs.
GRANT SELECT (id, tenant_id, channel, external_id, secret_ref) ON public.channel_accounts TO orphis_system;

-- +goose StatementBegin
CREATE FUNCTION public.orphis_resolve_channel_account(p_channel text, p_external_id text)
RETURNS TABLE (channel_account_id uuid, tenant_id uuid, secret_ref text)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT a.id, a.tenant_id, a.secret_ref
    FROM public.channel_accounts a
    WHERE a.channel = p_channel AND a.external_id = p_external_id
$$;
-- +goose StatementEnd

-- Grants before the ownership change (see 0003).
REVOKE ALL ON FUNCTION public.orphis_resolve_channel_account(text, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.orphis_resolve_channel_account(text, text) TO orphis_app;
ALTER FUNCTION public.orphis_resolve_channel_account(text, text) OWNER TO orphis_system;

-- +goose Down
DROP FUNCTION public.orphis_resolve_channel_account(text, text);
REVOKE SELECT (id, tenant_id, channel, external_id, secret_ref) ON public.channel_accounts FROM orphis_system;
