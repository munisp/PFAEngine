package main

// routes_rbbrfa.go — Wave 15 (Track A): Retirement Benefits Bond
// Redemption Fund Account (RBBRFA) routes. Under the CPS, employers
// (especially governments transitioning from Defined Benefits) must fund
// bond redemption accounts that pay retiring employees' ACCRUED RIGHTS
// (pre-CPS service, PRA 2014 s.15); PenCom requires funded-status
// reporting against the outstanding accrued liability. The accounting
// core lives in internal/rbbrfa (engine) + internal/store.RBBRFARepo
// (db/migrations/0033_rbbrfa.sql); every money move posts to the platform
// ledger (Dr bond-fund:{employer} / Cr employer-appropriation:{employer}
// ref rbbrfa-alloc:{tenant}|{ref} on the way in;
// Dr accrued-rights-payable:{member} / Cr bond-fund:{employer} ref
// rbbrfa-redeem:{tenant}|{id} on the way out) and is mirrored into the
// WORM audit chain (rbbrfa.allocation / rbbrfa.redemption).
//
// The outstanding-liability side is owned by Track B (internal/accrued);
// the engine exposes the rbbrfa.LiabilitySource seam and FAILS CLOSED —
// funded_ratio_mille null + "liability unverified (source not wired)" —
// until the lead wires it (mirrors the internal/pcc checker pattern).
//
// Auth: all routes are staff-only (requireStaff).

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/rbbrfa"
	"github.com/munisp/pfaengine/internal/store"
)

// errLiabilityUnverified fails the RBBRFA funded-ratio closed when the
// accrued-rights engine has no SUBMITTED valuation for the employer.
var errLiabilityUnverified = errors.New("no submitted accrued-rights valuation")

// rbbrfaEngine lazily builds the process-singleton RBBRFA engine
// (mirroring the groupLifeEngine pattern in jobs.go, which keeps the
// Wave-2 deps struct untouched). Postgres write-through attaches when
// DATABASE_URL is set; the engine is in-memory otherwise (dev/test). The
// deps ledger is attached on every call — cheap and idempotent — so the
// journal of record is always the service's ledger.
var (
	rbbrfaOnce sync.Once
	rbbrfaVal  *rbbrfa.Engine
	// rbbrfaRestored tracks lazy per-tenant rehydration (funds written via
	// this process land here DB-wins).
	rbbrfaRestoreMu sync.Mutex
	rbbrfaRestored  = map[string]bool{}
)

func rbbrfaEngine(d *deps) *rbbrfa.Engine {
	rbbrfaOnce.Do(func() {
		rbbrfaVal = rbbrfa.NewEngine(d.audit, nil)
		if dsn := httpsrv.Getenv("DATABASE_URL", ""); dsn != "" {
			db, err := store.Open(context.Background(), dsn)
			if err != nil {
				log.Printf("member-svc: rbbrfa store open failed (in-memory engine): %v", err)
				return
			}
			rbbrfaVal.AttachRepo(store.NewRBBRFARepo(db))
			log.Printf("member-svc: RBBRFA bond funds persist to Postgres (0033_rbbrfa)")
		}
		// Lead wiring (Wave 15): funded-ratio liability from the accrued-rights
		// engine (Track B Outstanding over SUBMITTED runs, net of redemptions).
		// ok=false maps to an error so FundStatus stays fail-closed
		// ("liability unverified") rather than reporting a false 1000‰ ratio.
		rbbrfaVal.SetLiabilitySource(rbbrfa.LiabilitySourceFunc(
			func(ctx context.Context, tenantID, employerID string, _ time.Time) (money.Kobo, error) {
				eng := accruedEngine()
				accruedEnsureRestored(ctx, eng, tenantID)
				kobo, ok := eng.Outstanding(tenantID, employerID)
				if !ok {
					return 0, errLiabilityUnverified
				}
				return kobo, nil
			}))
	})
	rbbrfaVal.AttachLedger(d.ledger)
	return rbbrfaVal
}

// rbbrfaEnsureRestored lazily rehydrates a tenant's funds/allocations/
// redemptions (idempotent per tenant; a restore failure retries on the
// next request — fail-loud in the logs, never silently skipped).
func rbbrfaEnsureRestored(ctx context.Context, eng *rbbrfa.Engine, tenant string) {
	rbbrfaRestoreMu.Lock()
	done := rbbrfaRestored[tenant]
	rbbrfaRestoreMu.Unlock()
	if done {
		return
	}
	if err := eng.Restore(ctx, tenant); err != nil {
		log.Printf("member-svc: rbbrfa restore %s: %v", tenant, err)
		return
	}
	rbbrfaRestoreMu.Lock()
	rbbrfaRestored[tenant] = true
	rbbrfaRestoreMu.Unlock()
}

