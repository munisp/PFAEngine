// identity-service: accounts, RBAC, TOTP MFA, tenant provisioning,
// branding/feature flags, consent records (§4; BR-05, FR-106, NFR-20).
//
// FR-520: tenant and staff provisioning run THROUGH the unified onboarding
// framework — POST /v1/tenants opens a TENANT case (PenCom licence
// evidence + capital adequacy check via internal/capital) and POST
// /v1/staff opens a STAFF case (RBAC role assignment + TOTP enrollment);
// both require maker-checker approval before the tenant is provisioned /
// the staff login is enabled.
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/capital"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/keycloak"
	"github.com/munisp/pfaengine/internal/kyc"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/onboarding"
	"github.com/munisp/pfaengine/internal/permify"
	"github.com/munisp/pfaengine/internal/store"
	"github.com/munisp/pfaengine/internal/tenancy"
)

// staffPayload is the pending staff account behind a STAFF case.
type staffPayload struct {
	Email string
}

func main() {
	// Auth-hardening: strict mode is the default; AUTH_DEV_MODE=true keeps
	// the dev secret defaults for local dev with a loud warning.
	devMode := httpsrv.DevModeEnabled()
	if devMode {
		log.Printf("identity: WARNING AUTH_DEV_MODE=true — dev secrets and header trust active; NEVER use in production")
	}
	signingSecret, err := httpsrv.SecretFromEnv("SIGNING_SECRET", "dev-signing-secret-0123456789", devMode)
	if err != nil {
		log.Fatalf("identity: %v", err)
	}
	kycSalt, err := httpsrv.SecretFromEnv("KYC_HASH_SALT", "dev-kyc-salt", devMode)
	if err != nil {
		log.Fatalf("identity: %v", err)
	}
	auth := authn.NewService(signingSecret)
	tenants := tenancy.NewRegistry()
	aud := audit.NewStore()
	kycSvc := kyc.NewService(kycSalt)
	// Tranche 15b (durable persistence): when DATABASE_URL is set, TENANT
	// and STAFF onboarding cases write through to Postgres (same
	// onboarding.Repo as member-svc); otherwise purely in-memory.
	var onbRepo onboarding.Repo
	if dsn := appx.Env("DATABASE_URL", ""); dsn != "" {
		db, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("identity: DATABASE_URL set but store.Open failed: %v", err)
		}
		defer db.Close()
		// Auth-hardening: accounts persist to Postgres (auth_account,
		// migration 0012_auth.sql) so staff logins survive restarts.
		pgAuth, err := authn.OpenPGStore(context.Background(), dsn)
		if err != nil {
			log.Fatalf("identity: DATABASE_URL set but auth store open failed: %v", err)
		}
		defer pgAuth.Close()
		auth = authn.NewServiceWithStore(signingSecret, pgAuth)
		// Wave 6 member self-service: resolve the account→member→RSA
		// linkage at login and embed the account's RSA IDs in the token
		// (rsa_ids claim), so member-scoped readers (benefit GET
		// /v1/claims/{id}) authorize statelessly. Accounts with no
		// resolvable linkage get an empty list and fail closed downstream.
		auth.SetRSAResolver(pgAuth)
		onbRepo = store.NewOnboardingRepo(db)
		log.Printf("identity: DATABASE_URL set — onboarding + auth accounts persist to Postgres")
	}
	// Bootstrap back-office admin (first run only; logged once).
	if u, p := appx.Env("BOOTSTRAP_ADMIN_USERNAME", ""), appx.Env("BOOTSTRAP_ADMIN_PASSWORD", ""); u != "" && p != "" {
		created, err := auth.EnsureBootstrapAdmin(appx.Env("DEFAULT_TENANT", "demo"), u, p, authn.RoleTenantAdmin)
		if err != nil {
			log.Fatalf("identity: bootstrap admin: %v", err)
		}
		if created {
			log.Printf("identity: bootstrap admin %q created (TENANT_ADMIN)", u)
		}
	}
	onb := onboarding.NewPersistentStore(onboarding.NewStore(aud), onbRepo)

	// Wave 21 (Permify completion): live staff-role sync. Relationship
	// writes are best-effort-with-audit and NEVER fatal to onboarding; a
	// no-op when PERMIFY_URL is unset (same env gate as the authorizer).
	// The Permify user ID is the staff account EMAIL — that is the
	// subject the member-svc/employer-portal/benefit authorizers check
	// (claims.Actor) and the ID scripts/permify-seed.sh seeds.
	psync := permify.NewSyncerFromEnv()
	psync.SetAudit(func(ev permify.SyncEvent) {
		after := map[string]any{"relations": ev.Relations}
		if ev.Err != nil {
			after["error"] = ev.Err.Error()
		}
		aud.Append(audit.Record{TenantID: ev.Tenant, Actor: ev.Subject, Action: ev.Action,
			EntityType: "permify_relation", EntityID: ev.Subject, After: after})
	})
	if psync.Enabled() {
		log.Printf("identity: permify staff-role sync enabled (PERMIFY_URL set)")
	} else {
		log.Printf("identity: PERMIFY_URL unset — permify staff-role sync is a no-op")
	}

	var payloadMu sync.Mutex
	tenantPayloads := map[string]tenancy.Tenant{} // TENANT case ID -> tenant to provision
	staffPayloads := map[string]staffPayload{}    // STAFF case ID -> account email

	// activate runs the provisioning side-effect once a case reaches
	// ACTIVE (after maker-checker approval).
	activate := func(c *onboarding.Case) {
		if c.Status != onboarding.StatusActive || c.RefID != "" {
			return
		}
		payloadMu.Lock()
		t, isTenant := tenantPayloads[c.ID]
		sp, isStaff := staffPayloads[c.ID]
		payloadMu.Unlock()
		switch {
		case isTenant:
			out, err := tenants.Provision(t)
			if err != nil {
				return
			}
			aud.Append(audit.Record{TenantID: out.ID, Actor: "platform", Action: "tenant.provisioned", EntityType: "tenant", EntityID: out.ID, After: out})
			_ = onb.LinkRef(context.Background(), c.TenantID, c.ID, out.ID)
		case isStaff:
			if err := auth.SetDisabled(sp.Email, false); err == nil {
				_ = onb.LinkRef(context.Background(), c.TenantID, c.ID, sp.Email)
			}
		}
	}

	mux := http.NewServeMux()
	appx.Health(mux, "identity")

	// FR-520: open a TENANT onboarding case instead of direct provisioning;
	// the tenant record is created when the case is approved.
	mux.HandleFunc("POST /v1/tenants", func(w http.ResponseWriter, r *http.Request) {
		var t tenancy.Tenant
		if err := appx.Decode(r, &t); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		if t.ID == "" || t.Name == "" {
			appx.Err(w, 400, "BAD_REQUEST", errors.New("id and name required"))
			return
		}
		actor := strings.TrimSpace(r.Header.Get("X-Actor"))
		if actor == "" {
			actor = "platform-sales"
		}
		c, err := onb.Create(r.Context(), t.ID, onboarding.StakeholderTenant, actor, nil)
		if err != nil {
			appx.Err(w, 400, "ONBOARDING_FAILED", err)
			return
		}
		payloadMu.Lock()
		tenantPayloads[c.ID] = t
		payloadMu.Unlock()
		appx.JSON(w, 201, map[string]any{"case_id": c.ID, "tenant_id": t.ID, "status": c.Status, "case": c})
	})

	// FR-520: staff onboarding — create the (disabled) account and open a
	// STAFF case; rbac_role_assign + totp_enroll steps, then maker-checker
	// approval enables login.
	mux.HandleFunc("POST /v1/staff", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Email    string   `json:"email"`
			Password string   `json:"password"`
			Roles    []string `json:"roles"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		if in.Email == "" || in.Password == "" || len(in.Roles) == 0 {
			appx.Err(w, 400, "BAD_REQUEST", errors.New("email, password and roles are required"))
			return
		}
		roles := make([]authn.Role, len(in.Roles))
		for i, ro := range in.Roles {
			roles[i] = authn.Role(ro)
		}
		if !mayCreateAccount(authn.ClaimsOf(r), roles) {
			appx.Err(w, 403, "FORBIDDEN", errString("not allowed to create this account"))
			return
		}
		a, err := auth.CreateAccount(appx.TenantOf(r), in.Email, in.Password, roles...)
		if err != nil {
			appx.Err(w, 409, "ACCOUNT_EXISTS", err)
			return
		}
		if err := auth.SetDisabled(in.Email, true); err != nil {
			appx.Err(w, 500, "DISABLE_FAILED", err)
			return
		}
		actor := strings.TrimSpace(r.Header.Get("X-Actor"))
		if actor == "" {
			actor = in.Email
		}
		c, err := onb.Create(r.Context(), appx.TenantOf(r), onboarding.StakeholderStaff, actor, nil)
		if err != nil {
			appx.Err(w, 500, "ONBOARDING_FAILED", err)
			return
		}
		payloadMu.Lock()
		staffPayloads[c.ID] = staffPayload{Email: in.Email}
		payloadMu.Unlock()
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: a.ID, Action: "staff.onboarding.opened", EntityType: "account", EntityID: a.ID, After: map[string]any{"case_id": c.ID, "roles": in.Roles}})
		// Wave 21: reconcile the staff account's Permify role relations
		// (best-effort; failures are logged + audited, never fatal).
		if err := psync.SyncStaffRoles(r.Context(), appx.TenantOf(r), a.Email, in.Roles); err != nil {
			log.Printf("identity: permify staff-role sync for account %s failed (best-effort, audited): %v", a.ID, err)
		}
		appx.JSON(w, 201, map[string]any{"case_id": c.ID, "account_id": a.ID, "email": a.Email, "status": c.Status})
	})

	// FR-520: advance a TENANT or STAFF case step. licence evidence and the
	// capital adequacy check (internal/capital, FR-517) validate real
	// evidence; totp_enroll enrolls the staff account in MFA (RFC 6238).
	mux.HandleFunc("POST /v1/onboarding/{id}/steps/{step}", func(w http.ResponseWriter, r *http.Request) {
		id, step := appx.Path(r, "id"), appx.Path(r, "step")
		tenant := appx.TenantOf(r)
		c, ok := onb.Get(r.Context(), tenant, id)
		if !ok {
			appx.Err(w, 404, "NOT_FOUND", errors.New("onboarding case not found"))
			return
		}
		if c.Stakeholder != onboarding.StakeholderTenant && c.Stakeholder != onboarding.StakeholderStaff {
			appx.Err(w, 403, "WRONG_SERVICE", errors.New("this pipeline is advanced by its owning service"))
			return
		}
		var respExtra map[string]any
		switch step {
		case "license_evidence":
			payloadMu.Lock()
			t, found := tenantPayloads[id]
			payloadMu.Unlock()
			if found && strings.TrimSpace(t.LicenseNo) == "" {
				appx.Err(w, 422, "LICENSE_REQUIRED", errors.New("PenCom licence number evidence required"))
				return
			}
		case "capital_check":
			var in struct {
				ShareholdersFundsKobo money.Kobo `json:"shareholders_funds_kobo"`
				AUMKobo               money.Kobo `json:"aum_kobo"`
			}
			if err := appx.Decode(r, &in); err != nil {
				appx.Err(w, 400, "BAD_REQUEST", err)
				return
			}
			st := capital.Assess(in.ShareholdersFundsKobo, in.AUMKobo, time.Now().UTC())
			if !st.Compliant {
				appx.Err(w, 422, "CAPITAL_SHORTFALL", errors.New("shareholders' funds below required capital (FR-517)"))
				return
			}
		case "totp_enroll":
			payloadMu.Lock()
			sp, found := staffPayloads[id]
			payloadMu.Unlock()
			if !found {
				appx.Err(w, 409, "NO_ACCOUNT", errors.New("no staff account linked to case"))
				return
			}
			secret, err := auth.EnrollMFA(sp.Email)
			if err != nil {
				appx.Err(w, 404, "NOT_FOUND", err)
				return
			}
			respExtra = map[string]any{"totp_secret": secret}
		}
		if err := onb.Advance(r.Context(), tenant, id, step); err != nil {
			writeOnbError(w, err)
			return
		}
		c, _ = onb.Get(r.Context(), tenant, id)
		activate(c)
		c, _ = onb.Get(r.Context(), tenant, id)
		appx.JSON(w, 200, map[string]any{"case": c, "extra": respExtra})
	})

	mux.HandleFunc("GET /v1/onboarding/{id}", func(w http.ResponseWriter, r *http.Request) {
		c, ok := onb.Get(r.Context(), appx.TenantOf(r), appx.Path(r, "id"))
		if !ok {
			appx.Err(w, 404, "NOT_FOUND", errors.New("onboarding case not found"))
			return
		}
		appx.JSON(w, 200, c)
	})

	// FR-520 maker-checker approval: activates the case and provisions the
	// tenant / enables the staff login.
	mux.HandleFunc("POST /v1/onboarding/{id}/approve", func(w http.ResponseWriter, r *http.Request) {
		approver := strings.TrimSpace(r.Header.Get("X-Actor"))
		if approver == "" {
			appx.Err(w, 403, "STAFF_REQUIRED", errors.New("X-Actor staff identity header required"))
			return
		}
		id := appx.Path(r, "id")
		tenant := appx.TenantOf(r)
		if err := onb.Approve(r.Context(), tenant, id, approver); err != nil {
			writeOnbError(w, err)
			return
		}
		c, _ := onb.Get(r.Context(), tenant, id)
		activate(c)
		c, _ = onb.Get(r.Context(), tenant, id)
		appx.JSON(w, 200, c)
	})

	mux.HandleFunc("POST /v1/onboarding/{id}/reject", func(w http.ResponseWriter, r *http.Request) {
		approver := strings.TrimSpace(r.Header.Get("X-Actor"))
		if approver == "" {
			appx.Err(w, 403, "STAFF_REQUIRED", errors.New("X-Actor staff identity header required"))
			return
		}
		var in struct {
			Reason string `json:"reason"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		tenant := appx.TenantOf(r)
		if err := onb.Reject(r.Context(), tenant, appx.Path(r, "id"), approver, strings.TrimSpace(in.Reason)); err != nil {
			writeOnbError(w, err)
			return
		}
		c, _ := onb.Get(r.Context(), tenant, appx.Path(r, "id"))
		appx.JSON(w, 200, c)
	})

	mux.HandleFunc("GET /v1/tenants", func(w http.ResponseWriter, r *http.Request) {
		appx.JSON(w, 200, tenants.List())
	})

	mux.HandleFunc("GET /v1/tenants/{id}/residency", func(w http.ResponseWriter, r *http.Request) {
		t, ok := tenants.Get(appx.Path(r, "id"))
		if !ok {
			appx.Err(w, 404, "NOT_FOUND", errString("tenant not found"))
			return
		}
		appx.JSON(w, 200, tenants.ResidencyAttestation(t))
	})

	mux.HandleFunc("POST /v1/accounts", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Email    string   `json:"email"`
			Password string   `json:"password"`
			Roles    []string `json:"roles"`
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		roles := make([]authn.Role, len(in.Roles))
		for i, ro := range in.Roles {
			roles[i] = authn.Role(ro)
		}
		if !mayCreateAccount(authn.ClaimsOf(r), roles) {
			appx.Err(w, 403, "FORBIDDEN", errString("not allowed to create this account"))
			return
		}
		a, err := auth.CreateAccount(appx.TenantOf(r), in.Email, in.Password, roles...)
		if err != nil {
			appx.Err(w, 409, "ACCOUNT_EXISTS", err)
			return
		}
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: a.ID, Action: "account.created", EntityType: "account", EntityID: a.ID})
		// Wave 21: this is the second staff-role assignment path (direct
		// account creation); reconcile Permify relations here too
		// (best-effort; failures are logged + audited, never fatal).
		if err := psync.SyncStaffRoles(r.Context(), appx.TenantOf(r), a.Email, in.Roles); err != nil {
			log.Printf("identity: permify staff-role sync for account %s failed (best-effort, audited): %v", a.ID, err)
		}
		appx.JSON(w, 201, a)
	})

	mux.HandleFunc("POST /v1/accounts/{email}/mfa/enroll", func(w http.ResponseWriter, r *http.Request) {
		secret, err := auth.EnrollMFA(appx.Path(r, "email"))
		if err != nil {
			appx.Err(w, 404, "NOT_FOUND", err)
			return
		}
		appx.JSON(w, 200, map[string]string{"totp_secret": secret})
	})

	mux.HandleFunc("POST /v1/login", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Email, Password, TOTP string
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		tok, err := auth.Login(in.Email, in.Password, in.TOTP, time.Now())
		if err != nil {
			status := 401
			if errors.Is(err, authn.ErrAccountDisabled) {
				status = 403
			}
			appx.Err(w, status, "LOGIN_FAILED", err)
			return
		}
		appx.JSON(w, 200, map[string]string{"token": tok})
	})

	// NDPA consent endpoints (FR-106) — owned by identity for session/consent.
	mux.HandleFunc("POST /v1/consents", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			PersonID, Purpose, WordingVersion string
			Granted                           bool
		}
		if err := appx.Decode(r, &in); err != nil {
			appx.Err(w, 400, "BAD_REQUEST", err)
			return
		}
		c := kycSvc.RecordConsent(appx.TenantOf(r), in.PersonID, in.Purpose, in.WordingVersion, in.Granted)
		aud.Append(audit.Record{TenantID: appx.TenantOf(r), Actor: in.PersonID, Action: "consent.recorded", EntityType: "consent", EntityID: c.ID, After: c, ConsentRef: c.ID})
		appx.JSON(w, 201, c)
	})

	mux.HandleFunc("GET /v1/consents", func(w http.ResponseWriter, r *http.Request) {
		appx.JSON(w, 200, kycSvc.Consents(r.URL.Query().Get("person_id")))
	})

	// Keycloak (optional alternative issuer): a visibility log only — the
	// composition happens in secure(). In-house HMAC authn stays primary;
	// unset KEYCLOAK_ISSUER means zero behaviour change.
	if kc := keycloak.ConfigFromEnv(); kc.Enabled() {
		log.Printf("identity: keycloak OIDC alternative issuer enabled (issuer=%s audience=%q) — in-house HMAC authn stays primary", kc.Issuer, kc.Audience)
	}

	// Route auth (remediation wave): fail-closed verified-claims on every
	// route except the anonymous allowlist (token issuance). Tenant
	// resolution stays outermost, matching the member-svc chain order.
	appx.Serve("identity", appx.Env("PORT", "8081"), secure(auth, devMode, mux))
}

