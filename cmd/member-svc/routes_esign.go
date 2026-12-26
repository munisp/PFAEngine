package main

// Wave 13 (Track A) routes: digital agreement execution (e-sign) for the
// R1 PenCom digitalisation circular (PenCom/INSP/CIR/Surv/2026/927). The
// platform already had electronic document submission (docupload +
// blobstore, server-side SHA-256 at upload); these routes add the missing
// EXECUTION step: OTP-gated signing sessions over a subject
// (member | benefit_claim | onboarding) and a document, executed documents
// frozen with a cryptographic hash into a per-tenant hash-chained freeze
// ledger, and a freeze-evidence verification read. Engine: internal/esign;
// durability: internal/store.ESignRepo (db/migrations/0026_esign.sql).
//
// Auth: session creation for a "member" subject is member self-service
// (Wave-6 OwnsRSA on the subject id, unknown linkage fails closed) OR
// staff; benefit_claim/onboarding subjects are staff-only. Signing and
// reads follow the same rule against the stored session subject.
//
// SIGNING-CONTEXT INTEGRITY NOTE (header stripping): in production the
// api-gateway strips ALL client-supplied identity/forwarding headers
// (X-Forwarded-For, X-Device-Id, X-Actor*) and rewrites them from the
// verified edge connection before proxying — the same hardening applied
// to the X-Actor* identity headers (see internal/authn/claims.go). The
// signer_ip captured here is therefore the EDGE-VERIFIED client IP (the
// gateway-written X-Forwarded-For first hop), never a client-spoofable
// value. In AUTH_DEV_MODE the raw headers are honoured (dev/test bridge,
// same convention as the identity headers).

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/esign"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/liveness"
)

var errESignUnconfigured = errors.New("e-sign engine not configured")

// esignDocumentSource is the esign.DocumentSource adapter over the
// docupload metadata engine + the blob store: it resolves the document's
// object ref, streams the bytes and returns the upload-time SHA-256 so the
// engine can fail closed on divergence (tamper evidence). A nil blob store
// fails closed (same contract as the Gap-7 blob routes).
type esignDocumentSource struct{ d *deps }

func (s esignDocumentSource) Document(ctx context.Context, tenantID, documentID string) ([]byte, string, error) {
	doc, ok := s.d.docupload.Get(tenantID, documentID)
	if !ok {
		return nil, "", esign.ErrDocumentNotFound
	}
	if s.d.blob == nil {
		return nil, "", errBlobUnconfigured()
	}
	rc, err := s.d.blob.Get(ctx, doc.Ref)
	if err != nil {
		return nil, "", err
	}
	defer rc.Close()
	content, err := io.ReadAll(io.LimitReader(rc, maxDocBlobBytes+1))
	if err != nil {
		return nil, "", err
	}
	return content, doc.SHA256, nil
}

// esignOTPSender selects the OTP delivery seam: the templated notify
// service (Wave-10 d.notify, INT-07 — Termii when TERMII_API_KEY is set)
// when wired; the dev-mode mock outbox under AUTH_DEV_MODE; otherwise NIL
// so the engine fails closed (sessions stay PENDING with an explicit
// reason) instead of silently "sending" nothing.
func (d *deps) esignOTPSender() esign.OTPSender {
	if d.notify != nil {
		return esign.NotifyOTPSender{Svc: d.notify}
	}
	if d.devMode {
		return &esign.MockOTPSender{}
	}
	return nil
}

// esignPhoneResolver is the Wave 19 esign.PhoneResolver adapter over the
// member prefs/contact record (internal/prefs PersistentStore): the
// session subject's CURRENT linked phone is the OTP destination. A miss
// is fail-closed in the engine (ErrOTPDestinationUnknown → 422) — a code
// is never dispatched to a stale or wrong number.
type esignPhoneResolver struct{ d *deps }

// PhoneFor resolves the subject's current phone from member prefs.
func (r esignPhoneResolver) PhoneFor(ctx context.Context, tenantID, subjectID string) (string, bool) {
	if r.d.prefs == nil {
		return "", false
	}
	return r.d.prefs.PhoneForMember(ctx, tenantID, subjectID)
}

