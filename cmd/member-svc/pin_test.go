package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/member"
)

// doStaff is doActor plus a back-office role (OPS) on the dev-mode header
// bridge, satisfying the HasStaffRole gate.
func doStaff(t *testing.T, h http.Handler, method, path, tenant, actor, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if tenant != "" {
		req.Header.Set(httpsrv.TenantHeader, tenant)
	}
	req.Header.Set("X-Actor", actor)
	req.Header.Set("X-Actor-Role", "OPS")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

// seedRSA registers a person and opens their RSA directly in the registry
// (the member-svc HTTP surface has no RSA-open route; cmd/member owns that).
func seedRSA(t *testing.T, d *deps, tenant string) (*member.Person, *member.RSA) {
	t.Helper()
	p := d.members.CreatePerson(tenant, "PIN Holder", "1985-05-05", "+2348000000077", "pin@example.com")
	rsa, err := d.members.OpenRSA(tenant, p.ID, "FUND1", "SCHEME1", true)
	if err != nil {
		t.Fatal(err)
	}
	return p, rsa
}

// TestMemberPINAck covers the staff-gated PenCom PIN acknowledgement route:
// ISSUED transition, idempotent replay, duplicate-PIN rejection, FAILED
// with mandatory reason, and person-ID resolution.
func TestMemberPINAck(t *testing.T) {
	d := newTestDeps()
	h := d.handler()
	p, rsa := seedRSA(t, d, "t1")

	// Staff gate: a caller without a back-office role is rejected.
	rr := doActor(t, h, http.MethodPost, "/api/v1/members/"+rsa.ID+"/pin/ack", "t1", "member-self", `{"pin":"PEN100001"}`)
	if rr.Code != 403 {
		t.Fatalf("ungated ack = %d, want 403", rr.Code)
	}

	// ISSUED (resolving via the person ID).
	rr = doStaff(t, h, http.MethodPost, "/api/v1/members/"+p.ID+"/pin/ack", "t1", "ops-1", `{"pin":"PEN100001"}`)
	if rr.Code != 200 {
		t.Fatalf("ack = %d: %s", rr.Code, rr.Body.String())
	}
	var out member.RSA
	mustJSON(t, rr, &out)
	if out.PINStatus != member.PINIssued || out.PIN != "PEN100001" {
		t.Fatalf("after ack: %+v", out)
	}

	// Idempotent replay with the same PIN.
	rr = doStaff(t, h, http.MethodPost, "/api/v1/members/"+rsa.ID+"/pin/ack", "t1", "ops-1", `{"pin":"PEN100001","status":"ISSUED"}`)
	if rr.Code != 200 {
		t.Fatalf("replay = %d: %s", rr.Code, rr.Body.String())
	}
	// A conflicting PIN on the same RSA is rejected.
	rr = doStaff(t, h, http.MethodPost, "/api/v1/members/"+rsa.ID+"/pin/ack", "t1", "ops-1", `{"pin":"PEN999999"}`)
	if rr.Code != 409 {
		t.Fatalf("conflicting pin = %d, want 409", rr.Code)
	}
	// A PIN registered to another RSA is rejected.
	_, rsa2 := seedRSA(t, d, "t1")
	rr = doStaff(t, h, http.MethodPost, "/api/v1/members/"+rsa2.ID+"/pin/ack", "t1", "ops-1", `{"pin":"PEN100001"}`)
	if rr.Code != 409 {
		t.Fatalf("duplicate pin = %d, want 409", rr.Code)
	}
	// FAILED requires a reason.
	rr = doStaff(t, h, http.MethodPost, "/api/v1/members/"+rsa2.ID+"/pin/ack", "t1", "ops-1", `{"status":"FAILED"}`)
	if rr.Code != 400 {
		t.Fatalf("fail without reason = %d, want 400", rr.Code)
	}
	rr = doStaff(t, h, http.MethodPost, "/api/v1/members/"+rsa2.ID+"/pin/ack", "t1", "ops-1", `{"status":"FAILED","reason":"duplicate biometrics at PenCom"}`)
	if rr.Code != 200 {
		t.Fatalf("fail = %d: %s", rr.Code, rr.Body.String())
	}
	mustJSON(t, rr, &out)
	if out.PINStatus != member.PINFailed || out.PINFailReason == "" {
		t.Fatalf("after fail: %+v", out)
	}
	// An issued PIN can never fail.
	rr = doStaff(t, h, http.MethodPost, "/api/v1/members/"+rsa.ID+"/pin/ack", "t1", "ops-1", `{"status":"FAILED","reason":"late failure"}`)
	if rr.Code != 409 {
		t.Fatalf("fail after issue = %d, want 409", rr.Code)
	}
	// Tenant scoping: another tenant must not resolve the RSA.
	rr = doStaff(t, h, http.MethodPost, "/api/v1/members/"+rsa.ID+"/pin/ack", "t2", "ops-1", `{"pin":"PEN200002"}`)
	if rr.Code != 404 {
		t.Fatalf("cross-tenant ack = %d, want 404", rr.Code)
	}
	// Unknown member/RSA.
	rr = doStaff(t, h, http.MethodPost, "/api/v1/members/rsa-999/pin/ack", "t1", "ops-1", `{"pin":"PEN200002"}`)
	if rr.Code != 404 {
		t.Fatalf("unknown rsa = %d, want 404", rr.Code)
	}
}
