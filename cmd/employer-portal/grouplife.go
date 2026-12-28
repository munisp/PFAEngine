package main

// Wave 12 (Track B): PRA 2014 s.4(5) group life insurance register —
// routes, repo wiring and the employer compliance effect.
//
// PRA 2014 s.4(5) requires every employer to maintain Group Life Insurance
// for each employee of at least 3x the employee's annual total emolument,
// with the premium paid at commencement. The domain engine is
// internal/grouplife; durability is internal/store.GroupLifeRepo
// (db/migrations/0025_group_life.sql); the daily expiry sweep lives in
// member-svc (job group-life-sweep, cron SCHED_GROUP_LIFE_SWEEP).
//
// Routes (all staff-gated on the X-Actor staff identity header, mirroring
// the portal's approve/reject convention):
//
//	POST /v1/employers/{id}/group-life                    register (auto-supersedes the ACTIVE policy)
//	GET  /v1/employers/{id}/group-life                    current policy + full history
//	POST /v1/employers/{id}/group-life/{policyId}/verify  staff verification of the certificate document
//	GET  /v1/employers/{id}/group-life/coverage           statutory 3x coverage check
//
// Compliance effect: the read paths degrade the employer's in-memory
// compliance_state COMPLIANT→WATCH when the register shows a lapsed policy
// (an EXPIRED record with no live replacement). DEFAULTING stays a manual
// staff decision — a lapsed group-life premium is not a missed remittance.
// The member-svc sweep job emits the immediate audit + notification; the
// effect here is the employer-domain realisation once the shared DB state
// (DB-wins Restore) shows the expiry.

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/grouplife"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/store"
)

// glEngine is the group-life register (package-level so the handlers share
// it; wired to Postgres in registerGroupLife when DATABASE_URL is set,
// in-memory otherwise — same convention as the onboarding store above).
var glEngine = grouplife.NewEngine()

// glEmolumentSource supplies the annual total emolument for the statutory
// 3x coverage check. The Postgres implementation
// (store.GroupLifeRepo.AnnualEmolumentKobo) derives it from the durable
// payroll contribution lines; nil means no payroll source is configured and
// the coverage route fails closed with data_gap.
var glEmolumentSource interface {
	AnnualEmolumentKobo(ctx context.Context, tenant, employerID string) (money.Kobo, bool, error)
}

// glRestored tracks lazy per-tenant rehydration (the portal serves many
// tenants; a tenant's register restores from Postgres on first touch —
// DB-wins per policy, so the sweep's EXPIRED transitions land here).
var glRestored = map[string]bool{}

// glEnsureRestored lazily rehydrates a tenant's register (idempotent).
func glEnsureRestored(ctx context.Context, tenant string) {
	if glRestored[tenant] {
		return
	}
	if err := glEngine.Restore(ctx, tenant); err != nil {
		log.Printf("employer-portal: group-life restore %s: %v", tenant, err)
		return // retry on the next request; in-memory state stays usable
	}
	glRestored[tenant] = true
}

// registerGroupLife wires the group-life engine (Postgres write-through
// when DATABASE_URL is set) and registers the Wave-12 Track-B routes.
// Called from main()'s marked block.
func registerGroupLife(mux *http.ServeMux) {
	if dsn := appx.Env("DATABASE_URL", ""); dsn != "" {
		db, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("employer-portal: DATABASE_URL set but group-life store.Open failed: %v", err)
		}
		repo := store.NewGroupLifeRepo(db)
		glEngine.AttachRepo(repo)
		glEmolumentSource = repo
		log.Printf("employer-portal: group-life register persists to Postgres (0025_group_life)")
	}

	mux.HandleFunc("POST /v1/employers/{id}/group-life", groupLifeRegister)
	mux.HandleFunc("GET /v1/employers/{id}/group-life", groupLifeGet)
	mux.HandleFunc("POST /v1/employers/{id}/group-life/{policyId}/verify", groupLifeVerify)
	mux.HandleFunc("GET /v1/employers/{id}/group-life/coverage", groupLifeCoverage)
}

// groupLifeActor gates staff actions on the X-Actor staff identity header
// (the portal's approve/reject convention; the gateway verifies identity in
// production).
func groupLifeActor(w http.ResponseWriter, r *http.Request) (string, bool) {
	actor := strings.TrimSpace(r.Header.Get("X-Actor"))
	if actor == "" {
		appx.Err(w, 403, "STAFF_REQUIRED", errS("X-Actor staff identity header required"))
		return "", false
	}
	return actor, true
}

