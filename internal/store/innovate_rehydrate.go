package store

// Boot-rehydration readers for the Tranche-17 innovation domains
// (NFR-10). The write paths live in innovate_repo.go; these list methods
// load the durable rows back into the in-memory engines on startup
// (cmd/member-svc boot). Domains whose list readers already exist
// (FraudCases, APIKeys, MortgageApps, EscalationRules,
// CurrentNomination) are not repeated here.

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/munisp/pfaengine/internal/agents"
	"github.com/munisp/pfaengine/internal/embedded"
	"github.com/munisp/pfaengine/internal/succession"
)

// Webhooks lists a tenant's webhook subscriptions (secrets included —
// Dispatch signs deliveries with them).
func (r *InnovateRepo) Webhooks(ctx context.Context, tenantID string) ([]embedded.Webhook, error) {
	var out []embedded.Webhook
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, tenant_id, url, events, secret, active, created_at
			FROM webhook_sub WHERE tenant_id = $1 ORDER BY created_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var w embedded.Webhook
			var evs string
			if err := rows.Scan(&w.ID, &w.TenantID, &w.URL, &evs, &w.Secret, &w.Active, &w.CreatedAt); err != nil {
				return err
			}
			if evs != "" {
				w.Events = strings.Split(evs, ",")
			}
			out = append(out, w)
		}
		return rows.Err()
	})
	return out, err
}

// Agents lists a tenant's accredited agents.
func (r *InnovateRepo) Agents(ctx context.Context, tenantID string) ([]agents.Agent, error) {
	var out []agents.Agent
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, tenant_id, name, phone, state_code, commission_bps, suspended, accredited_at
			FROM agent WHERE tenant_id = $1 ORDER BY accredited_at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var a agents.Agent
			if err := rows.Scan(&a.ID, &a.TenantID, &a.Name, &a.Phone, &a.StateCode,
				&a.CommissionBps, &a.Suspended, &a.AccreditedAt); err != nil {
				return err
			}
			out = append(out, a)
		}
		return rows.Err()
	})
	return out, err
}

// AgentEnrolments lists a tenant's agent-originated enrolments.
func (r *InnovateRepo) AgentEnrolments(ctx context.Context, tenantID string) ([]agents.Enrolment, error) {
	var out []agents.Enrolment
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, tenant_id, agent_id, rsa_id, name, phone, trade, at
			FROM agent_enrolment WHERE tenant_id = $1 ORDER BY at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var en agents.Enrolment
			if err := rows.Scan(&en.ID, &en.TenantID, &en.AgentID, &en.RSAID,
				&en.Name, &en.Phone, &en.Trade, &en.At); err != nil {
				return err
			}
			out = append(out, en)
		}
		return rows.Err()
	})
	return out, err
}

// AgentCommissions lists a tenant's WORM commission ledger (read-only —
// the trigger rejects mutations).
func (r *InnovateRepo) AgentCommissions(ctx context.Context, tenantID string) ([]agents.Commission, error) {
	var out []agents.Commission
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, tenant_id, agent_id, contribution_kobo, amount_kobo, period, at
			FROM agent_commission WHERE tenant_id = $1 ORDER BY at, id`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var c agents.Commission
			if err := rows.Scan(&c.ID, &c.TenantID, &c.AgentID,
				(*int64)(&c.Contribution), (*int64)(&c.Amount), &c.Period, &c.At); err != nil {
				return err
			}
			out = append(out, c)
		}
		return rows.Err()
	})
	return out, err
}

// Nominations lists a tenant's full nomination history ordered by
// (member, version) so the vault rebuilds its WORM chains in order.
func (r *InnovateRepo) Nominations(ctx context.Context, tenantID string) ([]succession.Nomination, error) {
	var out []succession.Nomination
	err := r.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT id, tenant_id, member_id, version, beneficiaries_json, confirmed_at, next_reconfirm_due, superseded
			FROM nomination WHERE tenant_id = $1 ORDER BY member_id, version`, tenantID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var n succession.Nomination
			var bens string
			if err := rows.Scan(&n.ID, &n.TenantID, &n.MemberID, &n.Version, &bens,
				&n.ConfirmedAt, &n.NextReconfirmDue, &n.Superseded); err != nil {
				return err
			}
			if err := json.Unmarshal([]byte(bens), &n.Beneficiaries); err != nil {
				return err
			}
			out = append(out, n)
		}
		return rows.Err()
	})
	return out, err
}
