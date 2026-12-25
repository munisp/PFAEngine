package main

// Wave 13 (Track C, R3): PenCas delegated functions — staff routes for
// PenCom's PenCas platform (live 1 Dec 2026): EMPLOYER CODE GENERATION
// delegated to PFAs, plus the MULTIPLE-PIN and MANUAL-NIN resolution
// workflows. The client (internal/pencomrails.PenCasClient) is
// ASSUMED-SPEC and fail-closed: absent PENCAS_URL/PENCAS_KEY these routes
// answer 503 RAIL_UNCONFIGURED like the other PenCom rails (rails.go),
// never a mock success. Every invocation mirrors the rail receipt into
// the WORM audit chain.

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/pencomrails"
)

var errPenCasUnconfigured = errors.New("pencas (set PENCAS_URL/PENCAS_KEY)")

// penCasReady guards the PenCas routes fail-closed.
func (d *deps) penCasReady(w http.ResponseWriter) bool {
	if d.pencas == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "RAIL_UNCONFIGURED", errPenCasUnconfigured)
		return false
	}
	return true
}

// penCasAudit mirrors one PenCas receipt into the WORM audit chain.
func (d *deps) penCasAudit(r *http.Request, action, ref string, rec pencomrails.PenCasReceipt) {
	d.audit.Append(audit.Record{
		TenantID: httpsrv.TenantOf(r), Actor: actorOf(r), Action: action,
		EntityType: "pencas_receipt", EntityID: rec.ReceiptID,
		After: map[string]any{
			"operation": rec.Operation, "ref": ref,
			"receipt_id": rec.ReceiptID, "status": rec.Status,
			"record_count": rec.RecordCount, "received_at": rec.ReceivedAt,
		},
	})
}

// penCasEmployerCode handles POST /api/v1/pencom/pencas/employer-code —
// the PenCas delegated employer-code generation (idempotent by employer
// reference). Body: {employer_id, name, rc_number}; employer_id is the
// internal employer reference and the idempotency key.
func (d *deps) penCasEmployerCode(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) || !d.penCasReady(w) {
		return
	}
	var in struct {
		EmployerID string `json:"employer_id"`
		Name       string `json:"name"`
		RCNumber   string `json:"rc_number"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	ref := strings.TrimSpace(in.EmployerID)
	rec, err := d.pencas.GenerateEmployerCode(r.Context(), ref, pencomrails.EmployerCodeRequest{
		EmployerRef: ref, Name: in.Name, RCNumber: in.RCNumber,
	})
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadGateway, "RAIL_ERROR", err)
		return
	}
	d.penCasAudit(r, "pencas.employer_code_generated", ref, rec)
	httpsrv.WriteJSON(w, http.StatusOK, rec)
}

// penCasResolveMultiplePIN handles POST
// /api/v1/pencom/pencas/resolve-multiple-pin — one person holding several
// RSA PINs is resolved to a single PIN by PenCas. Body: {ref, person_ref,
// pins: [...]} (at least two PINs).
func (d *deps) penCasResolveMultiplePIN(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) || !d.penCasReady(w) {
		return
	}
	var in struct {
		Ref       string   `json:"ref"`
		PersonRef string   `json:"person_ref"`
		PINs      []string `json:"pins"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	ref := strings.TrimSpace(in.Ref)
	if ref == "" {
		ref = "mpin-" + time.Now().UTC().Format("20060102150405")
	}
	rec, err := d.pencas.ResolveMultiplePIN(r.Context(), ref, in.PersonRef, in.PINs)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadGateway, "RAIL_ERROR", err)
		return
	}
	d.penCasAudit(r, "pencas.multiple_pin_resolution", ref, rec)
	httpsrv.WriteJSON(w, http.StatusOK, rec)
}

// penCasResolveManualNIN handles POST
// /api/v1/pencom/pencas/resolve-manual-nin — a member whose NIN could not
// be verified through the automated channel is resolved manually with
// mandatory supporting evidence references. Body: {ref, nin,
// evidence_refs: [...]}.
func (d *deps) penCasResolveManualNIN(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) || !d.penCasReady(w) {
		return
	}
	var in struct {
		Ref          string   `json:"ref"`
		NIN          string   `json:"nin"`
		EvidenceRefs []string `json:"evidence_refs"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	ref := strings.TrimSpace(in.Ref)
	if ref == "" {
		ref = "mnin-" + time.Now().UTC().Format("20060102150405")
	}
	rec, err := d.pencas.ResolveManualNIN(r.Context(), ref, in.NIN, in.EvidenceRefs)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadGateway, "RAIL_ERROR", err)
		return
	}
	d.penCasAudit(r, "pencas.manual_nin_resolution", ref, rec)
	httpsrv.WriteJSON(w, http.StatusOK, rec)
}
