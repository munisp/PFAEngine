package main

// Wave 20 pairing rollout: liveness action-pairing on the nominee
// (succession) mutation. Nominee changes are ALWAYS paired regardless of
// amount — a nomination silently redirects every future death-benefit
// payout, an identity-level change with no meaningful kobo threshold.
// Covers the challenge->verify->mutation happy path, missing/reused/
// wrong-action tickets, the fail-closed unset-key path, and the unpaired
// read surface.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/liveness"
	"github.com/munisp/pfaengine/internal/succession"
)

// withSuccession wires the nominee engine (newTestDeps leaves it nil).
func withSuccession(d *deps) { d.succession = succession.NewEngine(365 * 24 * time.Hour) }

// nominateBody is a valid two-nominee nomination (shares total 10000 bps).
const nominateBody = `{"name":"Ada Next","relationship":"spouse","phone":"+2348000000001","share_bps":6000}`

func nominationPayload(memberID, ticket string) string {
	body := fmt.Sprintf(`{"member_id":%q,"beneficiaries":[%s,{"name":"Obi Kin","relationship":"child","phone":"+2348000000002","share_bps":4000}]}`,
		memberID, nominateBody)
	if ticket != "" {
		body = strings.TrimSuffix(body, "}") + `,"liveness_ticket":` + fmt.Sprintf("%q", ticket) + `}`
	}
	return body
}

func TestNomineePairingHappyPath(t *testing.T) {
	d := newTestDeps()
	withPairing(t, d)
	withSuccession(d)
	h := d.handler()
	tenant := fmt.Sprintf("pair-nom-%d", time.Now().UnixNano())
	memberID := "rsa-nom-1"

	// Missing ticket -> 403 LIVENESS_PAIRING_REQUIRED (always paired).
	rr := doRole(t, h, http.MethodPost, "/api/v1/succession/nominations", tenant, "STAFF",
		nominationPayload(memberID, ""))
	assertCode(t, rr, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED")

	// Ticket bound to a DIFFERENT member (action_ref mismatch) -> 403.
	wrong := pairingTicket(t, h, tenant, "tester", "STAFF", liveness.ActionTypeNomineeUpdate, "rsa-nom-other")
	rr = doRole(t, h, http.MethodPost, "/api/v1/succession/nominations", tenant, "STAFF",
		nominationPayload(memberID, wrong))
	assertCode(t, rr, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED")

	// Ticket bound to THIS member's nominee change -> 201.
	ticket := pairingTicket(t, h, tenant, "tester", "STAFF", liveness.ActionTypeNomineeUpdate, memberID)
	rr = doRole(t, h, http.MethodPost, "/api/v1/succession/nominations", tenant, "STAFF",
		nominationPayload(memberID, ticket))
	if rr.Code != http.StatusCreated {
		t.Fatalf("paired nomination = %d: %s", rr.Code, rr.Body.String())
	}

	// Replay of the consumed ticket -> 403 (single-use).
	rr = doRole(t, h, http.MethodPost, "/api/v1/succession/nominations", tenant, "STAFF",
		nominationPayload(memberID, ticket))
	assertCode(t, rr, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED")

	// Reads are NOT paired: current nomination + due list need no ticket.
	rr = doRole(t, h, http.MethodGet, "/api/v1/succession/nominations?member_id="+memberID, tenant, "STAFF", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("unpaired read = %d: %s", rr.Code, rr.Body.String())
	}
	rr = doRole(t, h, http.MethodGet, "/api/v1/succession/due", tenant, "STAFF", "")
	if rr.Code != http.StatusOK {
		t.Fatalf("unpaired due read = %d: %s", rr.Code, rr.Body.String())
	}

	// Audit: verified + rejected entries, never the ticket material.
	var sawVerified, sawRejected bool
	for _, ev := range d.audit.Events() {
		sawVerified = sawVerified || ev.Action == "liveness.pairing.verified"
		sawRejected = sawRejected || ev.Action == "liveness.pairing.rejected"
		if strings.Contains(string(ev.After), ticket) {
			t.Fatal("pairing ticket material leaked into the audit chain")
		}
	}
	if !sawVerified || !sawRejected {
		t.Fatal("expected liveness.pairing.verified and liveness.pairing.rejected audit events")
	}
}

func TestNomineePairingUnsetKeyFailsClosed(t *testing.T) {
	d := newTestDeps()
	d.liveness = liveness.New(0.60)
	d.livenessPairing = liveness.NewPairing(nil, 0) // LIVENESS_PAIRING_KEY unset
	withSuccession(d)
	h := d.handler()
	tenant := fmt.Sprintf("pair-nom-nokey-%d", time.Now().UnixNano())

	rr := doRole(t, h, http.MethodPost, "/api/v1/succession/nominations", tenant, "STAFF",
		nominationPayload("rsa-nom-2", "plt1.x.0.y"))
	assertCode(t, rr, http.StatusServiceUnavailable, "LIVENESS_PAIRING_UNCONFIGURED")
}

func TestNomineePairingUpdateAlsoPaired(t *testing.T) {
	d := newTestDeps()
	withPairing(t, d)
	withSuccession(d)
	h := d.handler()
	tenant := fmt.Sprintf("pair-nom-upd-%d", time.Now().UnixNano())
	memberID := "rsa-nom-3"

	// Create v1 with a paired ticket.
	ticket := pairingTicket(t, h, tenant, "tester", "STAFF", liveness.ActionTypeNomineeUpdate, memberID)
	rr := doRole(t, h, http.MethodPost, "/api/v1/succession/nominations", tenant, "STAFF",
		nominationPayload(memberID, ticket))
	if rr.Code != http.StatusCreated {
		t.Fatalf("create = %d: %s", rr.Code, rr.Body.String())
	}

	// An UPDATE (replacement nomination) without a fresh ticket -> 403.
	rr = doRole(t, h, http.MethodPost, "/api/v1/succession/nominations", tenant, "STAFF",
		nominationPayload(memberID, ""))
	assertCode(t, rr, http.StatusForbidden, "LIVENESS_PAIRING_REQUIRED")

	// ... and with a fresh paired ticket -> 201 v2.
	ticket2 := pairingTicket(t, h, tenant, "tester", "STAFF", liveness.ActionTypeNomineeUpdate, memberID)
	rr = doRole(t, h, http.MethodPost, "/api/v1/succession/nominations", tenant, "STAFF",
		nominationPayload(memberID, ticket2))
	if rr.Code != http.StatusCreated {
		t.Fatalf("update = %d: %s", rr.Code, rr.Body.String())
	}
	var n struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &n); err != nil {
		t.Fatal(err)
	}
	if n.Version != 2 {
		t.Fatalf("update version = %d, want 2", n.Version)
	}
}
