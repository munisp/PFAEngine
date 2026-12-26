package main

// Wave 13 Track G: settlement of accrued PRA 2014 s.11 late-remittance
// penalty charges. Before this wave the penalty charges posted by
// member-svc (refs penalty:{tenant}|{employer}|{period}|m{n}, debits on
// the employer's penalty-receivable account) could never be marked PAID —
// the PCC evidence pack therefore treated accrual as outstanding forever.
//
// POST /v1/employers/{id}/penalties/settle records the employer's
// payment: staff (X-Actor) supply {period, month?, amount_kobo,
// bank_ref}; the handler nets the employer's outstanding charges, then
// posts one WORM ledger entry per settled charge (Dr custody-cash /
// Cr penalty-receivable, ref penalty-settle:{tenant}|{employer}|
// {period}|m{n}) through store.LedgerRepo — the same durable authority
// the accrual side writes through, so the WORM triggers and the seq
// replay order hold. The reference vocabulary lives in
// internal/penalty/settle.go.
//
// Semantics:
//   - Full settlement only: amount_kobo must equal the outstanding total
//     of the selected charges (one month when month is set, otherwise the
//     whole period). A mismatched amount is a 400 — never a silent
//     partial write.
//   - Idempotent by reference: the settle ref is deterministic per
//     charge, so a double-settle is a 409 ALREADY_SETTLED and a retried
//     post is a ledger no-op.
//   - Fail-closed: without a durable ledger (DATABASE_URL unset) the
//     route is a 503 — money never moves without the WORM journal.
//   - The Wave-12 arrears source (pcc.go) nets these settlement credits,
//     so a settled penalty stops blocking PCC issuance.
//
// Audit: every settlement appends penalty.settled to the portal's audit
// store with the bank reference.

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/penalty"
	"github.com/munisp/pfaengine/internal/store"
)

// settleDB / settleRepo are the durable ledger seam for penalty
// settlement, wired by registerPenaltySettle when DATABASE_URL is set
// (nil = fail-closed 503 — no WORM journal, no money movement).
var (
	settleDB   *store.DB
	settleRepo *store.LedgerRepo
)

// penaltyCharge is one accrued penalty charge with its outstanding
// (settlement-netted) balance.
type penaltyCharge struct {
	Ref         string     `json:"reference"` // penalty:{tenant}|{employer}|{period}|m{month}
	Period      string     `json:"period"`    // YYYY-MM
	Month       int        `json:"month"`     // started overdue month
	Outstanding money.Kobo `json:"outstanding_kobo"`
}

// registerPenaltySettle wires the Wave 13 Track G penalty-settlement
// route (called from main()'s marked block). Wave 19 adds the read side:
// GET /v1/employers/{id}/penalties/settlements lists the recorded
// settlements from the same WORM journal the POST writes through.
func registerPenaltySettle(mux *http.ServeMux) {
	if dsn := appx.Env("DATABASE_URL", ""); dsn != "" {
		db, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("employer-portal: DATABASE_URL set but penalty-settle store.Open failed: %v", err)
		}
		settleDB = db
		settleRepo = store.NewLedgerRepo(db)
	}
	mux.HandleFunc("POST /v1/employers/{id}/penalties/settle", penaltySettle)
	mux.HandleFunc("GET /v1/employers/{id}/penalties/settlements", penaltySettlements)
}

