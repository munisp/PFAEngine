-- 0012_auth.sql — durable identity accounts (auth-hardening wave).
-- Before this migration staff/member accounts lived only in an in-memory
-- map inside identity/member-svc and were wiped on every restart. The
-- auth_account table is the Postgres-backed AccountStore used by
-- internal/authn.PGStore whenever DATABASE_URL is configured.
--
-- pass_hash is SHA-256(salt:password) where the salt derives from the
-- deployment SIGNING_SECRET (see internal/authn.hashPassword); TOTP
-- secrets (RFC 6238) are stored for MFA enrolment. disabled gates login
-- until the FR-520 staff onboarding case is approved.
CREATE TABLE IF NOT EXISTS auth_account (
    tenant_id   TEXT        NOT NULL,
    username    TEXT        NOT NULL,               -- account email
    pass_hash   TEXT        NOT NULL,
    totp_secret TEXT,                                -- NULL until MFA enrolment
    role        TEXT        NOT NULL DEFAULT '',     -- comma-separated RBAC roles
    disabled    BOOLEAN     NOT NULL DEFAULT FALSE,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, username)
);

-- Login looks up by username alone (email is globally unique in practice);
-- keep that path indexed without duplicating the PK.
CREATE INDEX IF NOT EXISTS auth_account_username_idx ON auth_account (username);
