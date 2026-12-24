package main

// projection.go — G8: member-facing programmed-withdrawal sustainability
// simulator (GET /api/v1/members/{id}/retirement-projection).
//
// The engine lives in internal/advisory (integer kobo, deterministic);
// this handler resolves the member's current RSA balance from the ledger
// and their age from the registry DOB, applies the documented Nigerian
// default assumptions (env-overridable), and returns the sustainable
// monthly pension with the full year-by-year projection.
//
// Auth: member self-service — staff, or the member reading their OWN
// record (Wave-6 OwnsRSA pattern; unknown linkage fails closed).
//
// Assumption env overrides (defaults documented in internal/advisory):
//
//	PROJECTION_REAL_RETURN_BPS      default 200  (2% real, Fund II long-run)
//	PROJECTION_INFLATION_BPS        default 1500 (15% CPI planning)
//	PROJECTION_LIFE_EXPECTANCY_AGE  default 75   (drawdown horizon anchor)

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/munisp/pfaengine/internal/advisory"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/money"
)

// memberSelfRead gates a member-scoped route: staff pass; a non-staff
// caller must be entitled to self-service against this member/RSA id via
// the login-resolved rsa_ids claim (Wave-6 OwnsRSA; unknown linkage fails
// closed).
func memberSelfRead(w http.ResponseWriter, r *http.Request, memberID string) bool {
	if cl := authn.ClaimsOf(r); cl != nil && !cl.HasStaffRole() {
		if !cl.OwnsRSA(memberID) {
			httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
				errors.New("members may only read their own record"))
			return false
		}
	}
	return true
}

// projectionIntEnv reads a positive integer env override, falling back to
// def when unset or invalid (invalid values are ignored, never fatal —
// documented defaults keep the simulator deterministic).
func projectionIntEnv(key string, def int64) int64 {
	if v := httpsrv.Getenv(key, ""); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// ageFromDOB computes the member's integer age at now from a YYYY-MM-DD
// date of birth (the registry's stored format).
func ageFromDOB(dob string, now time.Time) (int, error) {
	b, err := time.Parse("2006-01-02", dob)
	if err != nil {
		return 0, err
	}
	age := now.Year() - b.Year()
	if now.YearDay() < b.YearDay() {
		age--
	}
	return age, nil
}

// retirementProjection handles
// GET /api/v1/members/{id}/retirement-projection?monthly_contrib_kobo=N&years=M
// — the sustainable monthly pension under the programmed-withdrawal
// assumptions (G8).
func (d *deps) retirementProjection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, ok := d.members.Person(id)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	if !memberSelfRead(w, r, id) {
		return
	}
	q := r.URL.Query()
	years, err := strconv.Atoi(q.Get("years"))
	if err != nil || years <= 0 {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_YEARS",
			errors.New("years query parameter is required and must be a positive integer (years to retirement)"))
		return
	}
	var monthly money.Kobo
	if s := q.Get("monthly_contrib_kobo"); s != "" {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || n < 0 {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_AMOUNT",
				errors.New("monthly_contrib_kobo must be a non-negative integer (kobo)"))
			return
		}
		monthly = money.Kobo(n)
	}
	age, err := ageFromDOB(p.DOB, time.Now().UTC())
	if err != nil {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "BAD_DOB",
			errors.New("member date of birth missing or not YYYY-MM-DD; projection requires the member's age"))
		return
	}
	realBps := projectionIntEnv("PROJECTION_REAL_RETURN_BPS", advisory.DefaultRealReturnBps)
	inflBps := projectionIntEnv("PROJECTION_INFLATION_BPS", advisory.DefaultInflationBps)
	lifeExpAge := int(projectionIntEnv("PROJECTION_LIFE_EXPECTANCY_AGE", int64(advisory.LifeExpectancyAge)))
	balance := d.ledger.Balance(rsaAccount(id))
	sim, err := advisory.SimulateWithdrawal(balance, monthly, years, age, realBps, inflBps, lifeExpAge)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_INPUT", err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, sim)
}
