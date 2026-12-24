// benefit-service: claims workflow, maker-checker, custodian instructions
// (§4 Phase 2, FR-401, SCM-06/07). Payouts move real money: payment
// instructions post a double-entry debit of the member RSA against a
// tenant PAYOUT-CLEARING account on the shared ledger (INT-05), and
// paid confirmations settle the clearing account to PAYOUT-SETTLED so it
// always nets to zero.
package main

import (
	"errors"
	"net/http"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/benefit"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

func main() {
	svc := benefit.NewService()
	aud := audit.NewStore()
	// Shared ledger engine. INJECTION POINT for the lead: replace
	// ledger.New() with the Postgres-backed repo/engine shared with
	// member-svc so payout debits hit the same member-rsa:{id} accounts
	// contributions credit. The benefit.Ledger interface already matches
	// the engine's existing public API (OpenAccount/Post/Balance).
	lg := ledger.New()
	svc.AttachLedger(lg)

	appx.Serve("benefit", appx.Env("PORT", "8092"), appx.TenantMiddleware(newMux(svc, aud)))
}

func newMux(svc *benefit.Service, aud *audit.Store) *http.ServeMux {
	mux := http.NewServeMux()
	appx.Health(mux, "benefit")

	mux.HandleFunc("POST /v1/claims", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			RSAID       string `json:"rsa_id"`
			Type        string `json:"type"`
			AmountKobo  int64  `json:"amount_kobo"`
			BalanceKobo int64  `json:"balance_kobo"`
			AgeYears    int    `json:"age_years"`
			TermMonths  int    `json:"term_months"`
			RuleVersion string `json:"rule_version"`
			Actor       string `json:"actor"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		c, err := svc.Submit(appx.TenantOf(r), in.RSAID, benefit.ClaimType(in.Type),
			money.Kobo(in.AmountKobo), money.Kobo(in.BalanceKobo), in.AgeYears, in.TermMonths, in.RuleVersion, in.Actor)
		if err != nil {
			appx.Err(w, 422, "CLAIM_REJECTED", err)
			return
		}
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: in.Actor, Action: "claim.submitted", EntityType: "claim", EntityID: c.ID, After: c})
		appx.JSON(w, 201, c)
	})

	mux.HandleFunc("POST /v1/claims/{id}/decision", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Approver string `json:"approver"`
			Approve  bool   `json:"approve"`
			Reason   string `json:"reason"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		c, err := svc.Decide(appx.Path(r, "id"), in.Approver, in.Approve, in.Reason)
		if err != nil {
			appx.Err(w, 422, "DECISION_FAILED", err)
			return
		}
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: in.Approver, Action: "claim.decided", EntityType: "claim", EntityID: c.ID, After: c})
		appx.JSON(w, 200, c)
	})

	mux.HandleFunc("POST /v1/claims/{id}/instruct-payment", func(w http.ResponseWriter, r *http.Request) {
		var in struct{ CustodianRef string }
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		id := appx.Path(r, "id")
		if err := svc.InstructPayment(id, in.CustodianRef); err != nil {
			switch {
			case errors.Is(err, benefit.ErrNotFound):
				appx.Err(w, 404, "NOT_FOUND", err)
			case errors.Is(err, benefit.ErrInsufficientBalance):
				appx.Err(w, 422, "INSUFFICIENT_BALANCE", err)
			case errors.Is(err, benefit.ErrBadState):
				appx.Err(w, 409, "BAD_STATE", err)
			default:
				appx.Err(w, 422, "INSTRUCT_FAILED", err)
			}
			return
		}
		c, _ := svc.Get(id)
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: "benefit-svc", Action: "claim.payment_instructed", EntityType: "claim", EntityID: id, After: c})
		appx.JSON(w, 200, map[string]string{"status": "PAYMENT_INSTRUCTED", "ledger_entry_id": c.LedgerEntryID})
	})

	mux.HandleFunc("POST /v1/claims/{id}/confirm-paid", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			PaymentRef string `json:"payment_ref"`
			Evidence   string `json:"evidence"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		id := appx.Path(r, "id")
		ref := in.PaymentRef
		if ref == "" {
			ref = in.Evidence
		}
		if err := svc.ConfirmPaid(id, ref); err != nil {
			switch {
			case errors.Is(err, benefit.ErrNotFound):
				appx.Err(w, 404, "NOT_FOUND", err)
			case errors.Is(err, benefit.ErrBadState):
				appx.Err(w, 409, "BAD_STATE", err)
			default:
				appx.Err(w, 422, "CONFIRM_FAILED", err)
			}
			return
		}
		c, _ := svc.Get(id)
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: "benefit-svc", Action: "claim.paid", EntityType: "claim", EntityID: id, After: c})
		appx.JSON(w, 200, c)
	})

	mux.HandleFunc("GET /v1/claims/{id}", func(w http.ResponseWriter, r *http.Request) {
		c, ok := svc.Get(appx.Path(r, "id"))
		if !ok {
			appx.Err(w, 404, "NOT_FOUND", errS("claim not found"))
			return
		}
		appx.JSON(w, 200, c)
	})

	return mux
}

type errS string

func (e errS) Error() string { return string(e) }
