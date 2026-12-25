package penalty

// settle.go — Wave 13 Track G: settlement of accrued PRA 2014 s.11
// late-remittance penalty charges.
//
// The accrual side (cmd/member-svc's penalty report /
// jobPenaltiesAccrue) posts one WORM ledger entry per started overdue
// month with reference
//
//	penalty:{tenant}|{employer}|{period}|m{n}
//
// debiting the employer's penalty-receivable account and crediting
// penalty income. Before this wave those charges could never be marked
// PAID. Settlement is the mirror entry, one per charge, recorded when
// staff capture the employer's payment:
//
//	reference  penalty-settle:{tenant}|{employer}|{period}|m{n}
//	Dr custody-cash (the platform cash account)
//	Cr employer-penalty-ar:{tenant}:{employer} (the receivable)
//
// The settle reference is deterministic per charge, so a double-settle is
// detectable (and the ledger entry idempotent) by reference. Outstanding
// arrears are the debits net of these credits — the PCC evidence pack
// (cmd/employer-portal's ledgerArrearsSource) nets them the same way, so
// a settled penalty stops blocking certificate issuance.
//
// This file owns ONLY the reference/account vocabulary and the balanced
// entry constructor; the posting flow lives in cmd/employer-portal
// (penalties are employer-facing; the portal writes through
// store.LedgerRepo so the WORM triggers and seq invariants hold).

import (
	"fmt"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

// Reference/account vocabulary — these mirror cmd/member-svc's
// penaltyReceivableID / penaltyIncomeID / custody-cash conventions; they
// MUST stay byte-identical so the accrual and settlement sides (and the
// arrears netting) read the same accounts.
const (
	// ChargeRefPrefix prefixes every accrued penalty charge reference.
	ChargeRefPrefix = "penalty:"
	// SettleRefPrefix prefixes every penalty settlement reference.
	SettleRefPrefix = "penalty-settle:"
	// CashAccountID is the platform cash/clearing account debited when an
	// employer pays a penalty (mirrors cmd/member-svc's custody cash).
	CashAccountID = "custody-cash"
)

// ChargeRef is the ledger reference of the penalty charge for one started
// overdue month (penalty:{tenant}|{employer}|{period}|m{month}) — the
// format cmd/member-svc's ensurePenaltyCharges posts.
func ChargeRef(tenant, employer, period string, month int) string {
	return fmt.Sprintf("%s%s|%s|%s|m%d", ChargeRefPrefix, tenant, employer, period, month)
}

// SettleRef is the ledger reference of the settlement of one charge —
// deterministic per (tenant, employer, period, month), which makes a
// double-settle detectable by reference alone.
func SettleRef(tenant, employer, period string, month int) string {
	return fmt.Sprintf("%s%s|%s|%s|m%d", SettleRefPrefix, tenant, employer, period, month)
}

// SettleRefForCharge maps a charge reference onto its settlement
// reference (the netting join key). ok=false for refs outside the
// penalty: family.
func SettleRefForCharge(chargeRef string) (settleRef string, ok bool) {
	if !strings.HasPrefix(chargeRef, ChargeRefPrefix) {
		return "", false
	}
	return SettleRefPrefix + strings.TrimPrefix(chargeRef, ChargeRefPrefix), true
}

// ChargeRefForSettle maps a settlement reference back onto its charge
// reference. ok=false for refs outside the penalty-settle: family.
func ChargeRefForSettle(settleRef string) (chargeRef string, ok bool) {
	if !strings.HasPrefix(settleRef, SettleRefPrefix) {
		return "", false
	}
	return ChargeRefPrefix + strings.TrimPrefix(settleRef, SettleRefPrefix), true
}

// ReceivableAccountID is the employer's penalty-receivable (asset)
// account — mirrors cmd/member-svc's penaltyReceivableID.
func ReceivableAccountID(tenant, employer string) string {
	return "employer-penalty-ar:" + tenant + ":" + employer
}

// IncomeAccountID is the per-tenant penalty income account — mirrors
// cmd/member-svc's penaltyIncomeID.
func IncomeAccountID(tenant string) string {
	return "penalty-income:" + tenant
}

// SettleEntryID is the deterministic ledger-entry ID of one settlement —
// unique per (tenant, employer, period, month), so store.LedgerRepo's
// idempotent-by-(tenant, id) write makes a repost a no-op and an ID
// collision with different content surfaces loudly.
func SettleEntryID(tenant, employer, period string, month int) string {
	return fmt.Sprintf("penstl-%s-%s-%s-m%d", tenant, employer, period, month)
}

// SettlementEntry builds the balanced WORM ledger entry settling one
// penalty charge: Dr custody-cash / Cr the employer's penalty-receivable.
// bankRef is the staff-recorded bank/payment reference carried in the
// memo (the audit trail to the external payment).
func SettlementEntry(tenant, employer, period string, month int, amount money.Kobo, bankRef string, at time.Time) ledger.Entry {
	return ledger.Entry{
		ID:       SettleEntryID(tenant, employer, period, month),
		TenantID: tenant,
		Memo: fmt.Sprintf("PRA s.11 penalty settlement %s %s month %d (bank ref %s)",
			employer, period, month, bankRef),
		Reference: SettleRef(tenant, employer, period, month),
		PostedAt:  at,
		Postings: []ledger.Posting{
			{AccountID: CashAccountID, Debit: amount},
			{AccountID: ReceivableAccountID(tenant, employer), Credit: amount},
		},
	}
}
