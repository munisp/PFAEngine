-- 0026_esign.sql — digital agreement execution (e-sign) sessions and the
-- executed-document freeze ledger (Wave 13 Track A).
--
-- R1 driver: the PenCom digitalisation circular (PenCom/INSP/CIR/Surv/2026/
-- 927) requires digital onboarding AND benefits processing with digital
-- agreement execution, executed documents FROZEN WITH CRYPTOGRAPHIC HASH,
-- and audit trails capturing IP address, timestamp, device id and OTP
-- evidence. The platform already had electronic document submission
-- (internal/docupload, server-side SHA-256 at upload) but no execution
-- step: a member could upload an agreement, never sign it.
--
-- Two tables behind internal/esign (engine) + internal/store.ESignRepo
-- (write-through, DB-wins Restore per tenant):
--
--   esign_session — one OTP-gated signing session over a subject
--   (member | benefit_claim | onboarding) and a document. The
--   agreement_hash is SHA-256 over the document bytes fetched through the
--   engine's DocumentSource seam, cross-checked against the upload-time
--   SHA-256 docupload recorded (fail-closed on divergence — a tampered
--   blob can never be executed). otp_code_hash stores only the SHA-256 of
--   the one-time code (never the code itself) so restored sessions stay
--   verifiable without persisting a usable credential. Status machine:
--   PENDING -> SIGNED | EXPIRED | CANCELLED (terminal states are never
--   reopened; enforced by the engine and mirrored by the repo upsert
--   guard).
--
--   document_freeze — the executed-document freeze ledger. One row per
--   (tenant, document): an executed document is frozen exactly once, its
--   frozen_hash = SHA-256(agreement_hash | signer | timestamp) computed at
--   execution. Rows form a PER-TENANT hash chain like audit_event
--   (H(n) = sha256(H(n-1) | freeze row)); the repo assigns seq explicitly
--   under a tenant-scoped advisory lock (pg_advisory_xact_lock) so
--   concurrent executions can never fork the chain — see
--   internal/store/esign_repo.go for the fork analysis. prev_hash stores
--   the derived hash of the previous tenant row ("" for the root); the
--   row hash itself is derivable from the stored fields, so it is not
--   duplicated into a column.
--
-- WORM posture: like the pcc_application register (0024) these tables are
-- deliberately NOT trigger-WORM — engine-enforced immutability is the
-- house style. There is no UPDATE/DELETE path to document_freeze anywhere
-- in the codebase (insert-only repo), and esign_session only mutates
-- through the lifecycle transitions above. Defence in depth comes from
-- chain verification (Engine.Verify / freeze-evidence route).
--
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS.

CREATE TABLE IF NOT EXISTS esign_session (
    tenant_id         TEXT NOT NULL,
    id                TEXT NOT NULL,
    subject_type      TEXT NOT NULL
                      CHECK (subject_type IN ('member', 'benefit_claim', 'onboarding')),
    subject_id        TEXT NOT NULL,
    document_id       TEXT NOT NULL,
    agreement_hash    TEXT NOT NULL CHECK (agreement_hash ~ '^[0-9a-f]{64}$'),
    status            TEXT NOT NULL DEFAULT 'PENDING'
                      CHECK (status IN ('PENDING', 'SIGNED', 'EXPIRED', 'CANCELLED')),
    status_reason     TEXT,          -- explicit fail-closed reason (e.g. OTP sender unconfigured)
    otp_ref           TEXT,          -- delivery reference from the OTP sender seam
    otp_code_hash     TEXT,          -- SHA-256 hex of the one-time code (never the code)
    otp_expires_at    TIMESTAMPTZ,
    signed_by         TEXT,          -- verified signer identity (claims actor)
    signed_at         TIMESTAMPTZ,
    signer_ip         TEXT,          -- edge-verified client IP (gateway strips client headers)
    signer_device_id  TEXT,          -- X-Device-Id device fingerprint header
    signer_user_agent TEXT,
    created_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at        TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, id)
);

-- Session lookup by signing subject (member self-service history, claim and
-- onboarding case execution status).
CREATE INDEX IF NOT EXISTS esign_session_subject_idx
    ON esign_session (tenant_id, subject_type, subject_id);

-- Expiry sweep: pending sessions past their OTP validity.
CREATE INDEX IF NOT EXISTS esign_session_pending_expiry_idx
    ON esign_session (tenant_id, otp_expires_at) WHERE status = 'PENDING';

CREATE TABLE IF NOT EXISTS document_freeze (
    tenant_id         TEXT NOT NULL,
    document_id       TEXT NOT NULL,
    frozen_hash       TEXT NOT NULL CHECK (frozen_hash ~ '^[0-9a-f]{64}$'),
    freeze_reason     TEXT NOT NULL,
    esign_session_id  TEXT,          -- nullable: freezes can also come from non-esign flows
    frozen_by         TEXT NOT NULL,
    frozen_at         TIMESTAMPTZ NOT NULL,
    prev_hash         TEXT NOT NULL DEFAULT '',  -- derived hash of the previous tenant row ('' = root)
    seq               BIGSERIAL NOT NULL,
    PRIMARY KEY (tenant_id, document_id),
    UNIQUE (seq)
);

-- Chain tip + verification scans are seq-ordered per tenant.
CREATE INDEX IF NOT EXISTS document_freeze_tenant_seq_idx
    ON document_freeze (tenant_id, seq);
