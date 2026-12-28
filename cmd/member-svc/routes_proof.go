package main

// # --- Wave 33 Track 3: PROOF OF PENSION ---
// RADICAL-TRANSPARENCY member-verifiable receipts (engine: internal/proof;
// durability: internal/store.ProofRepo, db/migrations/0046_proof_receipts.sql;
// Rust mirror: ledger-core/src/receipt.rs; member UI:
// apps/member-pwa/src/views/VerifyReceipt.tsx; rationale + hash recipe:
// docs/PROOF-OF-PENSION.md).
//
// Every ledger.entry.posted event mints exactly one SHA-256 hash-chained
// receipt per tenant (transparency-log style): any member or auditor can
// recompute a receipt hash from the receipt fields alone and can detect
// silent deletion/insertion by walking the chain.
//
// Routes (the lead registers these handler methods in the central
// apiRoutes table in main.go — the single source of truth for the mux
// and the OpenAPI contract test):
//
//	GET  /api/v1/proof/receipts?member_id=        member (staff or OwnsRSA)
//	POST /api/v1/proof/verify                     member or staff (members
//	                                              scoped to their own entries)
//	GET  /api/v1/proof/allocation?month=YYYY-MM&member_id=
//	                                              member (staff or OwnsRSA)
//	GET  /api/v1/solvency/{fundID}                any authenticated caller
//	                                              (NO member PII; to make it
//	                                              truly PUBLIC the lead adds
//	                                              the path to memberPublicPath
//	                                              in main.go)
//	GET  /api/v1/proof/chain/verify               staff (ops chain audit)
//	POST /api/v1/proof/receipts:backfill          staff (idempotent reconcile)
//
// Auth: member self-service gates on the verified claims via OwnsRSA
// (same convention as instant top-up / autopay); staff via requireStaff.
// The solvency snapshot carries tenant-level aggregates only — no member
// identifiers, no account detail.

import (
	"errors"
	"log"
	"net/http"
	"strings"

	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/proof"
	"github.com/munisp/pfaengine/internal/store"
)

// proofEngine is the package-level receipt engine (house pattern: the
// central apiRoutes table closes over *deps, and wireProof installs the
// engine here — same shape as the other Wave-N route files' package
// vars).
var proofEngine *proof.Engine

// wireProof constructs the proof engine with its durable repo and the
// money-ledger read view, and installs it as the package engine. The
// lead calls it from main() after the store and ledger backend are
// wired. Nil db detaches durability (in-memory chain only; backfill and
// verification still work for the process lifetime).
func (d *deps) wireProof(db *store.DB) {
	eng := proof.New()
	eng.AttachRepo(store.NewProofRepo(db))
	eng.SetBackend(d.moneyLedger())
	proof.OnError = func(err error) {
		log.Printf("member-svc: proof receipt write-through: %v", err)
	}
	proofEngine = eng
}

// proofEngineOrFail returns the wired engine or fails the request closed
// (503 — never a nil dereference, same convention as ispoEngine).
func (d *deps) proofEngineOrFail(w http.ResponseWriter) *proof.Engine {
	eng := proofEngine
	if eng == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "PROOF_UNCONFIGURED",
			errors.New("proof engine not configured"))
		return nil
	}
	// Idempotent per-request wiring of the journal read view (tests build
	// deps directly; Wave 19 primary-routed backend is picked up live).
	eng.SetBackend(d.moneyLedger())
	return eng
}

// proofEventHandler returns the ledger.entry.posted consumer for the
// event bridge. The lead subscribes it in subscribeEvents /
// subscribeKafkaEvents exactly like the onboarding/kyctrig bridges:
//
//	if h, ok := d.proofEventHandler(); ok {
//	    sb.Subscribe(events.TopicLedgerPosted, h)          // in-process bus
//	    consumer.Subscribe(ctx, events.TopicLedgerPosted, "member-svc", h) // kafka
//	}
//
// The handler is idempotent by entry_id, so the direct publish AND the
// Wave 32 outbox relay redelivery mint exactly one receipt.
func (d *deps) proofEventHandler() (func(events.Envelope), bool) {
	eng := proofEngine
	if eng == nil {
		return nil, false
	}
	return eng.HandleLedgerEvent, true
}

// proofMemberGate authorizes member self-service against memberID:
// staff pass; members must own the RSA (OwnsRSA — unknown linkage fails
// closed). Returns false after writing the error.
func proofMemberGate(w http.ResponseWriter, r *http.Request, memberID string) bool {
	cl := authn.ClaimsOf(r)
	if cl == nil {
		httpsrv.WriteError(w, http.StatusUnauthorized, "AUTH_REQUIRED",
			errors.New("bearer token required"))
		return false
	}
	if cl.HasStaffRole() {
		return true
	}
	if memberID == "" || !cl.OwnsRSA(memberID) {
		httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
			errors.New("members may only access their own pension proof"))
		return false
	}
	return true
}

