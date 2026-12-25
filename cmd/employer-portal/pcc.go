package main

// Wave 12 Track A: PenCom Pension Clearance Certificate (PCC) routes —
// the staff-facing evidence-pack lifecycle on top of internal/pcc
// (FR-520 follow-up; PenCom PCC regime: a PCC attests the employer
// remitted ALL due contributions and holds PRA s.4(5) group life cover;
// it is valid ONE YEAR from issue and required for federal contracts).
//
// The GET responses carry the generated evidence pack JSON (the pack IS
// the deliverable this wave — a rendered PDF pack is out of scope).
// Staff gating mirrors the sibling approve/reject handlers: mutating
// routes require the X-Actor staff identity header (403 STAFF_REQUIRED);
// review additionally enforces dual control (reviewer != submitter,
// 403 MAKER_CHECKER) like the e2e-onboarding maker-checker.
//
// Wiring: the engine is built in main.go (marked Wave 12 Track A block).
// The ArrearsSource and GroupLifeChecker seams are intentionally unwired
// here (Track B / lead wires them) — RefreshEvidence fails closed
// ("unverified (checker not wired)") until then.

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/grouplife"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/pcc"
	"github.com/munisp/pfaengine/internal/store"
)

// groupLifeCheckerAdapter bridges the Wave-12 Track-B group-life register
// (glEngine in grouplife.go) to the pcc.GroupLifeChecker seam — the PRA
// 2014 s.4(5) leg of the PCC evidence pack.
type groupLifeCheckerAdapter struct{ engine *grouplife.Engine }

func (a groupLifeCheckerAdapter) GroupLifeValid(_ context.Context, tenantID, employerID string, at time.Time) (bool, string, error) {
	if a.engine == nil {
		return false, "group-life register not initialised", nil
	}
	if !a.engine.ValidAt(tenantID, employerID, at) {
		return false, "no ACTIVE unexpired group life policy on record", nil
	}
	return true, "ACTIVE group life policy in force", nil
}

// ledgerArrearsSource implements pcc.ArrearsSource over the shared ledger
// journal: each accrued PRA s.11 late-remittance penalty charge is one
// ledger_entry (ref penalty:{tenant}|{employer}|{period}|m{n}) whose debit
// sits on the employer's penalty-receivable account. Outstanding = accrued
// debits (no penalty-settlement flow exists yet — accrued IS outstanding).
type ledgerArrearsSource struct{ db *store.DB }