// esignAuthorize maps the session subject onto the platform auth model:
// member subjects are self-service (OwnsRSA) or staff; benefit_claim and
// onboarding subjects are staff-only.
func esignAuthorize(w http.ResponseWriter, r *http.Request, st esign.SubjectType, subjectID string) bool {
	cl := authn.ClaimsOf(r)
	if cl.HasStaffRole() {
		return true
	}
	if st == esign.SubjectMember && cl.OwnsRSA(subjectID) {
		return true
	}
	httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
		errors.New("staff role or the signing member's own RSA required"))
	return false
}

// esignClientIP returns the client IP for the signing context. In
// production the api-gateway strips client-supplied forwarding headers and
// writes the edge-verified address into X-Forwarded-For; direct
// (dev/AUTH_DEV_MODE) deployments fall back to the connection RemoteAddr.
func esignClientIP(r *http.Request) string {
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		if first, _, _ := strings.Cut(xff, ","); strings.TrimSpace(first) != "" {
			return strings.TrimSpace(first)
		}
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

// esignCreateSession handles POST /api/v1/esign/sessions — open an
// OTP-gated signing session over {subject_type, subject_id, document_id}.
// The agreement hash is derived from the document bytes (fail-closed on
// tamper evidence); without an OTP sender the session is created PENDING
// with an explicit fail-closed reason (visible in the 201 body).
func (d *deps) esignCreateSession(w http.ResponseWriter, r *http.Request) {
	if d.esign == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "ESIGN_UNCONFIGURED", errESignUnconfigured)
		return
	}
	var in struct {
		SubjectType string `json:"subject_type"`
		SubjectID   string `json:"subject_id"`
		DocumentID  string `json:"document_id"`
		Phone       string `json:"phone"` // optional explicit OTP destination (wins over prefs)
		// RequireLiveness (Wave 20) marks this a high-assurance ceremony:
		// signing then demands a liveness pairing ticket bound to the
		// session (action_type "esign", action_ref = session id).
		RequireLiveness bool `json:"require_liveness"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	st := esign.SubjectType(strings.ToLower(strings.TrimSpace(in.SubjectType)))
	if in.SubjectID == "" || in.DocumentID == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("subject_id and document_id are required"))
		return
	}
	if !esignAuthorize(w, r, st, in.SubjectID) {
		return
	}
	s, err := d.esign.NewSession(r.Context(), esign.NewSessionInput{
		TenantID: httpsrv.TenantOf(r), SubjectType: st,
		SubjectID: in.SubjectID, DocumentID: in.DocumentID,
		Actor: actorOf(r), Phone: strings.TrimSpace(in.Phone),
		RequireLiveness: in.RequireLiveness,
	})
	if err != nil {
		switch {
		case errors.Is(err, esign.ErrDocumentNotFound):
			httpsrv.WriteError(w, http.StatusNotFound, "DOC_NOT_FOUND", err)
		case errors.Is(err, esign.ErrDocumentHashMismatch):
			httpsrv.WriteError(w, http.StatusConflict, "DOC_TAMPERED", err)
		case errors.Is(err, esign.ErrNoDocumentSource):
			httpsrv.WriteError(w, http.StatusServiceUnavailable, "DOCSOURCE_UNCONFIGURED", err)
		case errors.Is(err, esign.ErrOTPDestinationUnknown):
			httpsrv.WriteError(w, http.StatusUnprocessableEntity, "OTP_DESTINATION_UNKNOWN", err)
		case strings.Contains(err.Error(), "otp dispatch"):
			httpsrv.WriteError(w, http.StatusBadGateway, "OTP_DISPATCH_FAILED", err)
		default:
			httpsrv.WriteError(w, http.StatusUnprocessableEntity, "ESIGN_REJECTED", err)
		}
		return
	}
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{"session": s})
}

// esignSignSession handles POST /api/v1/esign/sessions/{id}/sign — verify
// the one-time code and execute the agreement. The signing context (edge-
// verified IP, X-Device-Id, User-Agent, timestamp) is captured into the
// session, the freeze row and the WORM audit record.
func (d *deps) esignSignSession(w http.ResponseWriter, r *http.Request) {
	if d.esign == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "ESIGN_UNCONFIGURED", errESignUnconfigured)
		return
	}
	tenant := httpsrv.TenantOf(r)
	id := r.PathValue("id")
	s, ok := d.esign.Get(tenant, id)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND",
			errors.New("unknown esign session"))
		return
	}
	if !esignAuthorize(w, r, s.SubjectType, s.SubjectID) {
		return
	}
	var in struct {
		OTP string `json:"otp"`
		// LivenessTicket (Wave 20): mandatory when the session was created
		// with require_liveness — a single-use pairing ticket bound to
		// action_type "esign", action_ref = this session id.
		LivenessTicket string `json:"liveness_ticket,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	// Wave 20 pairing gate: a liveness-paired ceremony cannot execute on
	// OTP alone — the ticket proves the signer passed a live challenge FOR
	// this session (fail-closed 403 LIVENESS_PAIRING_REQUIRED).
	if s.RequireLiveness {
		if !d.requireLivenessPairing(w, r, liveness.ActionTypeESign, s.ID, in.LivenessTicket) {
			return
		}
	}
	signed, freeze, err := d.esign.Sign(r.Context(), esign.SignInput{
		TenantID: tenant, SessionID: id, OTP: strings.TrimSpace(in.OTP),
		Signer:    actorOf(r),
		IP:        esignClientIP(r),
		DeviceID:  strings.TrimSpace(r.Header.Get("X-Device-Id")),
		UserAgent: r.UserAgent(),
	})
	if err != nil {
		switch {
		case errors.Is(err, esign.ErrNotFound):
			httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
		case errors.Is(err, esign.ErrSessionNotPending):
			httpsrv.WriteError(w, http.StatusConflict, "SESSION_NOT_PENDING", err)
		case errors.Is(err, esign.ErrOTPNotIssued):
			httpsrv.WriteError(w, http.StatusServiceUnavailable, "OTP_NOT_ISSUED", err)
		case errors.Is(err, esign.ErrOTPExpired):
			httpsrv.WriteError(w, http.StatusGone, "OTP_EXPIRED", err)
		case errors.Is(err, esign.ErrOTPInvalid):
			httpsrv.WriteError(w, http.StatusUnprocessableEntity, "OTP_INVALID", err)
		case errors.Is(err, esign.ErrDocumentFrozen):
			httpsrv.WriteError(w, http.StatusConflict, "DOCUMENT_FROZEN", err)
		default:
			httpsrv.WriteError(w, http.StatusUnprocessableEntity, "ESIGN_REJECTED", err)
		}
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"session": signed, "freeze": freeze})
}

