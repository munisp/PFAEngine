package reporting

// fcy_usd.go — Wave 8 additive rendition: the PenCom FCY Guidelines
// (Sep 2025) daily and monthly USD reports for Fund VII foreign-currency
// accounts. The generator is pure and deterministic: the caller
// (cmd/member-svc fcy-usd-report job) feeds engine balances, ledger
// journal events and tax remittance records for the window; the report is
// a stable JSON document plus a single-row CSV for transmission.

import (
	"fmt"
	"strings"
	"time"
)

// FCY-USD report codes (daily + monthly PenCom rendition).
const (
	FCYUSDDailyCode   = "FCY-USD-DAILY"
	FCYUSDMonthlyCode = "FCY-USD-MONTHLY"
)

// FCYUSDEventKind classifies one Fund VII money event inside the window.
type FCYUSDEventKind string

const (
	FCYUSDContribution         FCYUSDEventKind = "CONTRIBUTION"
	FCYUSDWithdrawal           FCYUSDEventKind = "WITHDRAWAL"
	FCYUSDRetirementWithdrawal FCYUSDEventKind = "RETIREMENT_WITHDRAWAL"
	FCYUSDReturnInitiated      FCYUSDEventKind = "RETURN_INITIATED"
	FCYUSDReturnCompleted      FCYUSDEventKind = "RETURN_COMPLETED"
)

// FCYUSDEvent is one classified money movement in the report window
// (integer USD cents).
type FCYUSDEvent struct {
	Kind           FCYUSDEventKind `json:"kind"`
	AmountCents    int64           `json:"amount_cents"`
	NFIUReportable bool            `json:"nfiu_reportable,omitempty"`
	TaxCents       int64           `json:"tax_cents,omitempty"` // early-withdrawal tax assessed on this event (0 = none)
}

// FCYUSDBalance is one member account's closing sub-balances.
type FCYUSDBalance struct {
	RetirementCents int64 `json:"retirement_cents"`
	ContingentCents int64 `json:"contingent_cents"`
}

// FCYUSDTaxRemittance is one early-withdrawal tax remittance record
// (21-day PFC remittance obligation).
type FCYUSDTaxRemittance struct {
	TaxCents int64     `json:"tax_cents"`
	DueAt    time.Time `json:"due_at"`
	Remitted bool      `json:"remitted"`
}

// FCYUSDReport is the deterministic PenCom daily/monthly USD rendition.
type FCYUSDReport struct {
	Code        string    `json:"code"` // FCY-USD-DAILY | FCY-USD-MONTHLY
	TenantID    string    `json:"tenant_id"`
	Period      string    `json:"period"` // YYYY-MM-DD (daily) | YYYY-MM (monthly)
	GeneratedAt time.Time `json:"generated_at"`

	Accounts        int   `json:"accounts"`
	RetirementCents int64 `json:"retirement_cents"`
	ContingentCents int64 `json:"contingent_cents"`
	TotalCents      int64 `json:"total_cents"`

	InflowCount  int   `json:"inflow_count"`
	InflowCents  int64 `json:"inflow_cents"`
	OutflowCount int   `json:"outflow_count"`
	OutflowCents int64 `json:"outflow_cents"`

	NFIULodgmentCount int   `json:"nfiu_lodgment_count"`
	NFIULodgmentCents int64 `json:"nfiu_lodgment_cents"`

	ReturnsInitiated int `json:"returns_initiated"`
	ReturnsCompleted int `json:"returns_completed"`

	EarlyWithdrawals      int   `json:"early_withdrawals"`
	TaxAssessedCents      int64 `json:"tax_assessed_cents"`
	TaxRemittanceDueCount int   `json:"tax_remittance_due_count"` // outstanding at report time
	TaxRemittanceDueCents int64 `json:"tax_remittance_due_cents"` // outstanding at report time
	TaxRemittedCount      int   `json:"tax_remitted_count"`
	TaxRemittedCents      int64 `json:"tax_remitted_cents"`
}

// BuildFCYUSDReport aggregates the window's balances, events and tax
// remittance records into the rendition. daily selects the report code
// (FCY-USD-DAILY vs FCY-USD-MONTHLY). Early withdrawals are derived from
// withdrawal events that attracted tax (the caller marks them via the
// tax records); the tax inputs are the account-level remittance records
// regardless of window (they are outstanding obligations as of now).
func BuildFCYUSDReport(tenantID, period string, daily bool, generatedAt time.Time,
	balances []FCYUSDBalance, events []FCYUSDEvent, taxes []FCYUSDTaxRemittance) FCYUSDReport {
	code := FCYUSDMonthlyCode
	if daily {
		code = FCYUSDDailyCode
	}
	r := FCYUSDReport{
		Code: code, TenantID: tenantID, Period: period, GeneratedAt: generatedAt,
		Accounts: len(balances),
	}
	for _, b := range balances {
		r.RetirementCents += b.RetirementCents
		r.ContingentCents += b.ContingentCents
	}
	r.TotalCents = r.RetirementCents + r.ContingentCents
	for _, ev := range events {
		switch ev.Kind {
		case FCYUSDContribution:
			r.InflowCount++
			r.InflowCents += ev.AmountCents
			if ev.NFIUReportable {
				r.NFIULodgmentCount++
				r.NFIULodgmentCents += ev.AmountCents
			}
		case FCYUSDWithdrawal, FCYUSDRetirementWithdrawal:
			r.OutflowCount++
			r.OutflowCents += ev.AmountCents
			if ev.TaxCents > 0 {
				r.EarlyWithdrawals++
				r.TaxAssessedCents += ev.TaxCents
			}
		case FCYUSDReturnInitiated:
			r.ReturnsInitiated++
		case FCYUSDReturnCompleted:
			r.ReturnsCompleted++
		}
	}
	for _, tr := range taxes {
		if tr.Remitted {
			r.TaxRemittedCount++
			r.TaxRemittedCents += tr.TaxCents
		} else {
			r.TaxRemittanceDueCount++
			r.TaxRemittanceDueCents += tr.TaxCents
		}
	}
	return r
}

// CSV renders the report as a deterministic two-line CSV (header + one
// data row) for regulatory transmission.
func (r FCYUSDReport) CSV() []byte {
	header := "code,tenant_id,period,generated_at,accounts,retirement_cents,contingent_cents,total_cents," +
		"inflow_count,inflow_cents,outflow_count,outflow_cents,nfiu_lodgment_count,nfiu_lodgment_cents," +
		"returns_initiated,returns_completed,early_withdrawals,tax_assessed_cents," +
		"tax_remittance_due_count,tax_remittance_due_cents,tax_remitted_count,tax_remitted_cents"
	row := fmt.Sprintf("%s,%s,%s,%s,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d,%d",
		r.Code, r.TenantID, r.Period, r.GeneratedAt.UTC().Format(time.RFC3339),
		r.Accounts, r.RetirementCents, r.ContingentCents, r.TotalCents,
		r.InflowCount, r.InflowCents, r.OutflowCount, r.OutflowCents,
		r.NFIULodgmentCount, r.NFIULodgmentCents,
		r.ReturnsInitiated, r.ReturnsCompleted, r.EarlyWithdrawals, r.TaxAssessedCents,
		r.TaxRemittanceDueCount, r.TaxRemittanceDueCents, r.TaxRemittedCount, r.TaxRemittedCents)
	return []byte(strings.Join([]string{header, row, ""}, "\n"))
}
