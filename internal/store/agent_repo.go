package store

// Wave 10 (NFR-10): Postgres repository for the APA KPI engine state —
// the activity log (agent_activity), the per-(agent, period) KPI
// assessments (agent_kpi_assessment) and the WORM commission ledger
// (agent_commission, now with kind). See
// db/migrations/0021_apa_persistence.sql (table) and
// 0023_apa_assessment_detail.sql (Wave 11: the volatile observation
// detail — eligible base, contributors, mobilised/management-fee/bonus
// kobo, gate flags — made durable so a restored assessment is complete),
// and 0032_agent_bundle.sql (Wave 14: the APA insurance-bundle
// attachment promoted from the Wave-13 ref-encoded stopgap to real
// columns, with the ref-codec kept as the read fallback for pre-0032
// rows). The in-memory engine in internal/agents writes through
// (agents.Repo) and rehydrates on boot (Engine.Restore, DB-wins).
//
// Rates persist as integer per-mille of the unit (retention 70% = 700,
// multiplier 1.25x = 1250), matching the migration's column contract;
// the engine's per-ten-thousand (bps) values convert with the same
// fail-closed rounding as the KPI engine: the retention/contribution
// rate floors, the withdrawal rate ceilings. Money is integer kobo
// (DA-03). A nil receiver (or nil DB) is a safe no-op, matching the
// platform's nil-safe repo convention.

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/agents"
	"github.com/munisp/pfaengine/internal/money"
)

// AgentRepo persists APA KPI state in Postgres, tenant-scoped via
// WithTenant. It implements agents.Repo.
type AgentRepo struct{ db *DB }

// NewAgentRepo returns the Postgres-backed agents.Repo.
func NewAgentRepo(db *DB) *AgentRepo { return &AgentRepo{db: db} }

// Compile-time check: AgentRepo satisfies the engine's Repo contract.
var _ agents.Repo = (*AgentRepo)(nil)

// nilDB reports whether the repo runs in-memory (nil receiver / nil DB).
func (r *AgentRepo) nilDB() bool { return r == nil || r.db == nil }

// ---- activity log ---------------------------------------------------------

// bundleRefSep is the separator of the legacy ref-encoded bundle
// metadata (Wave 13 Track G, C5). U+001F (unit separator) never appears
// in caller-supplied idempotency refs, so the encoding is collision-free.
//
// Wave 14 Track C (migration 0032_agent_bundle.sql) promoted the bundle
// attachment to real columns (bundle_code, bundle_premium_kobo). New
// writes store the plain caller ref plus the columns and NEVER encode;
// the codec below remains only as the READ FALLBACK for rows written
// before 0032 that were not (or could not be) backfilled.
const bundleRefSep = "\x1f"

// decodeActivityRef reverses the Wave-13 ref encoding:
//
//	{callerRef}\x1fbundle:{code}:{premium_kobo}           (caller ref set)
//	\x1fbundle:{code}:{premium_kobo}\x1f{activity id}     (no caller ref)
//
// returning the plain caller ref and the bundle metadata. A stored ref
// without the separator (every Wave-14 row) is returned unchanged with
// no bundle metadata. The trailing activity-id suffix of the ref-less
// encoding is discarded on decode.
func decodeActivityRef(stored string) (ref, code string, premium money.Kobo) {
	i := strings.Index(stored, bundleRefSep)
	if i < 0 {
		return stored, "", 0
	}
	rest := stored[i+1:]
	if j := strings.Index(rest, bundleRefSep); j >= 0 {
		rest = rest[:j]
	}
	code, premium = parseBundleMeta(rest)
	return stored[:i], code, premium
}

// parseBundleMeta parses the "bundle:{code}:{premium_kobo}" metadata
// segment. Anything else is not bundle metadata.
func parseBundleMeta(s string) (string, money.Kobo) {
	if !strings.HasPrefix(s, "bundle:") {
		return "", 0
	}
	parts := strings.SplitN(strings.TrimPrefix(s, "bundle:"), ":", 2)
	if len(parts) != 2 || parts[0] == "" {
		return "", 0
	}
	n, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil {
		return "", 0
	}
	return parts[0], money.Kobo(n)
}

