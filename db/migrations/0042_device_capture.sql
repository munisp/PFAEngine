-- 0042_device_capture.sql — Wave 26 (Track: ML-A5-H9 §6 device-context
-- gap): honest, OPTIONAL device_id capture on the MEMBER-FACING money
-- paths.
--
-- docs/ML-A5-H9.md §6 documents that the production contribution extract
-- carries NO device_id: employer remittance files arrive in bulk and
-- carry no client device context, so PG-mode GNN graph context starts
-- member-only. The member-facing money paths are different — the request
-- originates from a member device (PWA top-up on the instant rails,
-- micropension contingent withdrawal, autopay plan registration), so the
-- client MAY supply an opaque device identifier that feeds the
-- device<->member graph edges the A5-ring-vs-H9 separation needs.
--
-- PRIVACY STANCE (NDPA): device_id is an OPAQUE, CLIENT-GENERATED
-- identifier (the PWA mints a random id per install/profile and rotates
-- it on demand). The platform never derives it from hardware ids, IMEI,
-- phone number, or any other PII, never requires it (capture is
-- fail-open: a missing device_id is a NULL row, never an error), and
-- records it only as a graph edge anchor. It is supplied via the
-- X-Device-ID request header (preferred) or the device_id body field.
--
-- What this migration adds:
--
--   1. member_device — the first-seen/last-seen registry backing the
--      "device familiarity" features (device_tenure idx 31 needs an
--      honest first_seen anchor). NOT WORM: last_seen advances on every
--      observation; first_seen is monotonic (LEAST) so a replayed or
--      backfilled observation can never rewind a device's tenure.
--   2. device_id on instant_topup (0022) — the member-facing instant
--      rail collection record. Nullable; pre-Wave-26 rows stay NULL
--      (backfill-compat: the encoder treats NULL as the "unknown"
--      bucket, exactly like channel/state on the remittance extract).
--   3. device_id on micropension_withdrawal (0027) — the contingent
--      withdrawal SLA record; the withdrawal leg is where A5 strikes.
--
-- Autopay debits themselves are server-side scheduled runs (the
-- autopay-run job mints the instant top-up; no client request exists at
-- debit time), so carrying device_id on autopay_run would be dishonest —
-- the member-device association is captured in member_device at plan
-- registration instead (the member-facing moment).
--
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS, ADD COLUMN IF NOT
-- EXISTS. Money is kobo (DA-03).

CREATE TABLE IF NOT EXISTS member_device (
    tenant_id   TEXT NOT NULL,
    member_id   TEXT NOT NULL,
    device_id   TEXT NOT NULL,
    first_seen  TIMESTAMPTZ NOT NULL DEFAULT now(), -- monotonic (LEAST on upsert): device-tenure anchor
    last_seen   TIMESTAMPTZ NOT NULL DEFAULT now(), -- advances (GREATEST on upsert)
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, member_id, device_id)
);

-- Ring-device lookup: every member observed on one device (the GNN
-- device<->member edge scan).
CREATE INDEX IF NOT EXISTS member_device_device_idx
    ON member_device (tenant_id, device_id);

COMMENT ON TABLE member_device IS
    'Member device registry (0042). Opaque client-generated ids only (fail-open capture via X-Device-ID / device_id body field; no hardware ids, no PII). first_seen is monotonic (LEAST) — the device-tenure feature anchor; last_seen advances (GREATEST). Not WORM.';

ALTER TABLE instant_topup ADD COLUMN IF NOT EXISTS device_id TEXT;
ALTER TABLE micropension_withdrawal ADD COLUMN IF NOT EXISTS device_id TEXT;

COMMENT ON COLUMN instant_topup.device_id IS
    'Optional opaque client device id captured at initiation (0042); NULL on pre-Wave-26 rows and when the client omits it (fail-open).';
COMMENT ON COLUMN micropension_withdrawal.device_id IS
    'Optional opaque client device id captured at withdrawal request (0042); NULL on pre-Wave-26 rows and when the client omits it (fail-open).';