// outstandingPenaltyCharges nets the employer's accrued penalty charges
// against recorded settlements on the shared ledger journal: charge
// debits minus settlement credits, both on the employer's
// penalty-receivable account, joined by the charge/settle reference pair.
// Fully settled charges drop out (outstanding <= 0). This is the SAME
// netting the Wave-12 PCC arrears source applies (pcc.go).
func outstandingPenaltyCharges(ctx context.Context, db *store.DB, tenantID, employerID string) ([]penaltyCharge, error) {
	if db == nil {
		return nil, nil
	}
	arID := penalty.ReceivableAccountID(tenantID, employerID)
	chargePrefix := penalty.ChargeRefPrefix + tenantID + "|" + employerID + "|%"
	settlePrefix := penalty.SettleRefPrefix + tenantID + "|" + employerID + "|%"
	var out []penaltyCharge
	err := db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT e.reference, COALESCE(SUM(p.debit_kobo), 0)
			FROM ledger_entry e
			JOIN ledger_posting p ON p.entry_id = e.id
			WHERE e.tenant_id = $1 AND e.reference LIKE $2
			  AND p.account_id = $3 AND p.debit_kobo > 0
			GROUP BY e.reference`, tenantID, chargePrefix, arID)
		if err != nil {
			return err
		}
		defer rows.Close()
		byRef := map[string]penaltyCharge{}
		var order []string
		for rows.Next() {
			var c penaltyCharge
			var debit int64
			if err := rows.Scan(&c.Ref, &debit); err != nil {
				return err
			}
			c.Outstanding = money.Kobo(debit)
			c.Period, c.Month = parseChargeRefParts(c.Ref)
			byRef[c.Ref] = c
			order = append(order, c.Ref)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
		// Net the settlement credits posted against the same receivable.
		srows, err := tx.QueryContext(ctx, `
			SELECT e.reference, COALESCE(SUM(p.credit_kobo), 0)
			FROM ledger_entry e
			JOIN ledger_posting p ON p.entry_id = e.id
			WHERE e.tenant_id = $1 AND e.reference LIKE $2
			  AND p.account_id = $3 AND p.credit_kobo > 0
			GROUP BY e.reference`, tenantID, settlePrefix, arID)
		if err != nil {
			return err
		}
		defer srows.Close()
		settled := map[string]money.Kobo{}
		for srows.Next() {
			var ref string
			var credit int64
			if err := srows.Scan(&ref, &credit); err != nil {
				return err
			}
			settled[ref] = money.Kobo(credit)
		}
		if err := srows.Err(); err != nil {
			return err
		}
		for _, ref := range order {
			c := byRef[ref]
			if sref, ok := penalty.SettleRefForCharge(ref); ok {
				c.Outstanding -= settled[sref]
			}
			if c.Outstanding <= 0 {
				continue // fully settled (or never accrued)
			}
			out = append(out, c)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// parseChargeRefParts extracts the period and started-month from a
// penalty charge reference (penalty:{tenant}|{employer}|{period}|m{n}).
// Best-effort: malformed refs yield zero values and never match a
// period/month filter.
func parseChargeRefParts(ref string) (period string, month int) {
	parts := strings.Split(ref, "|")
	if len(parts) < 4 {
		return "", 0
	}
	period = parts[2]
	m, err := strconv.Atoi(strings.TrimPrefix(parts[3], "m"))
	if err != nil {
		return period, 0
	}
	return period, m
}

// settleRefExists reports whether the settlement entry for one charge is
// already on the WORM journal (the double-settle guard).
func settleRefExists(ctx context.Context, db *store.DB, tenantID, ref string) (bool, error) {
	if db == nil {
		return false, nil
	}
	var exists bool
	err := db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `
			SELECT EXISTS(SELECT 1 FROM ledger_entry
				WHERE tenant_id = $1 AND reference = $2)`, tenantID, ref).Scan(&exists)
	})
	return exists, err
}

// penaltySettle handles POST /v1/employers/{id}/penalties/settle — record
// an employer's payment of accrued PRA s.11 penalty charges and post the
// WORM settlement entries (Dr custody-cash / Cr penalty-receivable per
// charge). See the file header for the semantics.
func penaltySettle(w http.ResponseWriter, r *http.Request) {
	actor, ok := groupLifeActor(w, r) // the portal's staff-identity gate
	if !ok {
		return
	}
	emp, _, ok := lookupEmployer(appx.Path(r, "id"))
	if !ok {
		appx.Err(w, 404, "NOT_FOUND", errS("employer not found"))
		return
	}
	if settleRepo == nil || settleDB == nil {
		appx.Err(w, 503, "SETTLEMENT_UNAVAILABLE", errS("penalty settlement requires the durable ledger (DATABASE_URL)"))
		return
	}
	var in struct {
		Period     string     `json:"period"` // YYYY-MM remittance period
		Month      int        `json:"month"`  // optional: settle one started month only
		AmountKobo money.Kobo `json:"amount_kobo"`
		BankRef    string     `json:"bank_ref"`
	}
	if err := appx.Decode(r, &in); err != nil {
		appx.Err(w, 400, "BAD_REQUEST", err)
		return
	}
	period := strings.TrimSpace(in.Period)
	if _, err := time.Parse("2006-01", period); err != nil {
		appx.Err(w, 400, "BAD_REQUEST", errS("period must be YYYY-MM"))
		return
	}
	if in.Month < 0 || in.AmountKobo <= 0 || strings.TrimSpace(in.BankRef) == "" {
		appx.Err(w, 400, "BAD_REQUEST", errS("amount_kobo must be positive, bank_ref is required, month must be >= 0"))
		return
	}
	tenant := appx.TenantOf(r)
	ctx := r.Context()

	charges, err := outstandingPenaltyCharges(ctx, settleDB, tenant, emp.ID)
	if err != nil {
		appx.Err(w, 500, "SETTLEMENT_FAILED", err)
		return
	}
	var selected []penaltyCharge
	for _, c := range charges {
		if c.Period != period {
			continue
		}
		if in.Month > 0 && c.Month != in.Month {
			continue
		}
		selected = append(selected, c)
	}
	if len(selected) == 0 {
		// Nothing outstanding: either already settled (409 — the
		// idempotency anchor) or never accrued (404).
		if in.Month > 0 {
			exists, err := settleRefExists(ctx, settleDB, tenant,
				penalty.SettleRef(tenant, emp.ID, period, in.Month))
			if err == nil && exists {
				appx.Err(w, 409, "ALREADY_SETTLED", errS("penalty charge already settled"))
				return
			}
		} else {
			for m := 1; m <= 120; m++ {
				exists, err := settleRefExists(ctx, settleDB, tenant,
					penalty.SettleRef(tenant, emp.ID, period, m))
				if err != nil {
					break
				}
				if exists {
					appx.Err(w, 409, "ALREADY_SETTLED", errS("penalty charges for this period already settled"))
					return
				}
			}
		}
		appx.Err(w, 404, "NO_OUTSTANDING_CHARGE", errS("no outstanding penalty charge for this employer/period"))
		return
	}
	var total money.Kobo
	for _, c := range selected {
		total += c.Outstanding
	}
	if in.AmountKobo != total {
		appx.Err(w, 400, "AMOUNT_MISMATCH", fmt.Errorf(
			"amount_kobo %d does not equal the outstanding total %d (full settlement only)",
			int64(in.AmountKobo), int64(total)))
		return
	}
	// Double-settle guard (the deterministic settle ref is the
	// idempotency anchor; the journal write below is idempotent too).
	for _, c := range selected {
		_, month := parseChargeRefParts(c.Ref)
		if month <= 0 {
			continue
		}
		exists, err := settleRefExists(ctx, settleDB, tenant,
			penalty.SettleRef(tenant, emp.ID, c.Period, month))
		if err != nil {
			appx.Err(w, 500, "SETTLEMENT_FAILED", err)
			return
		}
		if exists {
			appx.Err(w, 409, "ALREADY_SETTLED", errS("penalty charge "+c.Ref+" already settled"))
			return
		}
	}

	// Post one WORM settlement entry per charge: Dr custody-cash /
	// Cr penalty-receivable. Each write is idempotent by (tenant, entry
	// id); a mid-loop failure leaves posted entries settled, and a retry
	// skips them (the double-settle guard above) to finish the rest.
	now := time.Now().UTC()
	type settledEntry struct {
		Reference  string     `json:"reference"`
		EntryID    string     `json:"entry_id"`
		AmountKobo money.Kobo `json:"amount_kobo"`
	}
	settled := []settledEntry{}
	for _, c := range selected {
		_, month := parseChargeRefParts(c.Ref)
		if month <= 0 {
			continue
		}
		entry := penalty.SettlementEntry(tenant, emp.ID, c.Period, month, c.Outstanding,
			strings.TrimSpace(in.BankRef), now)
		if err := settleRepo.SaveEntry(ctx, tenant, entry); err != nil {
			appx.Err(w, 500, "SETTLEMENT_FAILED",
				fmt.Errorf("settlement entry %s: %w", entry.Reference, err))
			return
		}
		settled = append(settled, settledEntry{
			Reference: entry.Reference, EntryID: entry.ID, AmountKobo: c.Outstanding})
	}
	aud.Append(audit.Record{TenantID: tenant, Actor: actor, Action: "penalty.settled",
		EntityType: "employer", EntityID: emp.ID,
		After: map[string]any{
			"period": period, "month": in.Month, "bank_ref": strings.TrimSpace(in.BankRef),
			"total_kobo": int64(total), "entries": settled,
		}})
	appx.JSON(w, 201, map[string]any{
		"settlement": map[string]any{
			"employer_id": emp.ID, "period": period, "month": in.Month,
			"total_kobo": total, "bank_ref": strings.TrimSpace(in.BankRef),
			"entries": settled,
		},
	})
}

// penaltySettlement is one recorded penalty settlement entry (the read
// side of POST .../penalties/settle), sourced from the WORM ledger
// journal. Amount is integer kobo (DA-03).
type penaltySettlement struct {
	Reference  string     `json:"reference"` // penalty-settle:{tenant}|{employer}|{period}|m{n}
	EntryID    string     `json:"entry_id"`
	Period     string     `json:"period"` // YYYY-MM (parsed from the reference)
	Month      int        `json:"month"`  // started overdue month (parsed from the reference)
	Memo       string     `json:"memo"`   // carries the staff-recorded bank reference
	AmountKobo money.Kobo `json:"amount_kobo"`
	PostedAt   time.Time  `json:"posted_at"`
}

// penaltySettlementsList reads the employer's recorded penalty
// settlements from the shared WORM ledger journal: every
// penalty-settle:{tenant}|{employer}|... entry and the credit it posted
// to the employer's penalty-receivable account. Tenant-scoped via
// WithTenant + the tenant-pinned reference prefix and account id.
func penaltySettlementsList(ctx context.Context, db *store.DB, tenantID, employerID string) ([]penaltySettlement, error) {
	out := []penaltySettlement{}
	if db == nil {
		return out, nil
	}
	arID := penalty.ReceivableAccountID(tenantID, employerID)
	settlePrefix := penalty.SettleRefPrefix + tenantID + "|" + employerID + "|%"
	err := db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT e.id, e.reference, e.memo, e.posted_at, COALESCE(SUM(p.credit_kobo), 0)
			FROM ledger_entry e
			JOIN ledger_posting p ON p.entry_id = e.id
			WHERE e.tenant_id = $1 AND e.reference LIKE $2
			  AND p.account_id = $3 AND p.credit_kobo > 0
			GROUP BY e.id, e.reference, e.memo, e.posted_at
			ORDER BY e.posted_at, e.id`, tenantID, settlePrefix, arID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s penaltySettlement
			var memo sql.NullString
			var amount int64
			if err := rows.Scan(&s.EntryID, &s.Reference, &memo, &s.PostedAt, &amount); err != nil {
				return err
			}
			s.Memo = memo.String
			s.AmountKobo = money.Kobo(amount)
			s.Period, s.Month = parseChargeRefParts(s.Reference)
			out = append(out, s)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// penaltySettlements handles GET /v1/employers/{id}/penalties/settlements
// — the staff read side of the Wave 13 Track G settle route: list the
// penalty settlements recorded for one employer (refs
// penalty-settle:{tenant}|{employer}|{period}|m{n}) from the same WORM
// journal the POST writes through. Same gates as the POST: staff
// identity, known employer, fail-closed 503 without the durable ledger.
func penaltySettlements(w http.ResponseWriter, r *http.Request) {
	if _, ok := groupLifeActor(w, r); !ok { // the portal's staff-identity gate
		return
	}
	emp, _, ok := lookupEmployer(appx.Path(r, "id"))
	if !ok {
		appx.Err(w, 404, "NOT_FOUND", errS("employer not found"))
		return
	}
	if settleDB == nil {
		appx.Err(w, 503, "SETTLEMENT_UNAVAILABLE", errS("penalty settlements require the durable ledger (DATABASE_URL)"))
		return
	}
	tenant := appx.TenantOf(r)
	settlements, err := penaltySettlementsList(r.Context(), settleDB, tenant, emp.ID)
	if err != nil {
		appx.Err(w, 500, "SETTLEMENT_FAILED", err)
		return
	}
	appx.JSON(w, 200, map[string]any{
		"employer_id": emp.ID,
		"settlements": settlements,
	})
}
