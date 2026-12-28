package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type fakeLogins struct{ made map[string]string }

func (f *fakeLogins) CreateMemberLogin(_ context.Context, tenant, id, pw string) error {
	if _, ok := f.made[id]; ok {
		return errLoginExists
	}
	f.made[id] = tenant
	return nil
}

func signupReq(t *testing.T, h http.Handler, body, ip string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/signup", strings.NewReader(body))
	req.Header.Set("X-Forwarded-For", ip)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

const goodSignup = `{"full_name":"Amaka Obi","dob":"1994-03-02","phone":"08030000001","nin":"%s","password":"long-enough-1","consent":true}`

func TestSignupCreatesMemberAccountAndLogin(t *testing.T) {
	d := newTestDeps()
	fl := &fakeLogins{made: map[string]string{}}
	d.logins = fl
	h := d.handler()
	rr := signupReq(t, h, strings.Replace(goodSignup, "%s", "70000000001", 1), "1.1.1.1")
	if rr.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", rr.Code, rr.Body)
	}
	var out map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	id, _ := out["member_id"].(string)
	if id == "" || out["fund_id"] != "FUND_II" || fl.made[id] != "t1" {
		t.Fatalf("unexpected result %v / %v", out, fl.made)
	}
	if _, ok := d.members.RSAByPerson(id); !ok {
		t.Fatal("pension account not opened")
	}
	// The same NIN again is refused before anything is created.
	rr = signupReq(t, h, strings.Replace(goodSignup, "%s", "70000000001", 1), "1.1.1.2")
	if rr.Code != http.StatusConflict {
		t.Fatalf("duplicate NIN: status %d", rr.Code)
	}
}

func TestSignupRejectsBadInput(t *testing.T) {
	d := newTestDeps()
	d.logins = &fakeLogins{made: map[string]string{}}
	h := d.handler()
	for name, body := range map[string]string{
		"short password": `{"full_name":"A","dob":"1990-01-01","phone":"080","nin":"70000000002","password":"short","consent":true}`,
		"no consent":     `{"full_name":"A","dob":"1990-01-01","phone":"080","nin":"70000000002","password":"long-enough-1"}`,
		"bad nin":        `{"full_name":"A","dob":"1990-01-01","phone":"080","nin":"123","password":"long-enough-1","consent":true}`,
		"no name":        `{"dob":"1990-01-01","phone":"080","nin":"70000000002","password":"long-enough-1","consent":true}`,
	} {
		if rr := signupReq(t, h, body, "2.2.2.2"); rr.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d", name, rr.Code)
		}
	}
}

func TestSignupRateLimited(t *testing.T) {
	l := newSignupLimiter()
	for i := 0; i < l.perIP; i++ {
		if !l.allow("9.9.9.9") {
			t.Fatalf("request %d refused", i)
		}
	}
	if l.allow("9.9.9.9") {
		t.Fatal("over the per-address limit but allowed")
	}
	if !l.allow("8.8.8.8") {
		t.Fatal("another address refused")
	}
	base := time.Now()
	l.now = func() time.Time { return base.Add(2 * time.Hour) }
	if !l.allow("9.9.9.9") {
		t.Fatal("not allowed again after the window")
	}
}

func TestFundForAge(t *testing.T) {
	now := time.Date(2026, 12, 28, 0, 0, 0, 0, time.UTC)
	if f := fundForAge("1990-01-01", now); f != "FUND_II" {
		t.Fatal(f)
	}
	if f := fundForAge("1970-01-01", now); f != "FUND_III" {
		t.Fatal(f)
	}
}

func TestStaffLoginNeedsStaffAndAccount(t *testing.T) {
	d := newTestDeps()
	d.logins = &fakeLogins{made: map[string]string{}}
	h := d.handler()
	rr := onboard(t, h, `{"full_name":"Ada Eze","dob":"1990-01-01","phone":"0801","nin":"70000000003"}`)
	var m map[string]any
	_ = json.Unmarshal(rr.Body.Bytes(), &m)
	id := m["member_id"].(string)
	req := func(role string) int {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/members/"+id+"/login", strings.NewReader(`{"password":"long-enough-1"}`))
		r.Header.Set("X-Tenant-ID", "t1")
		r.Header.Set("X-Actor-Role", role)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if c := req("MEMBER"); c != http.StatusForbidden {
		t.Fatalf("member caller: %d", c)
	}
	if c := req("OPS"); c != http.StatusConflict {
		t.Fatalf("no pension account yet: %d", c)
	}
	if _, err := d.members.OpenRSA("t1", id, "FUND_II", "", true); err != nil {
		t.Fatal(err)
	}
	if c := req("OPS"); c != http.StatusCreated {
		t.Fatalf("staff: %d", c)
	}
	if c := req("OPS"); c != http.StatusConflict {
		t.Fatalf("second time: %d", c)
	}
}
