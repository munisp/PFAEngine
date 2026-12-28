package main

// # --- Wave 33 Track 2: union-anchored group micropension ---
// Informal-sector micropension through market unions, okada/keke
// cooperatives and trade associations (engine: internal/coop;
// durability: internal/store.CoopRepo, db/migrations/0045_coop_unions.sql).
// A UNION anchors a roster of members, each with a contracted weekly
// micro-contribution (₦200–₦50,000). Market-day debit runs post Dr
// custody-cash / Cr member-rsa through the ledgerswitch money backend,
// idempotent per (union, member, week) via the deterministic reference
// "coop:debit:{unionID}:{memberRef}:{weekStart}"; every attempt is a WORM
// coop_debit_run record (POSTED / FAILED / SKIPPED with reason).
//
// Surface: staff union register (create / list / get), bulk roster
// onboarding (per-row results; the member registry existence/consent
// seam — coop.MemberVerifier — fails unknown refs closed), the weekly
// debit-run trigger, and the collection dashboard. Members self-serve
// their own memberships via GET /api/v1/unions/mine (claims-scoped; the
// member's RSA IDs/subject from the verified claims, fail closed).
//
// Auth: union management is STAFF (requireStaff); /mine is member-scoped.
// The staff actor identity comes from the verified claims via actorOf.

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/coop"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/member"
	"github.com/munisp/pfaengine/internal/store"
)

// coopEngine is the package-level engine + repo slot the lead wires from
// main.go via (*deps).wireCoop (mirroring the per-wave wiring blocks).
var (
	coopEng  *coop.Engine
	coopRepo *store.CoopRepo
)

var errCoopUnconfigured = errors.New("coop union engine not configured")

// coopRegistryVerifier is the default coop.MemberVerifier backed by the
// live member registry: the ref must resolve to a real RSA (by PIN or RSA
// id) in the SAME tenant with an ISSUED PIN and an ACTIVE account — the
// existence + consent proxy (PIN issuance implies the KYC-passed,
// consented onboarding completed). Unknown linkage fails closed.
type coopRegistryVerifier struct{ reg *member.Registry }

func (v coopRegistryVerifier) VerifyMember(_ context.Context, tenant, ref string) (bool, error) {
	if v.reg == nil {
		return false, nil
	}
	rsa, ok := v.reg.RSAByPIN(ref)
	if !ok {
		rsa, ok = v.reg.GetRSA(ref)
	}
	if !ok || rsa == nil {
		return false, nil
	}
	if rsa.TenantID != tenant {
		return false, nil
	}
	return rsa.PINStatus == member.PINIssued && rsa.Status == "ACTIVE", nil
}

// wireCoop builds the coop engine + Postgres repo and stores them in the
// package-level slots. Nil-safe: a nil db keeps the engine in-memory
// (the house convention — DATABASE_URL unset). The money backend is
// d.moneyLedger() (the ledgerswitch primary, TigerBeetle-transparent);
// the verifier defaults to the member registry (the lead may replace it
// with a consent-aware implementation via SetVerifier).
//
// The lead calls this once from main.go's wiring block, e.g.:
//
//	d.wireCoop(idb)   // idb is the *store.DB (may be nil)
func (d *deps) wireCoop(db *store.DB) {
	eng := coop.NewEngine(d.moneyLedger(), coopRegistryVerifier{reg: d.members})
	if db != nil {
		coopRepo = store.NewCoopRepo(db)
		eng.AttachRepo(coopRepo)
	}
	coopEng = eng
}

// coopEngineOrFail returns the wired engine or fails the request closed.
func (d *deps) coopEngineOrFail(w http.ResponseWriter) *coop.Engine {
	if coopEng == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "COOP_UNCONFIGURED", errCoopUnconfigured)
		return nil
	}
	if d.ledger != nil {
		coopEng.SetBackend(d.moneyLedger()) // idempotent wiring (tests build deps directly)
	}
	return coopEng
}