// mayCreateAccount decides who may create which sign-in accounts: a tenant
// admin may create any account; other staff (and service callers, which
// carry a staff role) may create member accounts only; members and
// unauthenticated callers may create none.
func mayCreateAccount(c *authn.Claims, roles []authn.Role) bool {
	if c == nil || len(roles) == 0 {
		return false
	}
	for _, r := range c.Roles {
		if r == authn.RoleTenantAdmin {
			return true
		}
	}
	if !c.HasStaffRole() {
		return false
	}
	for _, r := range roles {
		if r != authn.RoleMember {
			return false
		}
	}
	return true
}

// identityPublicPath is the anonymous allowlist: login (token issuance)
// only. Everything else — tenant/staff provisioning, onboarding
// maker-checker, accounts/MFA enrollment, consents, and any
// service-to-service call — requires a verified bearer token.
func identityPublicPath(r *http.Request) bool {
	return r.Method == http.MethodPost && r.URL.Path == "/v1/login"
}

// secure wraps the identity mux with verified-claims auth inside tenant
// resolution (same chain order as member-svc). When KEYCLOAK_ISSUER is
// set, Keycloak OIDC RS256 tokens are accepted as an ALTERNATIVE issuer
// (JWT-shaped tokens the in-house HMAC verifier rejects are tried against
// the realm JWKS, fail-closed); unset, the verifier is returned unchanged
// and in-house HMAC authn stays the only issuer (docs/KEYCLOAK.md).
func secure(v authn.Verifier, devMode bool, next http.Handler) http.Handler {
	return appx.TenantMiddleware(httpsrv.RequireAuth(keycloak.NewVerifierFromEnv(v), devMode, identityPublicPath)(next))
}

// writeOnbError maps onboarding domain errors onto HTTP statuses.
func writeOnbError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, onboarding.ErrCaseNotFound):
		appx.Err(w, 404, "NOT_FOUND", err)
	case errors.Is(err, onboarding.ErrMakerChecker):
		appx.Err(w, 403, "MAKER_CHECKER", err)
	case errors.Is(err, onboarding.ErrApproverRequired), errors.Is(err, onboarding.ErrReasonRequired):
		appx.Err(w, 400, "BAD_REQUEST", err)
	case errors.Is(err, onboarding.ErrUnknownStep):
		appx.Err(w, 400, "UNKNOWN_STEP", err)
	default:
		appx.Err(w, 409, "STEP_CONFLICT", err)
	}
}

type errString string

func (e errString) Error() string { return string(e) }