// SaveActivity appends one KPI activity row (agents.Repo). Idempotent by
// (tenant, agent, ref) when Ref is set — a repeat write is a no-op — and
// by (tenant, id) always. member_id is NULL when the row carries no
// member link yet. Since Wave 14 (0032_agent_bundle.sql) the bundle
// attachment persists in the bundle_code/bundle_premium_kobo columns and
// ref stores the plain caller ref — the Wave-13 ref encoding is gone.
//
// Ref-less rows store ref = ”: agent_activity_ref_uniq is a PARTIAL
// unique index (WHERE ref <> ”), so ” rows are exempt from it and two
// ref-less bundle activities never collapse each other — the Wave-13
// synthetic activity-id ref suffix is no longer needed.
func (r *AgentRepo) SaveActivity(ctx context.Context, a agents.Activity) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, a.TenantID, func(tx *sql.Tx) error {
		if a.Ref != "" {
			var exists bool
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS(SELECT 1 FROM agent_activity
					WHERE tenant_id = $1 AND agent_id = $2 AND ref = $3)`,
				a.TenantID, a.AgentID, a.Ref).Scan(&exists); err != nil {
				return err
			}
			if exists {
				return nil
			}
		}
		_, err := tx.ExecContext(ctx, `
			INSERT INTO agent_activity
				(id, tenant_id, agent_id, member_id, activity_kind, amount_kobo, occurred_at, ref,
				 bundle_code, bundle_premium_kobo)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
			ON CONFLICT (tenant_id, id) DO NOTHING`,
			a.ID, a.TenantID, a.AgentID, nullString(a.RSAID), string(a.Kind),
			int64(a.Amount), a.At, a.Ref, a.BundleCode, int64(a.BundlePremiumKobo))
		return err
	})
}

// LoadActivities lists a tenant's activity rows in log order (agents.Repo).
// agentID and period (calendar quarter "YYYY-Qn" — filtered on
// occurred_at inside the quarter window) are optional; "" means all.
func (r *AgentRepo) LoadActivities(ctx context.Context, tenantID, agentID, period string) ([]agents.Activity, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []agents.Activity
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		q := `SELECT id, tenant_id, agent_id, COALESCE(member_id,''), activity_kind, amount_kobo, occurred_at, ref,
				bundle_code, bundle_premium_kobo
			FROM agent_activity WHERE tenant_id = $1`
		args := []any{tenantID}
		if agentID != "" {
			args = append(args, agentID)
			q += fmt.Sprintf(` AND agent_id = $%d`, len(args))
		}
		if period != "" {
			start, end, err := agentQuarterWindow(period)
			if err != nil {
				return err
			}
			args = append(args, start, end)
			q += fmt.Sprintf(` AND occurred_at >= $%d AND occurred_at < $%d`, len(args)-1, len(args))
		}
		q += ` ORDER BY occurred_at, id`
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a agents.Activity
			var kind string
			if err := rows.Scan(&a.ID, &a.TenantID, &a.AgentID, &a.RSAID,
				&kind, (*int64)(&a.Amount), &a.At, &a.Ref,
				&a.BundleCode, (*int64)(&a.BundlePremiumKobo)); err != nil {
				return err
			}
			a.Kind = agents.ActivityKind(kind)
			if a.BundleCode == "" {
				// Legacy fallback: rows written before migration 0032
				// (and any malformed row the backfill deliberately
				// skipped) still carry the bundle ref-encoded; decode it.
				a.Ref, a.BundleCode, a.BundlePremiumKobo = decodeActivityRef(a.Ref)
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// ---- KPI assessments --------------------------------------------------------

// SaveAssessment upserts one KPI assessment (agents.Repo). The
// (tenant, agent, period) unique key makes a repeat write a no-op — a
// period's assessment (and with it the bonus) never persists twice.
// Rates convert bps -> per-mille with the engine's fail-closed rounding
// (retention floors, withdrawal ceilings; the multipliers are exact).
func (r *AgentRepo) SaveAssessment(ctx context.Context, a agents.KPIAssessment) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, a.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO agent_kpi_assessment
				(id, tenant_id, agent_id, period, band, enrolments,
				 retention_mille, withdrawal_rate_mille, commission_multiplier_mille,
				 apa_bonus_pct, assessed_at,
				 eligible_base, contributors, mobilised_kobo,
				 management_fees_kobo, bonus_kobo, bonus_gated, hard_gated)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18)
			ON CONFLICT (tenant_id, agent_id, period) DO NOTHING`,
			a.ID, a.TenantID, a.AgentID, a.Period, a.Band, a.Observation.Enrolments,
			a.Observation.ContributionRateBps/10, (a.Observation.WithdrawalRateBps+9)/10,
			a.MultiplierBps/10, a.BonusPct, a.AssessedAt,
			a.Observation.EligibleBase, a.Observation.Contributors,
			int64(a.Observation.MobilisedKobo),
			int64(a.ManagementFeesKobo), int64(a.BonusKobo), a.BonusGated, a.HardGated)
		return err
	})
}

