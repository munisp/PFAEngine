// money_path.go — Wave-2 money-path wiring for member-svc:
//
//   - contribution upload posts cash AND allocates fund units at the
//     member fund's latest published NAV (FR-304); postings are
//     idempotent on a deterministic ledger reference so a re-upload of
//     the same schedule line never double-posts cash or double-mints
//     units;
//   - missing NAV is fail-closed: cash stays posted but NO units are
//     minted at a guessed price; the member is flagged for ops review
//     (OPERATIONS-queue case + audit + response marker);
//   - recon exception receipts fund a real per-tenant suspense ledger
//     account (recon.SuspenseAccountID) that resolutions then move out
//     of (see recon.Resolve);
//   - employer defaults (recon.Engine.Defaults, FR-305) feed the PRA
//     2014 s.11 late-remittance penalty engine (2% per month or part
//     thereof, integer kobo via money.MulKobo) and the staff-only PenCom
//     14-day default report (BR-12 / s.69(d));
//   - statement payload completeness: opening balance, per-fund holdings
//     (units + NAV + value kobo) and ledger-derived transactions with a
//     running balance.
package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/casemgmt"
	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/funds"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/member"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/penalty"
	"github.com/munisp/pfaengine/internal/recon"
	"github.com/munisp/pfaengine/internal/statement"
)

// contributionRef is the deterministic idempotency reference for one
// uploaded schedule line. A re-upload of the same line (same tenant,
// employer, period, PIN and amount) resolves to the same reference and is
// skipped instead of double-posting cash or double-minting units.
func contributionRef(tenant, employer, period, pin string, total money.Kobo) string {
	return fmt.Sprintf("contrib:%s|%s|%s|%s|%d", tenant, employer, period, pin, int64(total))
}

// ledgerReferences returns the set of journal entry references carrying
// the given prefix (the ledger's journal is the idempotency store — it is
// the same source of truth the postings live in).
func ledgerReferences(l *ledger.Ledger, prefix string) map[string]bool {
	out := map[string]bool{}
	for _, e := range l.Entries() {
		if strings.HasPrefix(e.Reference, prefix) {
			out[e.Reference] = true
		}
	}
	return out
}

// ageYears derives whole years from a YYYY-MM-DD date of birth; an
// unparsable/empty DOB yields 0 (callers pick a conservative fund).
func ageYears(dob string, now time.Time) int {
	d, err := time.Parse("2006-01-02", strings.TrimSpace(dob))
	if err != nil {
		return 0
	}
	age := now.Year() - d.Year()
	if now.Month() < d.Month() || (now.Month() == d.Month() && now.Day() < d.Day()) {
		age--
	}
	if age < 0 {
		age = 0
	}
	return age
}

// memberFund picks the target fund for a contribution line: PPP/micro
// contributions go to Fund V; everyone else follows the PenCom multi-fund
// default by age (Fund II ≤49, Fund III 50+).
func memberFund(p *member.Person, line contribution.Line, now time.Time) string {
	if line.IsPPP {
		return funds.FundV
	}
	age := 0
	retired := false
	if p != nil {
		age = ageYears(p.DOB, now)
		retired = p.Category == member.CatPensioner
	}
	return funds.DefaultFund(age, retired, false, false)
}

// allocateContributionUnits mints fund units for one posted contribution
// line at the fund's latest published NAV (never a guessed price). It
// returns funds.ErrNoPrice when no NAV has ever been published for the
// member's fund — the caller flags ops instead of skipping silently.
func (d *deps) allocateContributionUnits(tenant string, p *member.Person, line contribution.Line, now time.Time) (money.Unit, string, error) {
	fundID := memberFund(p, line, now)
	navDate, _, ok := d.funds.LatestPrice(fundID, funds.Today())
	if !ok {
		return 0, fundID, fmt.Errorf("%w (fund %s)", funds.ErrNoPrice, fundID)
	}
	u, err := d.funds.Allocate(line.RSAPIN, fundID, navDate, line.Total())
	if err != nil {
		return 0, fundID, err
	}
	return u, fundID, nil
}

// flagMissingNAV raises an OPERATIONS-queue case and an audit record when
// a posted contribution cannot be unitized (no NAV published). Fail-closed:
// the member keeps the posted cash but receives no units until ops prices
// the fund and re-runs allocation.
func (d *deps) flagMissingNAV(tenant, employer, period string, line contribution.Line, fundID string, err error) {
	log.Printf("member-svc: NAV missing for %s — contribution %s/%s line %s posted %d kobo but NOT unitized: %v",
		fundID, employer, period, line.RSAPIN, int64(line.Total()), err)
	d.audit.Append(audit.Record{
		TenantID: tenant, Actor: "member-svc", Action: "contribution.nav_missing",
		EntityType: "schedule", EntityID: employer + "/" + period,
		After: map[string]any{
			"rsa_pin": line.RSAPIN, "fund_id": fundID,
			"amount_kobo": int64(line.Total()), "reason": err.Error(),
		},
	})
	if d.cases != nil {
		if _, _, cerr := d.cases.Open(casemgmt.OpenInput{
			TenantID: tenant,
			Type:     casemgmt.TypeReconBreak,
			Subject:  fmt.Sprintf("NAV missing for %s — contribution not unitized", fundID),
			Description: fmt.Sprintf("Schedule %s/%s line %s posted %d kobo cash but no NAV is published for %s; units were NOT minted. Publish the NAV and re-run allocation.",
				employer, period, line.RSAPIN, int64(line.Total()), fundID),
			MemberID:   line.RSAPIN,
			EmployerID: employer,
			LinkedKind: "contribution",
			LinkedID:   employer + "/" + period + "/" + line.RSAPIN,
			Source:     casemgmt.SourceRecon,
			Actor:      "member-svc",
			NoDedup:    true,
		}); cerr != nil {
			log.Printf("member-svc: nav-missing ops case failed: %v", cerr)
		}
	}
}