// rbbrfaError maps engine errors to HTTP responses.
func rbbrfaError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, rbbrfa.ErrFundNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "FUND_NOT_FOUND", err)
	case errors.Is(err, rbbrfa.ErrFundExists):
		httpsrv.WriteError(w, http.StatusConflict, "FUND_EXISTS", err)
	case errors.Is(err, rbbrfa.ErrFundClosed):
		httpsrv.WriteError(w, http.StatusConflict, "FUND_CLOSED", err)
	case errors.Is(err, rbbrfa.ErrInsufficientFundBalance):
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "INSUFFICIENT_FUND_BALANCE", err)
	case errors.Is(err, rbbrfa.ErrNonZeroBalance):
		httpsrv.WriteError(w, http.StatusConflict, "NON_ZERO_BALANCE", err)
	case errors.Is(err, rbbrfa.ErrBadAmount),
		errors.Is(err, rbbrfa.ErrBadSource),
		errors.Is(err, rbbrfa.ErrRefRequired),
		errors.Is(err, rbbrfa.ErrMemberRequired),
		errors.Is(err, rbbrfa.ErrEmployerRequired):
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "BAD_RBBRFA_INPUT", err)
	default:
		httpsrv.WriteError(w, http.StatusInternalServerError, "RBBRFA_FAILED", err)
	}
}

