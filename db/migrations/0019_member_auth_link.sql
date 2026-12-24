-- Wave 6 (member registry + auth linkage hardening).
-- 1. rsa_account.pin_fail_reason: makes the PenCom rejection reason durable
--    (FAILED status was already durable; the reason was memory-only).
-- 2. auth_account.person_id: explicit account->member link for the Wave-6
--    rsa_ids token resolution (email-join remains the fallback; this FK is
--    the stable path once backfilled). Idempotent.
ALTER TABLE rsa_account ADD COLUMN IF NOT EXISTS pin_fail_reason TEXT;

ALTER TABLE auth_account ADD COLUMN IF NOT EXISTS person_id TEXT REFERENCES person(id);
CREATE INDEX IF NOT EXISTS auth_account_person_idx ON auth_account (person_id);

-- Backfill the link by email match, tenant-scoped.
UPDATE auth_account a SET person_id = p.id
FROM person p
WHERE a.person_id IS NULL
  AND a.tenant_id = p.tenant_id
  AND lower(a.username) = lower(p.email);