// fundSuspenseForExceptions moves the received cash behind freshly raised
// recon exceptions into the real per-tenant suspense ledger account:
// custody-cash debit / suspense credit, idempotent per exception ID. A
// posting failure aborts the upload before any member line posts.
func (d *deps) fundSuspenseForExceptions(tenant string, res recon.MatchResult) error {
	if len(res.ExceptionIDs) == 0 {
		return nil
	}
	suspenseID := recon.SuspenseAccountID(tenant)
	if err := d.moneyLedger().OpenAccount(ledger.Account{
		ID: suspenseID, TenantID: tenant,
		Name: "Recon Suspense " + tenant, Type: ledger.Suspense, Currency: "NGN",
	}); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		return err
	}
	refs := ledgerReferences(d.ledger, "recon-suspense:")
	for _, exID := range res.ExceptionIDs {
		ex, ok := d.recon.Exception(exID)
		if !ok || ex.Received <= 0 {
			continue
		}
		ref := "recon-suspense:" + ex.ID
		if refs[ref] {
			continue // already funded (idempotent re-upload)
		}
		if _, err := d.moneyLedger().Post(tenant, "recon suspense "+ex.ID, ref, []ledger.Posting{
			{AccountID: "custody-cash", Debit: ex.Received},
			{AccountID: suspenseID, Credit: ex.Received},
		}); err != nil {
			return fmt.Errorf("suspense funding %s: %w", ex.ID, err)
		}
		refs[ref] = true
	}
	return nil
}

// PenaltyReportRow is one line of the PenCom 14-day late-remittance
// default report (PRA 2014 s.11 penalty, s.69(d) reporting duty).
type PenaltyReportRow struct {
	EmployerID    string     `json:"employer_id"`
	Period        string     `json:"period"`
	DueDate       string     `json:"due_date"` // YYYY-MM-DD, 7-working-day remittance deadline
	DaysLate      int        `json:"days_late"`
	MonthsOverdue int        `json:"months_overdue"`
	AmountDue     money.Kobo `json:"amount_due_kobo"`
	Penalty       money.Kobo `json:"penalty_kobo"`
	Status        string     `json:"status"` // OPEN | LATE | REPORTABLE
}

// penaltyAccounts are the per-tenant ledger accounts for penalty charges:
// an employer receivable (asset) against penalty income.
func penaltyReceivableID(tenant, employer string) string {
	return "employer-penalty-ar:" + tenant + ":" + employer
}

func penaltyIncomeID(tenant string) string { return "penalty-income:" + tenant }

// ensurePenaltyCharges posts the employer penalty charge ledger entries
// idempotently, one entry per started overdue month (reference
// penalty:{tenant}|{employer}|{period}|m{n}), so monthly escalation never
// double-charges and a re-run only tops up newly accrued months.
func (d *deps) ensurePenaltyCharges(tenant, employer, period string, principal money.Kobo, months int, refs map[string]bool) error {
	if months <= 0 || principal <= 0 {
		return nil
	}
	arID := penaltyReceivableID(tenant, employer)
	if err := d.moneyLedger().OpenAccount(ledger.Account{
		ID: arID, TenantID: tenant,
		Name: "Penalty receivable " + employer, Type: ledger.Asset, Currency: "NGN",
	}); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		return err
	}
	incID := penaltyIncomeID(tenant)
	if err := d.moneyLedger().OpenAccount(ledger.Account{
		ID: incID, TenantID: tenant,
		Name: "Late-remittance penalty income", Type: ledger.Income, Currency: "NGN",
	}); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		return err
	}
	monthly := money.MulKobo(principal, penalty.DefaultPenaltyBpsPerMonth, 10000)
	for m := 1; m <= months; m++ {
		ref := fmt.Sprintf("penalty:%s|%s|%s|m%d", tenant, employer, period, m)
		if refs[ref] {
			continue
		}
		if _, err := d.moneyLedger().Post(tenant,
			fmt.Sprintf("PRA s.11 late-remittance penalty %s %s month %d", employer, period, m), ref,
			[]ledger.Posting{
				{AccountID: arID, Debit: monthly},
				{AccountID: incID, Credit: monthly},
			}); err != nil {
			return fmt.Errorf("penalty charge %s: %w", ref, err)
		}
		refs[ref] = true
	}
	return nil
}

