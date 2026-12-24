package main

// Wave 10 Track A: AUM-attribution hook for the APA KPI assessment
// (routes_agents.go agentsAssess). Per-member RSA balances are read off
// the ledger — the same journal-scan pattern as jobPPPCPSConversion
// (jobs.go): a member's AUM is the balance of their RSA ledger account
// (rsaAccount(personID)) — and attributed to the enrolling agent via the
// ENROLMENT links of the KPI activity log (agents.Engine.AttributeAUM).
// The management-fee base over the KPI period derives from that
// attributed AUM (agents.ManagementFeesForPeriod); the bonus accrual
// math itself stays in internal/fees.

import (
	"github.com/munisp/pfaengine/internal/agents"
	"github.com/munisp/pfaengine/internal/money"
)

// agentAUMFeeBps is the default annual management-fee rate applied to
// attributed AUM when the assess call does not carry fee_annual_bps:
// 100 bps (1.0% p.a.), the asset-based RSA management-fee rate used for
// the APA bonus base when no fund-specific rate is supplied. The bonus
// itself stays capped by fees.MaxAPABonusPct regardless of this rate.
const agentAUMFeeBps int64 = 100

// memberRSABalances scans the ledger for per-member RSA balances of the
// tenant, keyed by member (person) ID — the key the agent ENROLMENT
// activity records as member_id. Only positive balances attribute.
func (d *deps) memberRSABalances(tenant string) map[string]money.Kobo {
	out := map[string]money.Kobo{}
	for _, p := range d.members.ListPersons(tenant) {
		if bal := d.ledger.Balance(rsaAccount(p.ID)); bal > 0 {
			out[p.ID] = bal
		}
	}
	return out
}

// agentManagementFees derives the management-fee base for one agent and
// KPI period from the AUM attributed to the agent over the ledger's
// per-member RSA balances. annualBps <= 0 selects the default rate.
func (d *deps) agentManagementFees(tenant, agentID, period string, annualBps int64) (money.Kobo, error) {
	if annualBps <= 0 {
		annualBps = agentAUMFeeBps
	}
	aum := d.agents.AttributedAUM(tenant, agentID, d.memberRSABalances(tenant))
	return agents.ManagementFeesForPeriod(period, aum, annualBps)
}