// proofReceipts handles GET /api/v1/proof/receipts?member_id= — the
// member's own hash-chained receipts (entries touching
// member-rsa:{member_id}), in chain order. Members recompute any
// receipt_hash from the fields returned here (docs/PROOF-OF-PENSION.md).
func (d *deps) proofReceipts(w http.ResponseWriter, r *http.Request) {
	memberID := strings.TrimSpace(r.URL.Query().Get("member_id"))
	if !proofMemberGate(w, r, memberID) {
		return
	}
	eng := d.proofEngineOrFail(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	receipts := eng.ReceiptsForAccount(tenant, rsaAccount(memberID))
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"member_id": memberID,
		"receipts":  receipts,
		"chain":     eng.VerifyChain(tenant),
	})
}

// proofVerify handles POST /api/v1/proof/verify {entry_id, receipt_hash}
// — recompute-from-genesis verification of one receipt. Members may
// verify only entries touching their own RSA (the receipt reference
// embeds the member's schedule identifiers, so cross-member reads are
// refused); staff may verify anything.
func (d *deps) proofVerify(w http.ResponseWriter, r *http.Request) {
	cl := authn.ClaimsOf(r)
	if cl == nil {
		httpsrv.WriteError(w, http.StatusUnauthorized, "AUTH_REQUIRED",
			errors.New("bearer token required"))
		return
	}
	var in struct {
		EntryID     string `json:"entry_id"`
		ReceiptHash string `json:"receipt_hash"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	in.EntryID = strings.TrimSpace(in.EntryID)
	if in.EntryID == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("entry_id is required"))
		return
	}
	eng := d.proofEngineOrFail(w)
	if eng == nil {
		return
	}
	tenant := httpsrv.TenantOf(r)
	if !cl.HasStaffRole() {
		// Member scope: the entry must touch one of the member's own RSA
		// accounts (fail closed when the entry or linkage is unknown).
		allowed := false
		for _, acct := range eng.EntryAccounts(tenant, in.EntryID) {
			if id, ok := strings.CutPrefix(acct, "member-rsa:"); ok && cl.OwnsRSA(id) {
				allowed = true
				break
			}
		}
		if !allowed {
			httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
				errors.New("members may only verify receipts for their own RSA"))
			return
		}
	}
	v := eng.Verify(tenant, in.EntryID, strings.TrimSpace(in.ReceiptHash))
	if v.Position < 0 {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND",
			errors.New("no receipt for this entry_id"))
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, v)
}

// proofAllocation handles GET /api/v1/proof/allocation?month=YYYY-MM&member_id=
// — the plain-language monthly allocation breakdown for the member's RSA
// (contributions in, money out, each line labelled recorded vs derived).
func (d *deps) proofAllocation(w http.ResponseWriter, r *http.Request) {
	memberID := strings.TrimSpace(r.URL.Query().Get("member_id"))
	if !proofMemberGate(w, r, memberID) {
		return
	}
	eng := d.proofEngineOrFail(w)
	if eng == nil {
		return
	}
	month := strings.TrimSpace(r.URL.Query().Get("month"))
	if month == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_MONTH",
			errors.New("month query parameter (YYYY-MM) is required"))
		return
	}
	rep, err := eng.Allocation(httpsrv.TenantOf(r), rsaAccount(memberID), month)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_MONTH", err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, rep)
}

// proofSolvency handles GET /api/v1/solvency/{fundID} — the public fund
// solvency snapshot: AUM, month-to-date contributions and payouts, and
// the receipt-chain head (length + hash + validity). It contains NO
// member PII (tenant-level aggregates only), so any authenticated caller
// may read it; making it anonymous is a one-line memberPublicPath entry
// in main.go (see the file header).
func (d *deps) proofSolvency(w http.ResponseWriter, r *http.Request) {
	if authn.ClaimsOf(r) == nil {
		httpsrv.WriteError(w, http.StatusUnauthorized, "AUTH_REQUIRED",
			errors.New("bearer token required"))
		return
	}
	fundID := r.PathValue("fundID")
	if strings.TrimSpace(fundID) == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("fund id is required"))
		return
	}
	eng := d.proofEngineOrFail(w)
	if eng == nil {
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, eng.FundSolvency(httpsrv.TenantOf(r), fundID))
}

// proofChainVerify handles GET /api/v1/proof/chain/verify — the staff/ops
// whole-chain audit: walks the tenant chain from genesis, recomputing
// every hash and checking every prev link.
func (d *deps) proofChainVerify(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.proofEngineOrFail(w)
	if eng == nil {
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, eng.VerifyChain(httpsrv.TenantOf(r)))
}

// proofBackfill handles POST /api/v1/proof/receipts:backfill — walks the
// tenant journal and mints any missing receipt, idempotently (entry_id
// is the end-to-end idempotency key; ON CONFLICT DO NOTHING at the
// durable layer). Reconciles receipts the event path missed (broker
// outage, consumer crash, pre-feature journal).
func (d *deps) proofBackfill(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	eng := d.proofEngineOrFail(w)
	if eng == nil {
		return
	}
	minted, err := eng.Backfill(r.Context(), httpsrv.TenantOf(r))
	if err != nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "BACKFILL_FAILED", err)
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"minted": minted,
		"chain":  eng.VerifyChain(httpsrv.TenantOf(r)),
	})
}