// pencomPenaltyReport handles GET /api/v1/pencom/penalties/report?period=
// YYYY-MM — the PenCom 14-day employer-default report (staff only). It
// recomputes live from the recon upload history (recon.Engine.Defaults →
// penalty.Arrears) and idempotently posts the accrued penalty charges to
// the employer receivable / penalty income ledger accounts.
func (d *deps) pencomPenaltyReport(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	now := time.Now().UTC()
	period := strings.TrimSpace(r.URL.Query().Get("period"))
	if period == "" {
		period = now.Format("2006-01")
	}
	salaryPaid, err := monthEnd(period)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_PERIOD",
			errors.New("period must be YYYY-MM"))
		return
	}
	refs := ledgerReferences(d.ledger, "penalty:")
	rows := []PenaltyReportRow{}
	var totalDue, totalPenalty money.Kobo
	for _, alert := range d.recon.Defaults(tenant, period) {
		principal := alert.Scheduled - alert.Remitted
		arr := penalty.Arrears{
			EmployerID: alert.EmployerID, Principal: principal,
			SalaryPaid: salaryPaid, AsOf: now,
		}
		deadline := arr.Deadline()
		daysLate := 0
		if now.After(deadline) {
			daysLate = int(now.Sub(deadline).Hours() / 24)
		}
		months := arr.MonthsOverdue()
		pen := arr.Penalty(penalty.DefaultPenaltyBpsPerMonth)
		status := "OPEN"
		switch {
		case penalty.PenComReportable(arr):
			status = "REPORTABLE" // due >14 days past deadline (PRA s.69(d))
		case daysLate > 0:
			status = "LATE"
		}
		if err := d.ensurePenaltyCharges(tenant, alert.EmployerID, period, principal, months, refs); err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "PENALTY_POST_FAILED", err)
			return
		}
		rows = append(rows, PenaltyReportRow{
			EmployerID: alert.EmployerID, Period: alert.Period,
			DueDate: deadline.Format("2006-01-02"), DaysLate: daysLate,
			MonthsOverdue: months, AmountDue: principal, Penalty: pen, Status: status,
		})
		totalDue += principal
		totalPenalty += pen
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"period":             period,
		"generated_at":       now,
		"rows":               rows,
		"total_due_kobo":     totalDue,
		"total_penalty_kobo": totalPenalty,
	})
}

// monthEnd returns the last day of a YYYY-MM period — the proxy salary
// payment date from which the 7-working-day remittance deadline runs.
func monthEnd(period string) (time.Time, error) {
	first, err := time.Parse("2006-01", period)
	if err != nil {
		return time.Time{}, err
	}
	return first.AddDate(0, 1, -1), nil
}

// enrichedHoldings returns the member's unit holdings valued at each
// fund's latest published NAV (units, NAV date/price, value kobo).
func (d *deps) enrichedHoldings(rsaID string) []funds.Holding {
	hs := d.funds.Holdings(rsaID)
	if hs == nil {
		hs = []funds.Holding{}
	}
	today := funds.Today()
	for i := range hs {
		if date, price, ok := d.funds.LatestPrice(hs[i].FundID, today); ok {
			hs[i].NAVDate = date
			hs[i].NAVKobo = price
			hs[i].ValueKobo = money.ValueUnits(hs[i].Units, price)
		}
	}
	return hs
}

// memberStatementActivity derives the statement transactions and opening
// balance for the member's RSA account from the ledger journal. The RSA
// account is credit-normal (liability), so a credit raises the balance.
// Transactions cover [period start, next month); the running balance
// starts from the opening balance.
func memberStatementActivity(l *ledger.Ledger, accountID, period string) (opening money.Kobo, txns []statement.Txn) {
	txns = []statement.Txn{}
	periodStart, err := time.Parse("2006-01", period)
	if err != nil {
		periodStart = time.Now().UTC()
	}
	periodEnd := periodStart.AddDate(0, 1, 0)
	running := money.Kobo(0)
	type line struct {
		date   string
		memo   string
		effect money.Kobo
	}
	var inPeriod []line
	for _, e := range l.Entries() {
		var effect money.Kobo
		for _, p := range e.Postings {
			if p.AccountID == accountID {
				effect += p.Credit - p.Debit
			}
		}
		if effect == 0 {
			continue
		}
		switch {
		case e.PostedAt.Before(periodStart):
			opening += effect
		case e.PostedAt.Before(periodEnd):
			inPeriod = append(inPeriod, line{
				date: e.PostedAt.Format("2006-01-02"), memo: e.Memo, effect: effect,
			})
		}
	}
	// Journal order is chronological, so the running balance stays truthful.
	running = opening
	for _, ln := range inPeriod {
		running += ln.effect
		txns = append(txns, statement.Txn{
			Date: ln.date, Description: ln.memo, Amount: ln.effect, Balance: running,
		})
	}
	return opening, txns
}
