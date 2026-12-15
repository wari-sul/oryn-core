-- 0008_payment_verification — payment verification stub (T10; BUILD-PLAN §8
-- card T10, §6 payment_verifications, CONCEPT §8.3).
--
-- 1. Transaction-id uniqueness per tenant: the partial unique index below
--    makes a second payment_verifications row carrying the same non-NULL
--    txn_id in one tenant uninsertable (CONCEPT §8.3 fraud control). Rows
--    without a txn id yet (the verification opens when the conversation
--    enters awaiting_verification, before the customer sends the id) never
--    collide. If duplicate txn ids already existed, creating the index
--    would fail the migration loudly rather than silently rewriting them.
-- 2. The order.followup producer is removed from order_commit (T10 — nothing
--    consumes those jobs; follow-ups are verification expiry plus
--    pending_news). Rows already queued by the old producer are deleted
--    here so none remains. The DELETE is a data migration under FORCE RLS
--    (§6): the migrating owner bound by FORCE with no tenant set would see
--    no rows, so FORCE is lifted around the statement inside this one
--    transaction (never off outside it). Down cannot restore deleted jobs;
--    it only drops the index.

-- +goose Up

CREATE UNIQUE INDEX payment_verifications_tenant_txn_uidx
    ON payment_verifications (tenant_id, txn_id)
    WHERE txn_id IS NOT NULL;

ALTER TABLE jobs NO FORCE ROW LEVEL SECURITY;
DELETE FROM jobs WHERE kind = 'order.followup';
ALTER TABLE jobs FORCE ROW LEVEL SECURITY;

-- +goose Down

DROP INDEX payment_verifications_tenant_txn_uidx;