// coopEnsureRestored lazily rehydrates a tenant's union register into the
// engine on first touch (the ispoEnsureRestored pattern).
func coopEnsureRestored(ctx context.Context, eng *coop.Engine, tenant string) {
	if eng == nil || eng.Restored(tenant) {
		return
	}
	if err := eng.Restore(ctx, tenant); err != nil {
		// Best-effort: the durable store stays the authority; a restore
		// failure is logged by the persist layer's OnError convention via
		// the caller's audit trail on the next mutation. Fail open to the
		// in-memory state (same as other engines' lazy restore).
		_ = err
	}
}

// coopWriteError maps engine errors onto HTTP statuses.
func coopWriteError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, coop.ErrUnionNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
	case errors.Is(err, coop.ErrUnionSuspended):
		httpsrv.WriteError(w, http.StatusConflict, "UNION_SUSPENDED", err)
	case errors.Is(err, coop.ErrBadWeekStart), errors.Is(err, coop.ErrNoProspects),
		errors.Is(err, coop.ErrUnionNameRequired):
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
	default:
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "COOP_REJECTED", err)
	}
}

// coopAudit mirrors one staff action into the WORM audit chain
// (best-effort; the route effect is the engine transition).
func (d *deps) coopAudit(tenant, actor, action, entityID string, after any) {
	d.audit.Append(audit.Record{
		TenantID: tenant, Actor: actor, Action: action,
		EntityType: "coop_union", EntityID: entityID, After: after,
	})
}

// coopCreateUnion handles POST /api/v1/unions — register a union
// {name, sector?, state?, lga?, admin_name?, admin_phone?} (staff).
func (d *deps) coopCreateUnion(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.coopEngineOrFail(w)
	if eng == nil {
		return
	}
	var in coop.CreateUnionInput
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	coopEnsureRestored(r.Context(), eng, tenant)
	u, err := eng.CreateUnion(tenant, in)
	if err != nil {
		coopWriteError(w, err)
		return
	}
	d.coopAudit(tenant, actorOf(r), "coop.union_created", u.ID, u)
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"union": u})
}

