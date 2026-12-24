package agents

// aum.go — Wave 10: AUM attribution for the APA performance bonus. Each
// member's RSA balance is attributed to the agent that enrolled them, so
// the annuitized KPI bonus (fees.APABonusAccrual) is computed on the
// management-based fees earned on the AUM the agent actually mobilised.
//
// Attribution source: the ENROLMENT rows of the KPI activity log
// (durable in agent_activity via persist.go). A member with no enrolment
// link attributes to NO agent (fall back to none — payroll-originated and
// self-service balances are never credited to an agent).
//
// The bonus accrual math itself stays in internal/fees; this file only
// attributes balances and derives the management-fee base over a KPI
// measurement period.

import (
	"errors"
	"time"

	"github.com/munisp/pfaengine/internal/fees"
	"github.com/munisp/pfaengine/internal/money"
)

// ActivityEnrolment records the agent→member enrolment (attribution)
// link in the KPI activity log: memberID was mobilised by this agent.
// It is the AUM-attribution source and doubles as a mobilisation record
// for RecordActivity's book-integrity rule.
const ActivityEnrolment ActivityKind = "ENROLMENT"

// AttributeAUM attributes each member's RSA balance to the agent whose
// ENROLMENT activity linked them. rsaBalances is keyed by member (person)
// ID — the same key RecordActivity stores as the activity's RSAID.
// Balances of unattributed members are dropped (fall back to none); the
// result maps agent ID -> attributed AUM in kobo.
func (e *Engine) AttributeAUM(tenantID string, rsaBalances map[string]money.Kobo) map[string]money.Kobo {
	e.mu.Lock()
	memberAgent := map[string]string{}
	for _, a := range e.activities {
		if a.TenantID == tenantID && a.Kind == ActivityEnrolment && a.RSAID != "" {
			memberAgent[a.RSAID] = a.AgentID
		}
	}
	e.mu.Unlock()
	out := map[string]money.Kobo{}
	for memberID, bal := range rsaBalances {
		if bal <= 0 {
			continue
		}
		if agentID, ok := memberAgent[memberID]; ok {
			out[agentID] += bal
		}
	}
	return out
}

// AttributedAUM returns one agent's attributed AUM (0 when the agent
// enrolled none of the balanced members).
func (e *Engine) AttributedAUM(tenantID, agentID string, rsaBalances map[string]money.Kobo) money.Kobo {
	return e.AttributeAUM(tenantID, rsaBalances)[agentID]
}

// ManagementFeesForPeriod derives the management-based fees earned on an
// agent's attributed AUM over one KPI measurement period: one day of the
// asset-based accrual (fees.APAManagementFeesDaily at the fund's annual
// bps rate) per day of the quarter window. This is the managementFees
// input AssessKPI passes to fees.APABonusAccrual; the bonus accrual math
// itself stays in fees.
func ManagementFeesForPeriod(period string, attributedAUM money.Kobo, annualBps int64) (money.Kobo, error) {
	start, end, err := quarterWindow(period)
	if err != nil {
		return 0, err
	}
	days := int64(end.Sub(start).Hours() / 24)
	return fees.APAManagementFeesDaily(attributedAUM, annualBps) * money.Kobo(days), nil
}

// AssessAUM runs the AUM-attributed KPI assessment for every accredited
// agent of the tenant for the period: each agent's management-fee base is
// derived from the AUM attributed to them (ENROLMENT activities over
// rsaBalances) at annualBps, then AssessKPI runs as usual. Agents already
// assessed for the period keep their stored assessment (returned in the
// result — one assessment per (agent, period), a period's bonus is never
// paid twice).
func (e *Engine) AssessAUM(tenantID, period string, rsaBalances map[string]money.Kobo, annualBps int64, at time.Time) ([]KPIAssessment, error) {
	if _, _, err := quarterWindow(period); err != nil {
		return nil, err
	}
	aum := e.AttributeAUM(tenantID, rsaBalances)
	var out []KPIAssessment
	for _, ag := range e.Agents(tenantID) {
		feesK, err := ManagementFeesForPeriod(period, aum[ag.ID], annualBps)
		if err != nil {
			return nil, err
		}
		a, err := e.Assess(tenantID, ag.ID, period, feesK, at)
		if err != nil {
			if errors.Is(err, ErrKPIAssessed) {
				out = append(out, a)
				continue
			}
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}
