package main

import (
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/httpsrv"
)

// openMemberRSA opens a member's retirement savings account in a fund
// (FR-107). Staff only. The member's NIN is checked again against the
// identity provider here — the caller can never just assert that KYC
// passed — and a NIN already bound to a different member is refused.
// Opening is idempotent: a member who already has an account gets it back.
func (d *deps) openMemberRSA(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	id := r.PathValue("id")
	p, ok := d.members.Person(id)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	if rsa, ok := d.members.RSAByPerson(id); ok {
		httpsrv.WriteJSON(w, http.StatusOK, rsa)
		return
	}
	var in struct {
		FundID   string `json:"fund_id"`
		SchemeID string `json:"scheme_id"`
		NIN      string `json:"nin"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	in.FundID = strings.TrimSpace(in.FundID)
	if _, known := standardFundNames[in.FundID]; !known {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("fund_id must be one of FUND_I to FUND_VI"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	_, dupOf, err := d.kyc.VerifyNIN(tenant, id, strings.TrimSpace(in.NIN), p.FullName, p.DOB)
	if err != nil {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "KYC_FAILED", err)
		return
	}
	if dupOf != "" && dupOf != id {
		httpsrv.WriteError(w, http.StatusConflict, "DUPLICATE_IDENTITY", errors.New("this NIN belongs to another member"))
		return
	}
	rsa, err := d.members.OpenRSA(tenant, id, in.FundID, in.SchemeID, true)
	if err != nil {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "RSA_OPEN_FAILED", err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "rsa.opened", EntityType: "rsa", EntityID: rsa.ID, After: rsa})
	httpsrv.WriteJSON(w, http.StatusCreated, rsa)
}

// listMembers handles GET /api/v1/members (staff only): the tenant's
// members, newest first, with the fund their account is in.
func (d *deps) listMembers(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	type row struct {
		ID        string    `json:"id"`
		FullName  string    `json:"full_name"`
		Phone     string    `json:"phone"`
		CreatedAt time.Time `json:"created_at"`
		FundID    string    `json:"fund_id,omitempty"`
		FundName  string    `json:"fund_name,omitempty"`
		PIN       string    `json:"pin,omitempty"`
	}
	ps := d.members.ListPersons(httpsrv.TenantOf(r))
	out := make([]row, 0, len(ps))
	for _, p := range ps {
		x := row{ID: p.ID, FullName: p.FullName, Phone: p.Phone, CreatedAt: p.CreatedAt}
		if rsa, ok := d.members.RSAByPerson(p.ID); ok {
			x.FundID, x.FundName, x.PIN = rsa.FundID, fundName(rsa.FundID), rsa.PIN
		}
		out = append(out, x)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"members": out})
}