// esignGetSession handles GET /api/v1/esign/sessions/{id} — the session
// state for the signing member (self-service) or staff. The OTP code hash
// is never serialized (esign.Session json contract).
func (d *deps) esignGetSession(w http.ResponseWriter, r *http.Request) {
	if d.esign == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "ESIGN_UNCONFIGURED", errESignUnconfigured)
		return
	}
	s, ok := d.esign.Get(httpsrv.TenantOf(r), r.PathValue("id"))
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND",
			errors.New("unknown esign session"))
		return
	}
	if !esignAuthorize(w, r, s.SubjectType, s.SubjectID) {
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"session": s})
}

// esignFreezeEvidence handles GET /api/v1/documents/{id}/freeze-evidence —
// the executed-document hash evidence: frozen flag, executed hash,
// per-tenant freeze-chain integrity (chain_ok=false is tamper evidence)
// and the signing-session summary. Staff, or the document's owning member
// (docupload owner or the member subject of the signing session).
func (d *deps) esignFreezeEvidence(w http.ResponseWriter, r *http.Request) {
	if d.esign == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "ESIGN_UNCONFIGURED", errESignUnconfigured)
		return
	}
	tenant := httpsrv.TenantOf(r)
	docID := r.PathValue("id")
	ev := d.esign.Verify(tenant, docID)
	if !authn.ClaimsOf(r).HasStaffRole() {
		// Member path: the document owner (docupload metadata) or the
		// member subject of the signing session — unknown linkage fails
		// closed (Wave-6 convention).
		ownerOK := false
		if doc, ok := d.docupload.Get(tenant, docID); ok && authn.ClaimsOf(r).OwnsRSA(doc.MemberID) {
			ownerOK = true
		}
		if !ownerOK && ev.Session != nil && ev.Session.SubjectType == esign.SubjectMember &&
			authn.ClaimsOf(r).OwnsRSA(ev.Session.SubjectID) {
			ownerOK = true
		}
		if !ownerOK {
			httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
				errors.New("staff role or the document owner's own RSA required"))
			return
		}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{"evidence": ev})
}