// bondFundOpen handles POST /api/v1/bond-funds — open the employer's bond
// redemption fund (one per employer; the fund-cash ledger account is
// pre-opened idempotently).
func (d *deps) bondFundOpen(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := rbbrfaEngine(d)
	rbbrfaEnsureRestored(r.Context(), eng, tenant)
	var in struct {
		EmployerID string `json:"employer_id"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	f, err := eng.OpenFund(r.Context(), tenant, in.EmployerID)
	if err != nil {
		rbbrfaError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"fund": f})
}

// bondFundList handles GET /api/v1/bond-funds — the tenant's bond funds.
func (d *deps) bondFundList(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := rbbrfaEngine(d)
	rbbrfaEnsureRestored(r.Context(), eng, tenant)
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"funds": eng.Funds(tenant)})
}

// bondFundStatus handles GET /api/v1/bond-funds/{employerId} — the funded
// status projection incl. the funded ratio (null + "liability unverified
// (source not wired)" until Track B's LiabilitySource is wired).
func (d *deps) bondFundStatus(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := rbbrfaEngine(d)
	rbbrfaEnsureRestored(r.Context(), eng, tenant)
	st, err := eng.FundStatus(r.Context(), tenant, r.PathValue("employerId"))
	if err != nil {
		rbbrfaError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"status": st})
}

// bondFundAllocate handles POST /api/v1/bond-funds/{employerId}/
// allocations — record money IN (appropriation / FAAC ISPO / bond
// issuance / other). Idempotent by ref: a replayed ref returns the
// existing allocation with duplicate=true and never re-posts.
func (d *deps) bondFundAllocate(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := rbbrfaEngine(d)
	rbbrfaEnsureRestored(r.Context(), eng, tenant)
	var in struct {
		Source     string     `json:"source"`
		AmountKobo money.Kobo `json:"amount_kobo"`
		Ref        string     `json:"ref"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	a, dup, err := eng.RecordAllocation(r.Context(), tenant, rbbrfa.AllocationInput{
		EmployerID: r.PathValue("employerId"),
		Source:     rbbrfa.AllocationSource(strings.ToUpper(strings.TrimSpace(in.Source))),
		AmountKobo: in.AmountKobo,
		Ref:        in.Ref,
	})
	if err != nil {
		rbbrfaError(w, err)
		return
	}
	code := http.StatusCreated
	if dup {
		code = http.StatusOK
	}
	httpsrv.WriteJSON(w, code, map[string]any{"allocation": a, "duplicate": dup})
}

// bondFundRedeem handles POST /api/v1/bond-funds/{employerId}/redemptions
// — pay one accrued-rights grant out of the fund to a retiring member.
// Fail-closed on insufficient balance (INSUFFICIENT_FUND_BALANCE, 422).
func (d *deps) bondFundRedeem(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := rbbrfaEngine(d)
	rbbrfaEnsureRestored(r.Context(), eng, tenant)
	var in struct {
		MemberID        string     `json:"member_id"`
		AccruedRightRef string     `json:"accrued_right_ref"`
		AmountKobo      money.Kobo `json:"amount_kobo"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	rd, err := eng.RecordRedemption(r.Context(), tenant, rbbrfa.RedemptionInput{
		EmployerID:      r.PathValue("employerId"),
		MemberID:        in.MemberID,
		AccruedRightRef: in.AccruedRightRef,
		AmountKobo:      in.AmountKobo,
	})
	if err != nil {
		rbbrfaError(w, err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"redemption": rd})
}

// bondFundReport handles GET /api/v1/bond-funds/{employerId}/report —
// the PenCom-style quarterly funded-status summary: allocations by
// source, redemptions, fund balance, outstanding accrued liability,
// funded ratio and the underfunded flag. ?quarter=YYYYQn selects the
// quarter (default: the current one).
func (d *deps) bondFundReport(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	eng := rbbrfaEngine(d)
	rbbrfaEnsureRestored(r.Context(), eng, tenant)
	employerID := r.PathValue("employerId")
	now := time.Now().UTC()
	quarter := strings.TrimSpace(r.URL.Query().Get("quarter"))
	start, end, err := rbbrfaQuarter(quarter, now)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_QUARTER", err)
		return
	}
	st, err := eng.FundStatus(r.Context(), tenant, employerID)
	if err != nil {
		rbbrfaError(w, err)
		return
	}
	bySource := map[string]int64{}
	for _, s := range rbbrfa.AllocationSources {
		bySource[string(s)] = 0
	}
	allocCount := 0
	var allocTotal money.Kobo
	for _, a := range eng.Allocations(tenant, employerID) {
		if !a.AllocatedAt.Before(start) && a.AllocatedAt.Before(end) {
			bySource[string(a.Source)] += int64(a.AmountKobo)
			allocTotal += a.AmountKobo
			allocCount++
		}
	}
	redeemCount := 0
	var redeemTotal money.Kobo
	for _, rd := range eng.Redemptions(tenant, employerID) {
		if !rd.RedeemedAt.Before(start) && rd.RedeemedAt.Before(end) {
			redeemTotal += rd.AmountKobo
			redeemCount++
		}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"report": map[string]any{
			"employer_id":                employerID,
			"quarter":                    fmt.Sprintf("%04dQ%d", start.Year(), rbbrfaQuarterNo(start.Month())),
			"period_start":               start.Format("2006-01-02"),
			"period_end":                 end.AddDate(0, 0, -1).Format("2006-01-02"),
			"generated_at":               now,
			"allocations_by_source_kobo": bySource,
			"allocations_in_quarter":     allocCount,
			"allocation_total_kobo":      allocTotal,
			"redemptions_in_quarter":     redeemCount,
			"redemption_total_kobo":      redeemTotal,
			"balance_kobo":               st.BalanceKobo,
			"total_allocated_kobo":       st.TotalAllocatedKobo,
			"total_redeemed_kobo":        st.TotalRedeemedKobo,
			"liability_verified":         st.LiabilityVerified,
			"outstanding_liability_kobo": st.OutstandingLiability,
			"funded_ratio_mille":         st.FundedRatioMille,
			"underfunded":                st.Underfunded,
			"liability_note":             st.LiabilityNote,
			"fund_status":                st.Status,
		},
	})
}

// rbbrfaQuarterNo is the 1-based quarter of a month.
func rbbrfaQuarterNo(m time.Month) int { return (int(m)-1)/3 + 1 }

// rbbrfaQuarter parses YYYYQn into the quarter's [start, end) window;
// empty selects the current quarter.
func rbbrfaQuarter(q string, now time.Time) (time.Time, time.Time, error) {
	if q == "" {
		m := time.Month((rbbrfaQuarterNo(now.Month())-1)*3 + 1)
		start := time.Date(now.Year(), m, 1, 0, 0, 0, 0, time.UTC)
		return start, start.AddDate(0, 3, 0), nil
	}
	var year, qn int
	if _, err := fmt.Sscanf(q, "%4dQ%1d", &year, &qn); err != nil || year < 2004 || year > 2200 || qn < 1 || qn > 4 {
		return time.Time{}, time.Time{}, fmt.Errorf("quarter must be YYYYQn (e.g. 2026Q1): %q", q)
	}
	start := time.Date(year, time.Month((qn-1)*3+1), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 3, 0), nil
}