// groupLifeRegister handles POST /v1/employers/{id}/group-life — register
// the employer's group-life policy. Exactly one policy is ACTIVE per
// employer: registration auto-supersedes the prior ACTIVE policy (history
// retained for audit). PRA s.4(5) validation lives in the engine: premium
// paid at commencement (premium_kobo > 0), expires_on after starts_on.
func groupLifeRegister(w http.ResponseWriter, r *http.Request) {
	actor, ok := groupLifeActor(w, r)
	if !ok {
		return
	}
	emp, _, ok := lookupEmployer(appx.Path(r, "id"))
	if !ok {
		appx.Err(w, 404, "NOT_FOUND", errS("employer not found"))
		return
	}
	var in struct {
		InsurerName      string     `json:"insurer_name"`
		InsurerLicence   string     `json:"insurer_licence"`
		PolicyNumber     string     `json:"policy_number"`
		CoverageKobo     money.Kobo `json:"coverage_kobo"`
		PremiumKobo      money.Kobo `json:"premium_kobo"`
		EmployeesCovered int        `json:"employees_covered"`
		StartsOn         string     `json:"starts_on"`  // YYYY-MM-DD
		ExpiresOn        string     `json:"expires_on"` // YYYY-MM-DD
		EvidenceRef      string     `json:"evidence_ref"`
	}
	if err := appx.Decode(r, &in); err != nil {
		appx.Err(w, 400, "BAD_REQUEST", err)
		return
	}
	starts, err := time.Parse("2006-01-02", strings.TrimSpace(in.StartsOn))
	if err != nil {
		appx.Err(w, 400, "BAD_REQUEST", errS("starts_on must be YYYY-MM-DD"))
		return
	}
	expires, err := time.Parse("2006-01-02", strings.TrimSpace(in.ExpiresOn))
	if err != nil {
		appx.Err(w, 400, "BAD_REQUEST", errS("expires_on must be YYYY-MM-DD"))
		return
	}
	tenant := appx.TenantOf(r)
	glEnsureRestored(r.Context(), tenant)
	p, superseded, err := glEngine.RegisterPolicy(tenant, grouplife.RegisterPolicyInput{
		EmployerID: emp.ID, InsurerName: in.InsurerName, InsurerLicence: in.InsurerLicence,
		PolicyNumber: in.PolicyNumber, CoverageKobo: in.CoverageKobo, PremiumKobo: in.PremiumKobo,
		EmployeesCovered: in.EmployeesCovered, StartsOn: starts, ExpiresOn: expires,
		EvidenceRef: in.EvidenceRef,
	})
	if err != nil {
		appx.Err(w, 422, "GROUP_LIFE_INVALID", err)
		return
	}
	aud.Append(audit.Record{TenantID: tenant, Actor: actor, Action: "grouplife.policy_registered",
		EntityType: "group_life_policy", EntityID: p.ID,
		After: map[string]any{"policy": p, "employer_id": emp.ID}})
	if superseded != nil {
		aud.Append(audit.Record{TenantID: tenant, Actor: actor, Action: "grouplife.policy_superseded",
			EntityType: "group_life_policy", EntityID: superseded.ID,
			After: map[string]any{"superseded_by": p.ID, "employer_id": emp.ID}})
	}
	appx.JSON(w, 201, map[string]any{"policy": p, "superseded": superseded})
}

// groupLifeGet handles GET /v1/employers/{id}/group-life — the employer's
// current ACTIVE policy plus the full history (the supersession/expiry
// chain is the PenCom evidence trail).
func groupLifeGet(w http.ResponseWriter, r *http.Request) {
	if _, ok := groupLifeActor(w, r); !ok {
		return
	}
	emp, _, ok := lookupEmployer(appx.Path(r, "id"))
	if !ok {
		appx.Err(w, 404, "NOT_FOUND", errS("employer not found"))
		return
	}
	tenant := appx.TenantOf(r)
	glEnsureRestored(r.Context(), tenant)
	glApplyComplianceEffect(emp)
	current, found := glEngine.Current(tenant, emp.ID)
	history := glEngine.History(tenant, emp.ID)
	if history == nil {
		history = []grouplife.Policy{}
	}
	out := map[string]any{"employer_id": emp.ID, "history": history}
	if found {
		out["current"] = current
	} else {
		out["current"] = nil
	}
	appx.JSON(w, 200, out)
}

