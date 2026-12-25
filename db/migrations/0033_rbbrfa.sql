-- 0033_rbbrfa.sql — Retirement Benefits Bond Redemption Fund Account
-- (RBBRFA, Wave 15 Track A).
--
-- Under the CPS, employers (especially Federal/State governments
-- transitioning from the Defined Benefits scheme) must fund a Retirement
-- Benefits Bond Redemption Fund Account that pays retiring employees'
-- ACCRUED RIGHTS (pre-CPS service, PRA 2014 s.15). PenCom requires
-- funded-status reporting against the outstanding accrued liability.
--
-- Three tables persist the internal/rbbrfa engine:
--
--   bond_fund       one fund account per (tenant, employer) — the pool
--                   employer appropriations / FAAC ISPO deductions /
--                   bond-issuance proceeds flow INTO. OPEN|CLOSED; a fund
--                   closes only at zero balance (engine-enforced).
--   bond_allocation money IN. unique (tenant_id, ref) is the idempotency
--                   key — a replayed allocation reference never
--                   double-funds the account (mirrors the engine's
--                   in-memory ref map and the ledger ref
--                   rbbrfa-alloc:{tenant}|{ref}).
--   bond_redemption money OUT — one accrued-rights grant paid to a
--                   retiring member. accrued_right_ref is the free-text
--                   seam linking to Track B's accrued-rights grant id
--                   (internal/accrued owns the grant lifecycle; this
--                   module only references it).
--
-- Balances are derived (sum allocations − sum redemptions) — the engine
-- recomputes them on boot restore (DB-wins) rather than trusting a
-- denormalised counter column. Ledger refs recorded on each row are the
-- WORM journal references (db/migrations/0013_worm_ledger.sql).
--
-- Idempotent: CREATE TABLE / INDEX IF NOT EXISTS. Money is integer kobo
-- (DA-03), CHECK > 0 on every amount.

CREATE TABLE IF NOT EXISTS bond_fund (
    tenant_id    TEXT NOT NULL,
    employer_id  TEXT NOT NULL,
    status       TEXT NOT NULL DEFAULT 'OPEN'
                 CHECK (status IN ('OPEN','CLOSED')),
    opened_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    closed_at    TIMESTAMPTZ,                        -- NULL until CLOSED (zero balance only, engine-enforced)
    PRIMARY KEY (tenant_id, employer_id)
);

COMMENT ON TABLE bond_fund IS
    'RBBRFA bond redemption fund accounts (0033, Wave 15 Track A). One per (tenant, employer); OPEN|CLOSED, close requires zero balance. Balance is derived from bond_allocation/bond_redemption rows.';

CREATE TABLE IF NOT EXISTS bond_allocation (
    tenant_id    TEXT NOT NULL,
    id           TEXT NOT NULL,
    employer_id  TEXT NOT NULL,
    source       TEXT NOT NULL
                 CHECK (source IN ('APPROPRIATION','FAAC_ISPO','BOND_ISSUANCE','OTHER')),
    amount_kobo  BIGINT NOT NULL CHECK (amount_kobo > 0),
    allocated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    ref          TEXT NOT NULL,                      -- caller idempotency key
    ledger_ref   TEXT NOT NULL DEFAULT '',           -- rbbrfa-alloc:{tenant}|{ref}
    PRIMARY KEY (tenant_id, id)
);

-- Idempotency-by-ref: a replayed allocation reference never double-funds.
CREATE UNIQUE INDEX IF NOT EXISTS bond_allocation_ref_uniq
    ON bond_allocation (tenant_id, ref);

CREATE INDEX IF NOT EXISTS bond_allocation_employer_idx
    ON bond_allocation (tenant_id, employer_id, allocated_at);

COMMENT ON TABLE bond_allocation IS
    'RBBRFA allocations into the bond fund (0033, Wave 15 Track A): employer appropriations / FAAC ISPO / bond issuance. unique (tenant_id, ref) is the idempotency key; ledger_ref is the WORM journal reference rbbrfa-alloc:{tenant}|{ref}.';

CREATE TABLE IF NOT EXISTS bond_redemption (
    tenant_id         TEXT NOT NULL,
    id                TEXT NOT NULL,
    employer_id       TEXT NOT NULL,
    member_id         TEXT NOT NULL,
    accrued_right_ref TEXT NOT NULL DEFAULT '',      -- free-text seam to Track B's accrued-rights grant id
    amount_kobo       BIGINT NOT NULL CHECK (amount_kobo > 0),
    redeemed_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    ledger_ref        TEXT NOT NULL DEFAULT '',      -- rbbrfa-redeem:{tenant}|{id}
    PRIMARY KEY (tenant_id, id)
);

CREATE INDEX IF NOT EXISTS bond_redemption_employer_idx
    ON bond_redemption (tenant_id, employer_id, redeemed_at);

CREATE INDEX IF NOT EXISTS bond_redemption_member_idx
    ON bond_redemption (tenant_id, member_id);

COMMENT ON TABLE bond_redemption IS
    'RBBRFA redemptions out of the bond fund (0033, Wave 15 Track A): accrued-rights grants paid to retiring members. accrued_right_ref links to the accrued-rights grant (Track B, internal/accrued); ledger_ref is the WORM journal reference rbbrfa-redeem:{tenant}|{id}.';
