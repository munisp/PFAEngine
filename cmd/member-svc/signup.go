package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/kyc"
	"github.com/munisp/pfaengine/internal/svctoken"
)

// Member sign-in accounts. Members sign in with their member ID as the
// username. Accounts are created two ways:
//
//   - at a branch: staff open the member, then the member types the
//     password they want (POST /api/v1/members/{id}/login, staff only);
//   - self sign-up from the member app (POST /api/v1/signup, public,
//     rate-limited): the NIN is verified, a NIN already registered is
//     refused, and the account created can only ever hold the MEMBER role.
//
// The identity service is called with a short-lived service token; it lets
// service callers create MEMBER accounts only.

var errLoginExists = errors.New("this member already has a sign-in")

const minPasswordLen = 8

type loginMaker interface {
	CreateMemberLogin(ctx context.Context, tenant, memberID, password string) error
}

type identityLogins struct {
	base   string
	issuer *svctoken.Issuer
	client *http.Client
}

func newIdentityLogins() loginMaker {
	iss, err := svctoken.IssuerFromEnv()
	if err != nil {
		return nil
	}
	return &identityLogins{
		base:   strings.TrimRight(httpsrv.Getenv("IDENTITY_URL", "http://identity:8081"), "/"),
		issuer: iss,
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

func (l *identityLogins) CreateMemberLogin(ctx context.Context, tenant, memberID, password string) error {
	body, _ := json.Marshal(map[string]any{"email": memberID, "password": password, "roles": []string{"MEMBER"}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, l.base+"/v1/accounts", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tenant-ID", tenant)
	req.Header.Set("Authorization", "Bearer "+l.issuer.Token(tenant))
	res, err := l.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusConflict:
		return errLoginExists
	case res.StatusCode >= 300:
		return fmt.Errorf("identity service answered %d", res.StatusCode)
	}
	return nil
}

// fundForAge picks the default fund by age, as the multi-fund rules set:
// up to 49 Fund II, 50 and over Fund III.
func fundForAge(dob string, now time.Time) string {
	t, err := time.Parse("2006-01-02", dob)
	if err != nil {
		return "FUND_II"
	}
	age := now.Year() - t.Year()
	if now.YearDay() < t.YearDay() {
		age--
	}
	if age >= 50 {
		return "FUND_III"
	}
	return "FUND_II"
}

// createMemberLoginStaff handles POST /api/v1/members/{id}/login (staff).
func (d *deps) createMemberLoginStaff(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	id := r.PathValue("id")
	if _, ok := d.members.Person(id); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return
	}
	if _, ok := d.members.RSAByPerson(id); !ok {
		httpsrv.WriteError(w, http.StatusConflict, "NO_ACCOUNT", errors.New("open the member's pension account first"))
		return
	}
	var in struct {
		Password string `json:"password"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if len(in.Password) < minPasswordLen {
		httpsrv.WriteError(w, http.StatusBadRequest, "WEAK_PASSWORD", fmt.Errorf("the password needs at least %d characters", minPasswordLen))
		return
	}
	d.finishLogin(w, r, httpsrv.TenantOf(r), id, in.Password, http.StatusCreated, map[string]any{"username": id})
}

func (d *deps) finishLogin(w http.ResponseWriter, r *http.Request, tenant, id, password string, status int, out map[string]any) {
	if d.logins == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "UNAVAILABLE", errors.New("sign-in accounts cannot be created right now"))
		return
	}
	if err := d.logins.CreateMemberLogin(r.Context(), tenant, id, password); err != nil {
		if errors.Is(err, errLoginExists) {
			httpsrv.WriteError(w, http.StatusConflict, "LOGIN_EXISTS", err)
			return
		}
		httpsrv.WriteError(w, http.StatusBadGateway, "LOGIN_FAILED", errors.New("the sign-in could not be created, please try again"))
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "member.login_created", EntityType: "person", EntityID: id})
	httpsrv.WriteJSON(w, status, out)
}

// signupLimiter caps public sign-ups: a few per address per window and an
// overall ceiling, so the route cannot be used to mass-create accounts.
type signupLimiter struct {
	mu     sync.Mutex
	window time.Duration
	perIP  int
	total  int
	hits   map[string][]time.Time
	all    []time.Time
	now    func() time.Time
}

func newSignupLimiter() *signupLimiter {
	return &signupLimiter{window: time.Hour, perIP: 5, total: 200, hits: map[string][]time.Time{}, now: time.Now}
}

func prune(ts []time.Time, cut time.Time) []time.Time {
	i := 0
	for i < len(ts) && ts[i].Before(cut) {
		i++
	}
	return ts[i:]
}

func (l *signupLimiter) allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cut := now.Add(-l.window)
	l.all = prune(l.all, cut)
	l.hits[key] = prune(l.hits[key], cut)
	if len(l.all) >= l.total || len(l.hits[key]) >= l.perIP {
		return false
	}
	l.all = append(l.all, now)
	l.hits[key] = append(l.hits[key], now)
	return true
}

func clientKey(r *http.Request) string {
	if f := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-For"), ",")[0]); f != "" {
		return f
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return ip
}

// signup handles POST /api/v1/signup: public member self sign-up.
func (d *deps) signup(w http.ResponseWriter, r *http.Request) {
	if !d.signupLimit.allow(clientKey(r)) {
		w.Header().Set("Retry-After", "3600")
		httpsrv.WriteError(w, http.StatusTooManyRequests, "RATE_LIMITED", errors.New("too many sign-ups from here, please try again later"))
		return
	}
	var in struct {
		FullName string `json:"full_name"`
		DOB      string `json:"dob"`
		Phone    string `json:"phone"`
		Email    string `json:"email"`
		NIN      string `json:"nin"`
		Password string `json:"password"`
		Consent  bool   `json:"consent"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	in.FullName, in.NIN, in.DOB, in.Phone = strings.TrimSpace(in.FullName), strings.TrimSpace(in.NIN), strings.TrimSpace(in.DOB), strings.TrimSpace(in.Phone)
	switch {
	case in.FullName == "" || in.DOB == "" || in.Phone == "":
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("full name, date of birth and phone are required"))
		return
	case !in.Consent:
		httpsrv.WriteError(w, http.StatusBadRequest, "CONSENT_REQUIRED", errors.New("please agree to the identity check"))
		return
	case len(in.Password) < minPasswordLen:
		httpsrv.WriteError(w, http.StatusBadRequest, "WEAK_PASSWORD", fmt.Errorf("the password needs at least %d characters", minPasswordLen))
		return
	}
	if _, err := time.Parse("2006-01-02", in.DOB); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", errors.New("date of birth must be a date"))
		return
	}
	if err := kyc.ValidateNINFormat(in.NIN); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_NIN", errors.New("the NIN must be 11 digits"))
		return
	}
	if d.logins == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "UNAVAILABLE", errors.New("sign-up is not available right now"))
		return
	}
	// One identity, one member: a NIN already registered is refused before
	// anything is created (the person must sign in or visit a branch).
	if d.kyc.NINOwner(in.NIN) != "" {
		httpsrv.WriteError(w, http.StatusConflict, "ALREADY_REGISTERED", errors.New("this NIN is already registered. Please sign in, or visit a branch for help"))
		return
	}
	tenant := d.signupTenant
	p := d.members.CreatePerson(tenant, in.FullName, in.DOB, in.Phone, in.Email)
	if err := d.prefs.LinkPhone(r.Context(), tenant, in.Phone, p.ID); err != nil {
		log.Printf("member-svc: prefs phone link for %s: %v", p.ID, err)
	}
	if _, _, err := d.kyc.VerifyNIN(tenant, p.ID, in.NIN, in.FullName, in.DOB); err != nil {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "KYC_FAILED", errors.New("we could not confirm this NIN with your name and date of birth"))
		return
	}
	d.openMemberAccounts(tenant, p.ID)
	fund := fundForAge(in.DOB, time.Now())
	rsa, err := d.members.OpenRSA(tenant, p.ID, fund, "", true)
	if err != nil {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "RSA_OPEN_FAILED", err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "self-signup", Action: "member.onboarded", EntityType: "person", EntityID: p.ID, After: map[string]any{"channel": "app", "nin_token": true}})
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "self-signup", Action: "rsa.opened", EntityType: "rsa", EntityID: rsa.ID, After: rsa})
	d.triggerMemberRegistered(tenant, p.ID)
	d.finishLogin(w, r, tenant, p.ID, in.Password, http.StatusCreated, map[string]any{
		"member_id": p.ID, "full_name": p.FullName, "fund_id": fund, "fund_name": fundName(fund), "username": p.ID,
	})
}
