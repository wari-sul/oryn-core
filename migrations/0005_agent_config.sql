-- 0005_agent_config — agent config v1 + turn record (T15; BUILD-PLAN §6, §7.4).
--
-- tenant_config_versions is the append-only version history of each tenant's
-- agent config: tenant_settings.config holds the active document and
-- tenant_settings.version names the active (latest) version. Append-only is
-- enforced, not promised: the app role gets SELECT + INSERT only, an explicit
-- REVOKE taking away UPDATE/DELETE (0001's default privileges grant them to
-- every new table). agent_turns is likewise append-only (one row per agent
-- turn, written by T7/T9's outcome transaction).
--
-- Cross-tenant path: the console's tenant picker needs the tenant id list
-- before any tenant is known — orphis_list_tenant_ids, a SECURITY DEFINER
-- function with the A3-4 hygiene (orphis_system, pinned search_path, EXECUTE
-- revoked from PUBLIC, granted to orphis_app only; ids only). After it returns
-- an id, everything else runs under WithTenant.

-- +goose Up

CREATE TABLE tenant_config_versions (
    tenant_id   uuid NOT NULL REFERENCES tenants (id),
    version     int NOT NULL CHECK (version >= 1),
    config      jsonb NOT NULL,
    created_at  timestamptz NOT NULL DEFAULT now(),
    created_by  text NOT NULL DEFAULT '',
    PRIMARY KEY (tenant_id, version)
);

-- One row per agent turn: the debug pane and eval record (§6). Holds customer
-- text — same retention class as messages. state_before/state_after are §7.3
-- names; in_message_ids is the batch the turn answered (empty until T9
-- persists inbound messages).
CREATE TABLE agent_turns (
    id                    uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
    tenant_id             uuid NOT NULL REFERENCES tenants (id),
    conversation_id       uuid NOT NULL,
    in_message_ids        uuid[] NOT NULL DEFAULT '{}',
    config_version        int,
    provider              text,
    model                 text,
    system_prompt_sha256  text,
    request               jsonb,
    state_before          text,
    state_after           text,
    tool_calls            jsonb,
    guardrail             jsonb,
    reply_text            text,
    latency_ms            int,
    prompt_tokens         int,
    completion_tokens     int,
    created_at            timestamptz NOT NULL DEFAULT now(),
    FOREIGN KEY (tenant_id, conversation_id) REFERENCES conversations (tenant_id, id)
);

CREATE INDEX agent_turns_tenant_conversation_idx
    ON agent_turns (tenant_id, conversation_id, created_at);

-- RLS: the same recipe as every tenant table (0001).
ALTER TABLE tenant_config_versions ENABLE ROW LEVEL SECURITY;
ALTER TABLE tenant_config_versions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON tenant_config_versions
    USING (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);

ALTER TABLE agent_turns ENABLE ROW LEVEL SECURITY;
ALTER TABLE agent_turns FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON agent_turns
    USING (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid)
    WITH CHECK (tenant_id = nullif(current_setting('app.tenant_id', true), '')::uuid);

-- App grants: both tables are append-only — SELECT + INSERT, never UPDATE or
-- DELETE (the default privileges from 0001 granted the full set to any new
-- table, so the revoke is what pins the append-only property).
GRANT SELECT, INSERT ON tenant_config_versions, agent_turns TO orphis_app;
REVOKE UPDATE, DELETE ON tenant_config_versions, agent_turns FROM orphis_app;

-- Platform config stub (CONCEPT §4.14: T15 stubs the column, a future task
-- fills it — nothing in Sprint 1 reads or writes it).
ALTER TABLE tenant_settings ADD COLUMN IF NOT EXISTS platform_config jsonb;

-- Data migration: convert every existing pre-v1 tenant_settings.config to the
-- §7.4 v1 document and write a tenant_config_versions row for every existing
-- version, so nothing is left that strict decoding rejects and every active
-- version has history. Runs as the owner, which (non-superuser) FORCE RLS
-- would blind to other tenants' rows: lift FORCE for this transaction only —
-- the migration is atomic, so FORCE is never off outside it.
ALTER TABLE tenant_settings NO FORCE ROW LEVEL SECURITY;
ALTER TABLE tenant_config_versions NO FORCE ROW LEVEL SECURITY;
-- +goose StatementBegin
DO $$
DECLARE
    pre_v1 jsonb;
    conv   jsonb;
    req    jsonb;
    feat   text;
    s record;
BEGIN
    FOR s IN SELECT tenant_id, version, config FROM tenant_settings LOOP
        pre_v1 := s.config;
        -- A document already in v1 shape (schema = 1 and an agent object with a
        -- disclosure) keeps its document; only its history row is backfilled.
        IF (pre_v1 ->> 'schema')::int = 1 AND jsonb_typeof(pre_v1 -> 'agent') = 'object'
           AND coalesce(pre_v1 #>> '{agent,disclosure}', '') <> '' THEN
            conv := pre_v1;
        ELSE
            -- required_fields: keep the old list's order (filtered to the
            -- §7.4 contact subset), then guarantee the two mandatory entries.
            req := '[]'::jsonb;
            FOR feat IN SELECT value FROM jsonb_array_elements_text(
                            coalesce(pre_v1 -> 'required_fields', '[]'::jsonb)) LOOP
                IF feat IN ('name', 'phone', 'address') AND NOT (req @> jsonb_build_array(feat)) THEN
                    req := req || jsonb_build_array(feat);
                END IF;
            END LOOP;
            FOR feat IN SELECT f FROM unnest(ARRAY['phone', 'address']) AS f LOOP
                IF NOT (req @> jsonb_build_array(feat)) THEN
                    req := req || jsonb_build_array(feat);
                END IF;
            END LOOP;
            conv := jsonb_build_object(
                'schema', 1,
                'agent', jsonb_build_object(
                    'name', '',
                    -- CONCEPT §12: new configs start from the platform's
                    -- default disclosure copy.
                    'disclosure', 'ami AI assistant',
                    'tone', CASE WHEN pre_v1 ->> 'persona_tone' IN ('friendly', 'formal', 'playful')
                                 THEN pre_v1 ->> 'persona_tone' ELSE 'friendly' END,
                    'emoji', 'none',
                    -- §7.4: keep the value when it is already a v1 one
                    -- (the seed's "bn-en" is not; it becomes "auto").
                    'language', CASE WHEN pre_v1 ->> 'language' IN ('auto', 'bn', 'banglish', 'en')
                                     THEN pre_v1 ->> 'language' ELSE 'auto' END,
                    'greeting', '',
                    'max_reply_chars', 600),
                'business', jsonb_build_object(
                    'store_name', '', 'about', '', 'hours', '',
                    'service_area', '', 'delivery_time', ''),
                'commerce', jsonb_build_object(
                    'payment_methods', coalesce((
                        SELECT coalesce(jsonb_agg(jsonb_build_object(
                                       'method', m,
                                       'prepay', CASE WHEN m = 'cod' THEN 'none' ELSE 'full' END,
                                       'instructions', '') ORDER BY ord), '[]'::jsonb)
                        FROM jsonb_array_elements_text(coalesce(pre_v1 -> 'payment_methods', '[]'::jsonb))
                            WITH ORDINALITY AS t(m, ord)
                        WHERE m IN ('cod', 'bkash', 'nagad', 'bank')
                    ), '[]'::jsonb),
                    'delivery_charge', jsonb_build_object(
                        'flat', COALESCE(NULLIF(pre_v1 #>> '{delivery_charge,inside_dhaka}', '')::int, 60)),
                    'max_qty_per_order', 5,
                    'required_fields', req),
                'knowledge', jsonb_build_object(
                    'policies', jsonb_build_object('returns', '', 'exchange', '', 'warranty', ''),
                    'faq', '[]'::jsonb),
                'handover', jsonb_build_object(
                    'keywords', '[]'::jsonb, 'message', '', 'quiet_minutes', 60),
                'guardrails', jsonb_build_object(
                    'banned_topics', '[]'::jsonb, 'unknown_answer', 'say_not_listed'));
            -- At least one payment method (the app role's commerce rules require
            -- it): fall back to plain COD when the old document named none.
            IF conv #> '{commerce,payment_methods}' = '[]'::jsonb THEN
                conv := jsonb_set(conv, '{commerce,payment_methods}',
                    '[{"method":"cod","prepay":"none","instructions":""}]'::jsonb);
            END IF;
        END IF
        ;
        INSERT INTO tenant_config_versions (tenant_id, version, config, created_by)
        VALUES (s.tenant_id, s.version, conv, 'migration:0005')
        ON CONFLICT (tenant_id, version) DO NOTHING;
        -- Backfill only what the active row actually was before: never overwrite
        -- an already-v1 active document.
        IF conv IS DISTINCT FROM pre_v1 THEN
            UPDATE tenant_settings ts
            SET config = conv
            WHERE ts.tenant_id = s.tenant_id AND ts.version = s.version;
        END IF;
    END LOOP;
END
$$;
-- +goose StatementEnd
ALTER TABLE tenant_settings FORCE ROW LEVEL SECURITY;
ALTER TABLE tenant_config_versions FORCE ROW LEVEL SECURITY;

-- The console's tenant list (§6, v1.6): the only cross-tenant read before a
-- tenant is known — ids only, the name is fetched under WithTenant afterwards.
-- orphis_system needs only the column the function reads. Extends §6's
-- privilege list (A3-4: table privileges only where its functions read).
GRANT SELECT (id) ON public.tenants TO orphis_system;

-- +goose StatementBegin
CREATE FUNCTION public.orphis_list_tenant_ids()
RETURNS TABLE (tenant_id uuid)
LANGUAGE sql
STABLE
SECURITY DEFINER
SET search_path = pg_catalog, pg_temp
AS $$
    SELECT t.id
    FROM public.tenants t
    ORDER BY t.id
$$;
-- +goose StatementEnd

-- Grants before the ownership change (see 0003): the ACL moves with the owner.
REVOKE ALL ON FUNCTION public.orphis_list_tenant_ids() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION public.orphis_list_tenant_ids() TO orphis_app;
ALTER FUNCTION public.orphis_list_tenant_ids() OWNER TO orphis_system;

-- +goose Down
DROP FUNCTION public.orphis_list_tenant_ids();
REVOKE SELECT (id) ON public.tenants FROM orphis_system;
ALTER TABLE tenant_settings DROP COLUMN IF EXISTS platform_config;
DROP TABLE agent_turns, tenant_config_versions;
