// Authorizer seam: the single choke point for STAFF authorization
// (Wave: Permify adoption). Member self-service stays claim-based
// (authn.Claims.OwnsRSA) and is OUT of scope here.
//
// Selection: NewAuthorizerFromEnv reads PERMIFY_URL + PERMIFY_MODE
// ("shadow" default, "enforce" to turn decisions live). Unset
// PERMIFY_URL returns the InProcessAuthorizer — current behavior,
// byte-for-byte.
//
// Failure policy per endpoint class:
//   - ClassRead: fail-OPEN — on a Permify error fall back to in-process
//     RBAC (availability of reads matters; roles are already verified
//     from claims).
//   - ClassApprove / ClassSettle / ClassMoveMoney: fail-CLOSED — a
//     Permify error denies. Money and approvals never proceed on a
//     policy-plane outage. This is the documented ApprovalGate behavior.
package permify

import (
	"context"
	"errors"
	"log"
	"os"
	"strings"

	"github.com/munisp/pfaengine/internal/authn"
)

// Class is the endpoint class; it determines the failure policy when the
// policy plane errors.
type Class int

const (
	// ClassRead: reads and lookups — fail-open to in-process RBAC.
	ClassRead Class = iota
	// ClassApprove: maker-checker approvals (onboarding approve, eKYC
	// decide/override, audit export) — fail-closed.
	ClassApprove
	// ClassSettle: settlement decisions — fail-closed.
	ClassSettle
	// ClassMoveMoney: money movement (payroll posting, benefit payout) —
	// fail-closed.
	ClassMoveMoney
)

// FailClosed reports whether the class denies on policy-plane errors.
func (c Class) FailClosed() bool { return c != ClassRead }

func (c Class) String() string {
	switch c {
	case ClassApprove:
		return "approve"
	case ClassSettle:
		return "settle"
	case ClassMoveMoney:
		return "move-money"
	default:
		return "read"
	}
}

// Decision is one authorization outcome. Source records which plane
// decided ("inprocess", "permify", "permify-failopen",
// "permify-failclosed") for shadow-mode divergence logging and audit.
type Decision struct {
	Allowed bool
	Source  string
	Err     error
}

// Authorizer is the staff-authorization seam. Implementations must be
// safe for concurrent use.
type Authorizer interface {
	// Authorize decides whether the staff identity in claims may perform
	// perm on ent. attrs carries optional ABAC context; pass nil when the
	// caller cannot compute any. Maker-checker is relational
	// (ent#creator@user set-exclusion, Wave 21), and in-code dual
	// control remains primary for those invariants.
	Authorize(ctx context.Context, claims *authn.Claims, perm string, ent EntityRef, class Class, attrs map[string]any) Decision
}

// InProcessAuthorizer is the current behavior: any verified staff role
// (authn.Claims.HasStaffRole) authorizes every staff permission. It is
// the default and the fallback plane.
type InProcessAuthorizer struct{}

// Authorize implements the pre-Permify semantics exactly: staff role in
// the verified claims is sufficient.
func (InProcessAuthorizer) Authorize(_ context.Context, claims *authn.Claims, _ string, _ EntityRef, _ Class, _ map[string]any) Decision {
	return Decision{Allowed: claims.HasStaffRole(), Source: "inprocess"}
}

// PermifyAuthorizer wraps the Permify client with the in-process
// fallback policy. Permify is the policy plane; in-process RBAC remains
// the availability plane for reads.
type PermifyAuthorizer struct {
	checker  Checker
	fallback InProcessAuthorizer
}

// NewPermifyAuthorizer wraps c (may be NoopClient).
func NewPermifyAuthorizer(c Checker) *PermifyAuthorizer {
	return &PermifyAuthorizer{checker: c}
}

// Authorize consults Permify, then applies the class failure policy:
//   - ErrNotConfigured (Permify off): pure in-process fallback.
//   - other error: ClassRead falls back to in-process (fail-open);
//     approval/settle/move-money classes DENY (fail-closed).
//   - no error: Permify's verdict stands; denial is final (logged).
func (p *PermifyAuthorizer) Authorize(ctx context.Context, claims *authn.Claims, perm string, ent EntityRef, class Class, attrs map[string]any) Decision {
	subject := SubjectRef{Type: "user"}
	if claims != nil {
		subject.ID = claims.Actor
		if subject.ID == "" {
			subject.ID = claims.Subject
		}
	}
	tenant := ""
	if claims != nil {
		tenant = claims.TenantID
	}
	allowed, err := p.checker.Check(ctx, CheckRequest{
		Tenant:     tenant,
		Entity:     ent,
		Permission: perm,
		Subject:    subject,
		Context:    attrs,
	})
	switch {
	case errors.Is(err, ErrNotConfigured):
		return p.fallback.Authorize(ctx, claims, perm, ent, class, attrs)
	case err != nil:
		if class.FailClosed() {
			log.Printf("[permify] check %s#%s for %s failed (%v) — class %s is FAIL-CLOSED, denying",
				ent.Type, perm, subject.ID, err, class)
			return Decision{Allowed: false, Source: "permify-failclosed", Err: err}
		}
		fb := p.fallback.Authorize(ctx, claims, perm, ent, class, attrs)
		fb.Source = "permify-failopen"
		fb.Err = err
		log.Printf("[permify] check %s#%s for %s failed (%v) — class read falls back to in-process (allowed=%t)",
			ent.Type, perm, subject.ID, err, fb.Allowed)
		return fb
	default:
		return Decision{Allowed: allowed, Source: "permify"}
	}
}

// Mode names returned by NewAuthorizerFromEnv.
const (
	ModeInProcess = "inprocess"
	ModeShadow    = "shadow"
	ModeEnforce   = "enforce"
)

// NewAuthorizerFromEnv selects the authorizer and returns the active
// mode for the startup log line:
//   - PERMIFY_URL unset → (InProcessAuthorizer, "inprocess") — current
//     behavior; nothing else changes.
//   - PERMIFY_URL set, PERMIFY_MODE=enforce → (PermifyAuthorizer,
//     "enforce") — decisions live.
//   - PERMIFY_URL set, any other PERMIFY_MODE → (PermifyAuthorizer,
//     "shadow") — decisions computed and logged, never enforced
//     (migration phase 1; see docs/PERMIFY.md).
func NewAuthorizerFromEnv() (Authorizer, string) {
	if strings.TrimSpace(os.Getenv("PERMIFY_URL")) == "" {
		return InProcessAuthorizer{}, ModeInProcess
	}
	a := NewPermifyAuthorizer(NewFromEnv())
	if strings.EqualFold(strings.TrimSpace(os.Getenv("PERMIFY_MODE")), "enforce") {
		return a, ModeEnforce
	}
	return a, ModeShadow
}
