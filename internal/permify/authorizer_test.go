package permify

import (
	"context"
	"errors"
	"testing"

	"github.com/munisp/pfaengine/internal/authn"
)

var errDown = errors.New("permify down")

// stubChecker implements Checker with scripted behavior.
type stubChecker struct {
	allowed bool
	err     error
}

func (s stubChecker) Check(context.Context, CheckRequest) (bool, error) {
	return s.allowed, s.err
}
func (s stubChecker) WriteRelationship(context.Context, string, Tuple) error  { return s.err }
func (s stubChecker) DeleteRelationship(context.Context, string, Tuple) error { return s.err }
func (s stubChecker) SchemaWrite(context.Context, string, string) (string, error) {
	return "", s.err
}

func staffClaims() *authn.Claims {
	return &authn.Claims{Actor: "ada@pfa.ng", TenantID: "t1", Roles: []authn.Role{authn.RoleOps}}
}

func memberClaims() *authn.Claims {
	return &authn.Claims{Actor: "member-1", TenantID: "t1", Roles: []authn.Role{authn.RoleMember}}
}

func TestInProcessAuthorizerMirrorsCurrentBehavior(t *testing.T) {
	a := InProcessAuthorizer{}
	if d := a.Authorize(context.Background(), staffClaims(), "approve", EntityRef{Type: "benefit_claim", ID: "1"}, ClassApprove, nil); !d.Allowed {
		t.Fatal("staff claims should be allowed by in-process authorizer")
	}
	if d := a.Authorize(context.Background(), memberClaims(), "approve", EntityRef{Type: "benefit_claim", ID: "1"}, ClassApprove, nil); d.Allowed {
		t.Fatal("member claims must NOT pass staff authorization")
	}
}

func TestPermifyAuthorizerVerdictStands(t *testing.T) {
	a := NewPermifyAuthorizer(stubChecker{allowed: true})
	d := a.Authorize(context.Background(), staffClaims(), "approve", EntityRef{Type: "benefit_claim", ID: "1"}, ClassApprove, nil)
	if !d.Allowed || d.Source != "permify" {
		t.Fatalf("allow: %+v", d)
	}
	deny := NewPermifyAuthorizer(stubChecker{allowed: false})
	d = deny.Authorize(context.Background(), staffClaims(), "approve", EntityRef{Type: "benefit_claim", ID: "1"}, ClassApprove, nil)
	if d.Allowed || d.Source != "permify" {
		t.Fatalf("deny must be final even for staff claims: %+v", d)
	}
}

// Money/approval classes are fail-CLOSED: a Permify outage denies even
// callers the in-process RBAC would allow.
func TestPermifyAuthorizerFailClosedClasses(t *testing.T) {
	a := NewPermifyAuthorizer(stubChecker{err: errDown})
	for _, class := range []Class{ClassApprove, ClassSettle, ClassMoveMoney} {
		d := a.Authorize(context.Background(), staffClaims(), "approve", EntityRef{Type: "benefit_claim", ID: "1"}, class, nil)
		if d.Allowed {
			t.Fatalf("class %s must fail closed on Permify error", class)
		}
		if d.Source != "permify-failclosed" {
			t.Fatalf("class %s source = %q", class, d.Source)
		}
	}
}

// Reads are fail-OPEN: a Permify outage falls back to in-process RBAC.
func TestPermifyAuthorizerFailOpenReads(t *testing.T) {
	a := NewPermifyAuthorizer(stubChecker{err: errDown})
	d := a.Authorize(context.Background(), staffClaims(), "read", EntityRef{Type: "rsa_account", ID: "rsa-1"}, ClassRead, nil)
	if !d.Allowed || d.Source != "permify-failopen" {
		t.Fatalf("read with staff claims must fail open to in-process: %+v", d)
	}
	d = a.Authorize(context.Background(), memberClaims(), "read", EntityRef{Type: "rsa_account", ID: "rsa-1"}, ClassRead, nil)
	if d.Allowed {
		t.Fatal("read fallback must still deny non-staff claims")
	}
}

// ErrNotConfigured (PERMIFY_URL unset) always falls back, every class.
func TestPermifyAuthorizerNotConfigured(t *testing.T) {
	a := NewPermifyAuthorizer(NoopClient{})
	d := a.Authorize(context.Background(), staffClaims(), "payout", EntityRef{Type: "benefit_claim", ID: "1"}, ClassMoveMoney, nil)
	if !d.Allowed || d.Source != "inprocess" {
		t.Fatalf("unconfigured Permify must defer to in-process RBAC: %+v", d)
	}
}

func TestNewAuthorizerFromEnvModes(t *testing.T) {
	t.Setenv("PERMIFY_URL", "")
	if _, mode := NewAuthorizerFromEnv(); mode != ModeInProcess {
		t.Fatalf("unset PERMIFY_URL mode = %q", mode)
	}
	t.Setenv("PERMIFY_URL", "http://permify:3476")
	t.Setenv("PERMIFY_MODE", "")
	if _, mode := NewAuthorizerFromEnv(); mode != ModeShadow {
		t.Fatalf("default mode = %q, want shadow", mode)
	}
	t.Setenv("PERMIFY_MODE", "enforce")
	if _, mode := NewAuthorizerFromEnv(); mode != ModeEnforce {
		t.Fatalf("enforce mode = %q", mode)
	}
}

func TestClassPolicy(t *testing.T) {
	if ClassRead.FailClosed() {
		t.Fatal("reads must be fail-open")
	}
	for _, c := range []Class{ClassApprove, ClassSettle, ClassMoveMoney} {
		if !c.FailClosed() {
			t.Fatalf("%s must be fail-closed", c)
		}
	}
}
