-- 0032_agent_bundle.sql — promote the Wave 13 (C5) APA insurance-bundle
-- metadata on agent_activity from the ref-encoded stopgap to real columns
-- (Wave 14 Track C).
--
-- Wave 13 stored the bundle attachment (partner product code + premium
-- share in kobo) inside agent_activity.ref because no migration was
-- allowed that wave:
--
--   {callerRef}<US>bundle:{code}:{premium_kobo}          (caller ref set)
--   <US>bundle:{code}:{premium_kobo}<US>{activity id}    (no caller ref;
--                                                         the id suffix kept
--                                                         ref-less rows distinct
--                                                         under the partial
--                                                         unique index)
--
-- where <US> = chr(31) (unit separator). This migration adds real columns
-- and backfills the legacy ref-encoded rows, cleaning ref back to its
-- plain caller form (ref-less rows collapse to ''). New writes (Wave 14)
-- store the plain ref plus the columns; the ref-codec remains in code as
-- a read fallback for any legacy row not yet backfilled.
--
-- Unique-index semantics: agent_activity_ref_uniq is a PARTIAL index
-- (WHERE ref <> ''), so ref-less rows never participated in it — new
-- plain-ref writes preserve idempotency-by-ref exactly, and ref-less
-- bundle rows no longer need the synthetic activity-id suffix.
--
-- Idempotent: ADD COLUMN IF NOT EXISTS; the backfill only touches rows
-- still carrying the encoded marker (bundle_code = '' and an encoded
-- ref), so a re-run is a no-op.

ALTER TABLE agent_activity ADD COLUMN IF NOT EXISTS bundle_code TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_activity ADD COLUMN IF NOT EXISTS bundle_premium_kobo BIGINT NOT NULL DEFAULT 0;

COMMENT ON COLUMN agent_activity.bundle_code IS
    'Wave 13/14 APA insurance-bundle partner product code ('''' = none). Backfilled from the ref-encoded stopgap by 0032.';
COMMENT ON COLUMN agent_activity.bundle_premium_kobo IS
    'Wave 13/14 APA insurance-bundle premium share, integer kobo (0 = none). Backfilled from the ref-encoded stopgap by 0032.';

-- Backfill the legacy ref-encoded rows: split on chr(31); segment 2 is
-- 'bundle:{code}:{premium_kobo}' in both encodings. The numeric guard
-- mirrors the Go codec's fail-closed parse (a malformed premium leaves
-- the row untouched for the read fallback to keep serving).
UPDATE agent_activity
SET bundle_code = split_part(split_part(ref, chr(31), 2), ':', 2),
    bundle_premium_kobo = split_part(split_part(ref, chr(31), 2), ':', 3)::bigint,
    ref = split_part(ref, chr(31), 1)
WHERE bundle_code = ''
  AND ref LIKE '%' || chr(31) || 'bundle:%'
  AND split_part(split_part(ref, chr(31), 2), ':', 2) <> ''
  AND split_part(split_part(ref, chr(31), 2), ':', 3) ~ '^-?[0-9]+$';
