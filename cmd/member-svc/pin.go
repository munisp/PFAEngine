package main

// PenCom RSA PIN acknowledgement (INT-01, FR-107): PenCom processes the PIN
// issuance request out-of-band; staff record the outcome here. The route is
// staff-gated and idempotent — repeating the same acknowledgement is a
// no-op, a conflicting PIN is rejected (member.ErrDuplicatePIN /
// member.ErrPINAlreadyIssued), and a FAILED outcome carries a mandatory
// reason. The {id} path parameter accepts either the RSA ID or the
// member/person ID (resolved via the registry).

import (
	"errors"
	"net/http"
	"strings"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/member"
)

// ackMemberPIN handles POST /api/v1/members/{id}/pin/ack.
func (d *deps) ackMemberPIN(w http.ResponseWriter, r *http.Request) {
	// Staff-gated: the PenCom acknowledgement is a back-office action.
	if !authn.ClaimsOf(r).HasStaffRole() {
		httpsrv.WriteError(w, http.StatusForbidden, "STAFF_REQUIRED",
			errors.New("authenticated staff identity required"))
		return
	}
	id := r.PathValue("id")
	tenant := httpsrv.TenantOf(r)
	rsa, ok := d.members.GetRSA(id)
	if !ok {
		rsa, ok = d.members.RSAByPerson(id)
	}
	if !ok || rsa.TenantID != tenant {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND",
			errors.New("RSA not found for member"))
		return
	}
	var in struct {
		PIN    string `json:"pin"`
		Status string `json:"status"` // ISSUED (default) | FAILED
		Reason string `json:"reason"` // mandatory for FAILED
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	status := strings.ToUpper(strings.TrimSpace(in.Status))
	if status == "" {
		status = string(member.PINIssued)
	}
	actor := authn.ActorOf(r)
	var err error
	switch status {
	case string(member.PINIssued):
		if strings.TrimSpace(in.PIN) == "" {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
				errors.New("pin is required for an ISSUED acknowledgement"))
			return
		}
		err = d.members.AckPIN(rsa.ID, strings.TrimSpace(in.PIN))
	case string(member.PINFailed):
		err = d.members.FailPIN(rsa.ID, strings.TrimSpace(in.Reason))
	default:
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("status must be ISSUED or FAILED"))
		return
	}
	switch {
	case err == nil:
	case errors.Is(err, member.ErrNotFound):
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
		return
	case errors.Is(err, member.ErrDuplicatePIN), errors.Is(err, member.ErrPINAlreadyIssued):
		httpsrv.WriteError(w, http.StatusConflict, "PIN_CONFLICT", err)
		return
	case errors.Is(err, member.ErrReasonRequired):
		httpsrv.WriteError(w, http.StatusBadRequest, "REASON_REQUIRED", err)
		return
	default:
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "PIN_ACK_FAILED", err)
		return
	}
	out, _ := d.members.GetRSA(rsa.ID)
	d.audit.Append(audit.Record{TenantID: tenant, Actor: actor,
		Action: "member.pin.ack", EntityType: "rsa", EntityID: rsa.ID,
		After: map[string]any{"pin_status": string(out.PINStatus), "reason": out.PINFailReason}})
	httpsrv.WriteJSON(w, http.StatusOK, out)
}