// LoadAssessments lists a tenant's KPI assessments, oldest first
// (agents.Repo); agentID and period are optional filters. The stored
// columns carry the assessed result (band, rates, multiplier, bonus pct)
// and — since 0023_apa_assessment_detail.sql — the full observation
// detail (eligible base, contributors, mobilised kobo, management-fee
// kobo, bonus kobo, gate flags), so a restored assessment is complete.
// The bonus money itself stays in the WORM commission ledger
// (ListCommissions) — bonus_kobo here is observation detail, not a
// payment record.
//
// Gate-flag fallback: rows written before migration 0023 carry NULL
// bonus_gated/hard_gated; for those the flags re-derive from the stored
// withdrawal rate (the pre-0023 behaviour). Post-0023 rows use the
// stored flags.
func (r *AgentRepo) LoadAssessments(ctx context.Context, tenantID, agentID, period string) ([]agents.KPIAssessment, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []agents.KPIAssessment
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		q := `SELECT id, tenant_id, agent_id, period, band, enrolments,
				retention_mille, withdrawal_rate_mille, commission_multiplier_mille,
				apa_bonus_pct, assessed_at,
				eligible_base, contributors, mobilised_kobo,
				management_fees_kobo, bonus_kobo, bonus_gated, hard_gated
			FROM agent_kpi_assessment WHERE tenant_id = $1`
		args := []any{tenantID}
		if agentID != "" {
			args = append(args, agentID)
			q += fmt.Sprintf(` AND agent_id = $%d`, len(args))
		}
		if period != "" {
			args = append(args, period)
			q += fmt.Sprintf(` AND period = $%d`, len(args))
		}
		q += ` ORDER BY assessed_at, id`
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var a agents.KPIAssessment
			var retention, withdrawal, multiplier int
			var bonusGated, hardGated sql.NullBool
			if err := rows.Scan(&a.ID, &a.TenantID, &a.AgentID, &a.Period, &a.Band,
				&a.Observation.Enrolments, &retention, &withdrawal, &multiplier,
				&a.BonusPct, &a.AssessedAt,
				&a.Observation.EligibleBase, &a.Observation.Contributors,
				(*int64)(&a.Observation.MobilisedKobo),
				(*int64)(&a.ManagementFeesKobo), (*int64)(&a.BonusKobo),
				&bonusGated, &hardGated); err != nil {
				rows.Close()
				return err
			}
			a.Observation.ContributionRateBps = int64(retention) * 10
			a.Observation.WithdrawalRateBps = int64(withdrawal) * 10
			a.MultiplierBps = int64(multiplier) * 10
			if bonusGated.Valid {
				a.BonusGated = bonusGated.Bool
			} else {
				// Pre-0023 fallback: re-derive from the stored rate.
				a.BonusGated = a.Observation.WithdrawalRateBps > agents.BonusGateWithdrawalRateBps
			}
			if hardGated.Valid {
				a.HardGated = hardGated.Bool
			} else {
				a.HardGated = a.Observation.WithdrawalRateBps > agents.HardGateWithdrawalRateBps
			}
			out = append(out, a)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		// Close before the derived-mix queries: lib/pq cannot run a new
		// statement on this tx while the result set is still open.
		rows.Close()
		// Wave 13 (C5) / Wave 14 (0032): the bundle mix is derived
		// state — recomputed from the activity log's bundle columns
		// (with the ref-codec fallback for pre-0032 rows) so a restored
		// assessment is complete.
		for i := range out {
			mix, err := agentBundleMix(ctx, tx, tenantID, out[i].AgentID, out[i].Period)
			if err != nil {
				return err
			}
			out[i].BundleMix = mix
		}
		return nil
	})
	return out, err
}