func (s ledgerArrearsSource) OutstandingArrears(ctx context.Context, tenantID, employerID string, _ time.Time) ([]pcc.ArrearsPosition, error) {
	if s.db == nil {
		return nil, nil
	}
	prefix := "penalty:" + tenantID + "|" + employerID + "|%"
	var out []pcc.ArrearsPosition
	err := s.db.WithTenant(ctx, tenantID, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT e.reference, COALESCE(SUM(p.debit_kobo), 0)
			FROM ledger_entry e
			JOIN ledger_posting p ON p.entry_id = e.id
			WHERE e.tenant_id = $1 AND e.reference LIKE $2 AND p.debit_kobo > 0
			GROUP BY e.reference`, tenantID, prefix)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var pos pcc.ArrearsPosition
			var debit int64
			if err := rows.Scan(&pos.Reference, &debit); err != nil {
				return err
			}
			if parts := strings.Split(pos.Reference, "|"); len(parts) >= 3 {
				pos.Period = parts[2]
			}
			pos.Outstanding = money.Kobo(debit)
			out = append(out, pos)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// pccEngine is the process-wide PCC engine; built in main.
var pccEngine *pcc.Engine

// pccEmployerExists is the engine's EmployerLookup seam over the
// in-memory employer registry (tenant-scoped).
func pccEmployerExists(_ context.Context, tenantID, employerID string) bool {
	mu.Lock()
	defer mu.Unlock()
	e, ok := employers[employerID]
	return ok && e.TenantID == tenantID
}

// pccRestore rehydrates the tenant's applications on first touch
// (idempotent; failures are reported inside the engine via
// persist.OnError and fail open to the in-memory state).
func pccRestore(ctx context.Context, tenant string) {
	_ = pccEngine.Restore(ctx, tenant)
}

// pccActor returns the staff identity (X-Actor) or writes 403.
func pccActor(w http.ResponseWriter, r *http.Request) (string, bool) {
	actor := strings.TrimSpace(r.Header.Get("X-Actor"))
	if actor == "" {
		appx.Err(w, 403, "STAFF_REQUIRED", errS("X-Actor staff identity header required"))
		return "", false
	}
	return actor, true
}

// pccEmployer resolves the path employer or writes 404.
func pccEmployer(w http.ResponseWriter, r *http.Request) (*Employer, bool) {
	emp, _, ok := lookupEmployer(appx.Path(r, "id"))
	if !ok {
		appx.Err(w, 404, "NOT_FOUND", errS("employer not found"))
		return nil, false
	}
	return emp, true
}

// writePCCErr maps pcc domain errors onto HTTP statuses.
func writePCCErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, pcc.ErrNotFound):
		appx.Err(w, 404, "NOT_FOUND", err)
	case errors.Is(err, pcc.ErrEmployerNotFound):
		appx.Err(w, 404, "NOT_FOUND", err)
	case errors.Is(err, pcc.ErrMakerChecker):
		appx.Err(w, 403, "MAKER_CHECKER", err)
	case errors.Is(err, pcc.ErrActorRequired), errors.Is(err, pcc.ErrReviewerRequired):
		appx.Err(w, 403, "STAFF_REQUIRED", err)
	case errors.Is(err, pcc.ErrReasonRequired), errors.Is(err, pcc.ErrInvalidYear):
		appx.Err(w, 400, "BAD_REQUEST", err)
	case errors.Is(err, pcc.ErrActiveExists):
		appx.Err(w, 409, "ACTIVE_EXISTS", err)
	case errors.Is(err, pcc.ErrEvidenceRequired):
		appx.Err(w, 409, "EVIDENCE_REQUIRED", err)
	case errors.Is(err, pcc.ErrEvidenceImmutable), errors.Is(err, pcc.ErrNotReviewable):
		appx.Err(w, 409, "STATE_CONFLICT", err)
	default:
		appx.Err(w, 500, "PCC_FAILED", err)
	}
}

// registerPCCRoutes mounts the Wave 12 Track A PCC surface (called from
// the marked block in main.go; also used by the handler tests).
func registerPCCRoutes(mux *http.ServeMux) {
	// Create a DRAFT application for {period_year} (409 ACTIVE_EXISTS when
	// an active application already covers this employer/year).
	mux.HandleFunc("POST /v1/employers/{id}/pcc/applications", func(w http.ResponseWriter, r *http.Request) {
		emp, ok := pccEmployer(w, r)
		if !ok {
			return
		}
		actor, ok := pccActor(w, r)
		if !ok {
			return
		}
		var in struct {
			PeriodYear int `json:"period_year"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		tenant := appx.TenantOf(r)
		pccRestore(r.Context(), tenant)
		app, err := pccEngine.NewApplication(r.Context(), tenant, emp.ID, in.PeriodYear, actor)
		if err != nil {
			writePCCErr(w, err)
			return
		}
		appx.JSON(w, 201, map[string]any{"application": app})
	})

	// List an employer's applications (each carries its evidence pack).
	mux.HandleFunc("GET /v1/employers/{id}/pcc/applications", func(w http.ResponseWriter, r *http.Request) {
		emp, ok := pccEmployer(w, r)
		if !ok {
			return
		}
		tenant := appx.TenantOf(r)
		pccRestore(r.Context(), tenant)
		appx.JSON(w, 200, map[string]any{"applications": pccEngine.List(tenant, emp.ID)})
	})

	// (Re)generate the evidence pack: recomputes contributions_clear from
	// outstanding penalty arrears and group_life_valid via the
	// GroupLifeChecker seam (fail-closed when unwired).
	mux.HandleFunc("POST /v1/employers/{id}/pcc/applications/{appId}/refresh", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := pccEmployer(w, r); !ok {
			return
		}
		if _, ok := pccActor(w, r); !ok {
			return
		}
		tenant := appx.TenantOf(r)
		pccRestore(r.Context(), tenant)
		app, err := pccEngine.RefreshEvidence(r.Context(), tenant, appx.Path(r, "appId"))
		if err != nil {
			writePCCErr(w, err)
			return
		}
		appx.JSON(w, 200, map[string]any{"application": app})
	})

	// Submit the frozen pack for review (maker).
	mux.HandleFunc("POST /v1/employers/{id}/pcc/applications/{appId}/submit", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := pccEmployer(w, r); !ok {
			return
		}
		actor, ok := pccActor(w, r)
		if !ok {
			return
		}
		tenant := appx.TenantOf(r)
		pccRestore(r.Context(), tenant)
		app, err := pccEngine.Submit(tenant, appx.Path(r, "appId"), actor)
		if err != nil {
			writePCCErr(w, err)
			return
		}
		appx.JSON(w, 200, map[string]any{"application": app})
	})

	// Review under dual control (checker != maker): {decision:
	// APPROVE|REJECT, reason?, cert_ref?}. APPROVE issues the certificate
	// (cert_ref PCC-{tenant}-{year}-{seq} unless supplied, expires_at =
	// issued_at + 1 year — the PenCom PCC validity).
	mux.HandleFunc("POST /v1/employers/{id}/pcc/applications/{appId}/review", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := pccEmployer(w, r); !ok {
			return
		}
		reviewer, ok := pccActor(w, r)
		if !ok {
			return
		}
		var in struct {
			Decision string `json:"decision"`
			Reason   string `json:"reason"`
			CertRef  string `json:"cert_ref"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		var approve bool
		switch strings.ToUpper(strings.TrimSpace(in.Decision)) {
		case "APPROVE":
			approve = true
		case "REJECT":
			approve = false
		default:
			appx.Err(w, 400, "BAD_REQUEST", errS("decision must be APPROVE or REJECT"))
			return
		}
		tenant := appx.TenantOf(r)
		pccRestore(r.Context(), tenant)
		app, err := pccEngine.Review(tenant, appx.Path(r, "appId"), reviewer, approve, in.Reason, in.CertRef)
		if err != nil {
			writePCCErr(w, err)
			return
		}
		appx.JSON(w, 200, map[string]any{"application": app})
	})
}