// groupLifeVerify handles POST /v1/employers/{id}/group-life/{policyId}/
// verify — staff verification that the paper certificate document matches
// the register (records verifier + timestamp; only the ACTIVE policy can
// be verified).
func groupLifeVerify(w http.ResponseWriter, r *http.Request) {
	actor, ok := groupLifeActor(w, r)
	if !ok {
		return
	}
	emp, _, ok := lookupEmployer(appx.Path(r, "id"))
	if !ok {
		appx.Err(w, 404, "NOT_FOUND", errS("employer not found"))
		return
	}
	tenant := appx.TenantOf(r)
	glEnsureRestored(r.Context(), tenant)
	p, err := glEngine.Verify(tenant, appx.Path(r, "policyId"), actor, time.Now().UTC())
	if err != nil {
		switch {
		case errors.Is(err, grouplife.ErrPolicyNotFound):
			appx.Err(w, 404, "NOT_FOUND", err)
		case errors.Is(err, grouplife.ErrNotActive):
			appx.Err(w, 409, "POLICY_NOT_ACTIVE", err)
		default:
			appx.Err(w, 422, "GROUP_LIFE_INVALID", err)
		}
		return
	}
	if p.EmployerID != emp.ID {
		// Fail-closed: never verify across employer boundaries.
		appx.Err(w, 404, "NOT_FOUND", errS("policy not found for employer"))
		return
	}
	aud.Append(audit.Record{TenantID: tenant, Actor: actor, Action: "grouplife.policy_verified",
		EntityType: "group_life_policy", EntityID: p.ID,
		After: map[string]any{"policy": p, "employer_id": emp.ID}})
	appx.JSON(w, 200, map[string]any{"policy": p})
}

// groupLifeCoverage handles GET /v1/employers/{id}/group-life/coverage —
// the statutory PRA s.4(5) check: cover of at least 3x the annual total
// emolument. Emoluments come from the durable payroll schedules
// (contribution lines; see store.GroupLifeRepo.AnnualEmolumentKobo).
// Honest fail-closed: no payroll data returns covered=false with
// required_kobo=0 and data_gap=true — never a vacuous pass.
func groupLifeCoverage(w http.ResponseWriter, r *http.Request) {
	if _, ok := groupLifeActor(w, r); !ok {
		return
	}
	emp, _, ok := lookupEmployer(appx.Path(r, "id"))
	if !ok {
		appx.Err(w, 404, "NOT_FOUND", errS("employer not found"))
		return
	}
	tenant := appx.TenantOf(r)
	glEnsureRestored(r.Context(), tenant)
	var total money.Kobo
	var sourceErr string
	if glEmolumentSource != nil {
		t, hasData, err := glEmolumentSource.AnnualEmolumentKobo(r.Context(), tenant, emp.ID)
		if err != nil {
			// Fail closed, but loud: the gap is reported, never silently
			// treated as covered.
			log.Printf("employer-portal: group-life emolument source %s/%s: %v", tenant, emp.ID, err)
			sourceErr = err.Error()
		} else if hasData {
			total = t
		}
	}
	res := glEngine.CoverageCheck(tenant, emp.ID, total)
	glApplyComplianceEffect(emp)
	out := map[string]any{
		"employer_id":           emp.ID,
		"annual_emolument_kobo": total,
		"required_kobo":         res.RequiredKobo,
		"covered":               res.Covered,
		"shortfall_kobo":        res.ShortfallKobo,
		"data_gap":              res.DataGap,
		"compliance_state":      emp.Compliance,
	}
	if res.Policy != nil {
		out["policy"] = res.Policy
	} else {
		out["policy"] = nil
	}
	if sourceErr != "" {
		out["emolument_source_error"] = sourceErr
	}
	appx.JSON(w, 200, out)
}

// glApplyComplianceEffect realises the employer-domain compliance effect of
// a lapsed group-life policy: when the register shows an EXPIRED policy
// with no live cover, the employer degrades COMPLIANT→WATCH (audit-logged).
// DEFAULTING is untouched — a lapsed group-life premium is not a missed
// remittance, so escalation past WATCH stays a manual staff decision. The
// never-registered case does NOT degrade here: that gap is caught at
// onboarding by the FR-515 glip_evidence step and by the PCC eligibility
// check (grouplife.PolicyChecker).
func glApplyComplianceEffect(emp *Employer) {
	mu.Lock()
	compliant := emp.Compliance == "COMPLIANT"
	mu.Unlock()
	if !compliant {
		return
	}
	if glEngine.Valid(emp.TenantID, emp.ID) {
		return // live cover — nothing to degrade
	}
	var lapsed *grouplife.Policy
	for _, p := range glEngine.History(emp.TenantID, emp.ID) {
		if p.Status == grouplife.Expired {
			cp := p
			lapsed = &cp
			break
		}
	}
	if lapsed == nil {
		return
	}
	mu.Lock()
	if emp.Compliance != "COMPLIANT" { // re-check under lock
		mu.Unlock()
		return
	}
	emp.Compliance = "WATCH"
	mu.Unlock()
	saveEmployer(emp.ID)
	aud.Append(audit.Record{TenantID: emp.TenantID, Actor: "system",
		Action: "employer.compliance_degraded", EntityType: "employer", EntityID: emp.ID,
		After: map[string]any{
			"from": "COMPLIANT", "to": "WATCH",
			"reason": "group_life_expired", "policy_id": lapsed.ID,
			"note": "PRA 2014 s.4(5) group-life policy lapsed; DEFAULTING stays manual",
		}})
}