// agentBundleMix recomputes one (agent, period) bundle mix from the
// bundle columns in agent_activity (Wave 14, 0032_agent_bundle.sql),
// falling back to the ref-encoded metadata for rows written before 0032
// (Wave 13 Track G, C5) — the assessment row has no bundle column, so
// the mix is derived on read exactly as the engine derives it on assess.
// Non-quarter periods carry no window and yield nil.
func agentBundleMix(ctx context.Context, tx *sql.Tx, tenantID, agentID, period string) (map[string]agents.BundleStat, error) {
	start, end, err := agentQuarterWindow(period)
	if err != nil {
		return nil, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT ref, bundle_code, bundle_premium_kobo FROM agent_activity
		WHERE tenant_id = $1 AND agent_id = $2 AND occurred_at >= $3 AND occurred_at < $4
		  AND (bundle_code <> '' OR position(($5 || 'bundle:') IN ref) > 0)`,
		tenantID, agentID, start, end, bundleRefSep)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var mix map[string]agents.BundleStat
	for rows.Next() {
		var storedRef, code string
		var premium money.Kobo
		if err := rows.Scan(&storedRef, &code, (*int64)(&premium)); err != nil {
			return nil, err
		}
		if code == "" {
			// Legacy pre-0032 row: decode the ref-encoded metadata.
			_, code, premium = decodeActivityRef(storedRef)
		}
		if code == "" {
			continue
		}
		if mix == nil {
			mix = map[string]agents.BundleStat{}
		}
		st := mix[code]
		st.Count++
		st.PremiumKobo += premium
		mix[code] = st
	}
	return mix, rows.Err()
}

// ---- WORM commission ledger -------------------------------------------------

// SaveCommission appends one WORM commission row, kind included
// (agents.Repo; "" = legacy flat origination). Idempotent by
// (tenant, id); the table's WORM trigger still rejects updates/deletes.
func (r *AgentRepo) SaveCommission(ctx context.Context, c agents.Commission) error {
	if r.nilDB() {
		return nil
	}
	return r.db.WithTenant(ctx, c.TenantID, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			INSERT INTO agent_commission
				(id, tenant_id, agent_id, kind, contribution_kobo, amount_kobo, period, at)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (tenant_id, id) DO NOTHING`,
			c.ID, c.TenantID, c.AgentID, string(c.Kind),
			int64(c.Contribution), int64(c.Amount), c.Period, c.At)
		return err
	})
}

// ListCommissions lists a tenant's WORM commission ledger, kind included
// (agents.Repo); agentID and period are optional filters. Legacy rows
// carry an empty kind — readers treat it as agents.KindFlat.
func (r *AgentRepo) ListCommissions(ctx context.Context, tenantID, agentID, period string) ([]agents.Commission, error) {
	if r.nilDB() {
		return nil, nil
	}
	var out []agents.Commission
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		q := `SELECT id, tenant_id, agent_id, kind, contribution_kobo, amount_kobo, period, at
			FROM agent_commission WHERE tenant_id = $1`
		args := []any{tenantID}
		if agentID != "" {
			args = append(args, agentID)
			q += fmt.Sprintf(` AND agent_id = $%d`, len(args))
		}
		if period != "" {
			args = append(args, period)
			q += fmt.Sprintf(` AND period = $%d`, len(args))
		}
		q += ` ORDER BY at, id`
		rows, err := tx.QueryContext(ctx, q, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c agents.Commission
			var kind string
			if err := rows.Scan(&c.ID, &c.TenantID, &c.AgentID, &kind,
				(*int64)(&c.Contribution), (*int64)(&c.Amount), &c.Period, &c.At); err != nil {
				return err
			}
			c.Kind = agents.CommissionKind(kind)
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}

// agentQuarterWindow parses the KPI measurement period "YYYY-Qn" into
// the half-open quarter window [start, end), mirroring the engine's
// quarterWindow (unexported there). Periods are engine-owned; an
// unparseable period is a caller error, not silently "all time".
func agentQuarterWindow(period string) (start, end time.Time, err error) {
	var y, q int
	if n, perr := fmt.Sscanf(period, "%d-Q%d", &y, &q); perr != nil || n != 2 ||
		y < 2000 || y > 9999 || q < 1 || q > 4 || len(period) != 7 {
		return time.Time{}, time.Time{}, fmt.Errorf("store: agent KPI period must be a calendar quarter (YYYY-Qn): %q", period)
	}
	start = time.Date(y, time.Month((q-1)*3+1), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 3, 0), nil
}