// coopListUnions handles GET /api/v1/unions — the tenant's union register
// with per-union dashboard aggregates (staff).
func (d *deps) coopListUnions(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.coopEngineOrFail(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	coopEnsureRestored(r.Context(), eng, tenant)
	unions := eng.ListUnions(tenant)
	if unions == nil {
		unions = []coop.Union{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"unions":     unions,
		"dashboards": eng.TenantDashboards(tenant),
	})
}

// coopGetUnion handles GET /api/v1/unions/{id} — one union plus its
// roster (staff).
func (d *deps) coopGetUnion(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.coopEngineOrFail(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	coopEnsureRestored(r.Context(), eng, tenant)
	u, err := eng.GetUnion(tenant, r.PathValue("id"))
	if err != nil {
		coopWriteError(w, err)
		return
	}
	members := eng.ListMembers(tenant, u.ID)
	if members == nil {
		members = []coop.Member{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"union": u, "members": members})
}

// coopBulkOnboard handles POST /api/v1/unions/{id}/members:bulk — roster
// a batch of {member_ref, weekly_amount_kobo} prospects. Per-row results
// (ONBOARDED / DUPLICATE / REJECTED with reason); duplicates are
// idempotent skips, unknown/non-consenting refs fail closed via the
// member verifier (staff).
func (d *deps) coopBulkOnboard(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.coopEngineOrFail(w)
	if eng == nil {
		return
	}
	var in struct {
		Prospects []coop.Prospect `json:"prospects"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	unionID := r.PathValue("id")
	coopEnsureRestored(r.Context(), eng, tenant)
	results, err := eng.OnboardMembers(r.Context(), tenant, unionID, in.Prospects)
	if err != nil {
		coopWriteError(w, err)
		return
	}
	summary := map[string]int{coop.OnboardOnboarded: 0, coop.OnboardDuplicate: 0, coop.OnboardRejected: 0}
	for _, res := range results {
		summary[res.Status]++
	}
	d.coopAudit(tenant, actorOf(r), "coop.members_bulk_onboarded", unionID, map[string]any{
		"onboarded": summary[coop.OnboardOnboarded],
		"duplicate": summary[coop.OnboardDuplicate],
		"rejected":  summary[coop.OnboardRejected],
	})
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"results": results, "summary": summary})
}

// coopRunDebits handles POST /api/v1/unions/{id}/debits:run — trigger the
// market-week micro-debit run, body {week_start: "YYYY-MM-DD"} (empty =
// the current week). Idempotent per (union, member, week); a SUSPENDED
// union fails closed 409 (staff).
func (d *deps) coopRunDebits(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.coopEngineOrFail(w)
	if eng == nil {
		return
	}
	var in struct {
		WeekStart string `json:"week_start"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	weekStart := time.Now().UTC()
	if s := strings.TrimSpace(in.WeekStart); s != "" {
		parsed, err := time.Parse("2006-01-02", s)
		if err != nil {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_WEEK_START",
				errors.New("week_start must be YYYY-MM-DD"))
			return
		}
		weekStart = parsed
	}
	tenant := httpsrv.TenantOf(r)
	unionID := r.PathValue("id")
	coopEnsureRestored(r.Context(), eng, tenant)
	sum, err := eng.GenerateWeeklyDebits(r.Context(), tenant, unionID, weekStart)
	if err != nil {
		coopWriteError(w, err)
		return
	}
	d.coopAudit(tenant, actorOf(r), "coop.debits_generated", unionID+"|"+sum.WeekStart, map[string]any{
		"posted": sum.Posted, "failed": sum.Failed, "skipped": sum.Skipped,
		"collected_kobo": int64(sum.CollectedKobo),
	})
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"summary": sum})
}

// coopDashboard handles GET /api/v1/unions/{id}/dashboard — roster mix,
// weekly expectation vs collected, collection rate, plus the recent WORM
// debit-run history (staff).
func (d *deps) coopDashboard(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.coopEngineOrFail(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	unionID := r.PathValue("id")
	coopEnsureRestored(r.Context(), eng, tenant)
	dash, err := eng.Dashboard(tenant, unionID)
	if err != nil {
		coopWriteError(w, err)
		return
	}
	runs := eng.DebitRuns(tenant, unionID, "")
	if len(runs) > 100 {
		runs = runs[:100] // newest-first; cap the payload
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"dashboard": dash, "recent_runs": runs})
}

// coopMine handles GET /api/v1/unions/mine — the authenticated member's
// own union memberships. The candidate member refs come from the verified
// claims (RSAIDs, then subject/actor — the OwnsRSA identity sources);
// unknown linkage fails closed with an empty list, never a guess.
func (d *deps) coopMine(w http.ResponseWriter, r *http.Request) {
	eng := d.coopEngineOrFail(w)
	if eng == nil {
		return
	}
	cl := authn.ClaimsOf(r)
	if cl == nil {
		httpsrv.WriteError(w, http.StatusUnauthorized, "UNAUTHORIZED",
			errors.New("authentication required"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	coopEnsureRestored(r.Context(), eng, tenant)
	candidates := append([]string{}, cl.RSAIDs...)
	candidates = append(candidates, cl.Subject, cl.Actor)
	seen := map[string]bool{}
	type membership struct {
		Union  coop.Union  `json:"union"`
		Member coop.Member `json:"member"`
	}
	out := []membership{}
	for _, ref := range candidates {
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		for _, m := range eng.MembershipsOf(tenant, ref) {
			u, err := eng.GetUnion(tenant, m.UnionID)
			if err != nil {
				continue
			}
			out = append(out, membership{Union: u, Member: m})
		}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"memberships": out})
}

// --- end Wave 33 Track 2: union micropension ---
