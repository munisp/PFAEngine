package main

// oneview.go — G10: the consolidated one-view of a member's retirement
// wealth (GET /api/v1/members/{id}/retirement-view).
//
// Composition:
//
//	rsa     — the naira RSA balance from the ledger plus the fund the RSA
//	          is invested in (registry fund id; standard PenCom fund name).
//	fcy     — the Fund VII FCY (USD) sub-balance, or null when the member
//	          has no FCY account. NEVER converted to naira: there is no
//	          sanctioned planning rate and a notional conversion would
//	          misstate the member's position under the Sep-2025 FCY
//	          guidelines. It is therefore EXCLUDED from total_kobo and
//	          shown separately in its own currency (documented in
//	          total_note).
//	legacy  — AES/CPFA/ABS legacy-scheme entitlement lines from the
//	          legacy read model (internal/legacy ViewStore).
//	nsitf   — recognized pre-2004 NSITF credit total (BR-28).
//
// total_kobo is the sum of the NAIRA-denominated items only (RSA + legacy
// entitlements + NSITF credit).
//
// Auth: member self-service — staff, or the member reading their OWN
// record (Wave-6 OwnsRSA pattern; unknown linkage fails closed).

import (
	"errors"
	"net/http"

	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/legacy"
	"github.com/munisp/pfaengine/internal/money"
)

// legacyViews is the process-wide legacy-entitlement read model
// (internal/legacy ViewStore). Ingestion from the AES/CPFA migration
// tooling is a follow-up wave; the endpoint reads this store.
var legacyViews = legacy.NewViewStore()

// standardFundNames mirrors funds.SeedStandard's PenCom multi-fund names.
// internal/funds exposes no name lookup, so the one-view resolves the
// well-known standard funds here (unknown ids fall back to the fund id).
var standardFundNames = map[string]string{
	"FUND_I": "RSA Fund I (Aggressive)", "FUND_II": "RSA Fund II (Default ≤49)",
	"FUND_III": "RSA Fund III (Default 50+)", "FUND_IV": "RSA Fund IV (Retiree)",
	"FUND_V": "Fund V (Micro Pension)", "FUND_VI": "Fund VI (Non-Interest)",
}

func fundName(fundID string) string {
	if fundID == "" {
		return "Account not opened yet" // person has no RSA opened yet
	}
	if n, ok := standardFundNames[fundID]; ok {
		return n
	}
	return fundID
}

// oneViewLegacy is one legacy entitlement line in the API form.
type oneViewLegacy struct {
	Scheme          string     `json:"scheme"`
	EntitlementKobo money.Kobo `json:"entitlement_kobo"`
	Note            string     `json:"note"`
}

// oneViewFCY is the FCY sub-view (USD cents; never converted).
type oneViewFCY struct {
	BalanceCents int64  `json:"balance_cents"`
	Currency     string `json:"currency"`
}

// retirementView handles GET /api/v1/members/{id}/retirement-view (G10).
func (d *deps) retirementView(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := d.members.Person(id); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	if !memberSelfRead(w, r, id) {
		return
	}
	tenant := httpsrv.TenantOf(r)

	// Naira RSA: ledger balance + fund from the registry RSA.
	balance := d.ledger.Balance(rsaAccount(id))
	fundID := ""
	if rsa, ok := d.members.RSAByPerson(id); ok {
		fundID = rsa.FundID
	}
	rsaView := map[string]any{
		"balance_kobo": balance,
		"fund_id":      fundID,
		"fund_name":    fundName(fundID),
	}

	// FCY RSA (USD): reported in cents, excluded from the naira total.
	var fcyView *oneViewFCY
	if d.fcy != nil {
		if a, ok := d.fcy.Account(tenant, id); ok {
			fcyView = &oneViewFCY{
				BalanceCents: int64(a.Retirement + a.Contingent),
				Currency:     "USD",
			}
		}
	}

	// Legacy entitlements + NSITF credit (naira).
	lines := []oneViewLegacy{}
	total := balance
	for _, e := range legacyViews.Entitlements(id) {
		lines = append(lines, oneViewLegacy{
			Scheme: e.Scheme.String(), EntitlementKobo: e.Amount, Note: e.Note,
		})
		total += e.Amount
	}
	nsitf := legacyViews.NSITFTotal(id)
	total += nsitf

	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"rsa":               rsaView,
		"fcy":               fcyView,
		"legacy":            lines,
		"nsitf_credit_kobo": nsitf,
		"total_kobo":        total,
		"total_note": "Naira-denominated items only (RSA + legacy AES/CPFA/ABS entitlements + NSITF credit). " +
			"The Fund VII FCY (USD) balance is EXCLUDED from the total: foreign-currency value is held end-to-end " +
			"in USD and is never converted at a notional rate (PenCom Sep-2025 FCY guidelines).",
	})
}
