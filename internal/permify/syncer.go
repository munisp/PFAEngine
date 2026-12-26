// Staff-role Syncer: keeps Permify's relationship graph in step with
// platform staff-role mutations and approval-resource creation
// (Wave 21, docs/PERMIFY.md).
//
// Policy:
//   - Best-effort-with-audit: a failed sync is logged and surfaced
//     through the audit hook, but NEVER fails the request path (staff
//     onboarding must not hinge on the policy plane's availability).
//     In PERMIFY_MODE=enforce a failed sync additionally logs a
//     prominent DIVERGENCE warning — Permify is the live policy plane
//     there, so a stale graph is a real authorization drift.
//   - PERMIFY_URL unset: the Syncer is a no-op (NoopClient), exactly
//     like the Authorizer fallback — zero behavior change.
//   - PII: only staff identities (account email / actor) are written to
//     Permify as user:{id} subjects; never member data.
package permify

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
)

// Organization-entity relation names for staff roles (schema.perm),
// plus the maker-checker creator relation on approval resources.
const (
	RelPFAAdmin   = "pfa_admin"  // TENANT_ADMIN (+ legacy ADMIN alias)
	RelOps        = "ops"        // OPS
	RelCompliance = "compliance" // COMPLIANCE
	RelSupport    = "support"    // STAFF (legacy alias)
	RelReadonly   = "readonly"   // AUDITOR

	// RelCreator is the maker-checker set-exclusion relation on approval
	// resources: approve/payout/post = (roles) not creator. (Permify's
	// DSL has no attribute negation — verified live against v1.7.2 —
	// so maker-checker is modelled relationally, not via is_creator.)
	RelCreator = "creator"
)

// staffRelations lists every staff role relation on the organization
// entity, in stable order (delete semantics iterate the full set).
var staffRelations = []string{RelPFAAdmin, RelOps, RelCompliance, RelSupport, RelReadonly}

// StaffRelations returns the staff role relation names (copy; stable
// order) the Syncer reconciles on the organization entity.
func StaffRelations() []string { return append([]string(nil), staffRelations...) }

// StaffRoleRelation maps a platform role string (internal/authn.Role
// values plus the legacy STAFF/ADMIN header aliases) onto the
// organization relation from schema.perm. "" means the role carries no
// staff relation (MEMBER, EMPLOYER, unknown) — such roles are simply
// absent from the graph. Mirrors scripts/permify-seed.sh.
func StaffRoleRelation(role string) string {
	switch strings.ToUpper(strings.TrimSpace(role)) {
	case "TENANT_ADMIN", "ADMIN":
		return RelPFAAdmin
	case "OPS":
		return RelOps
	case "COMPLIANCE":
		return RelCompliance
	case "STAFF":
		return RelSupport
	case "AUDITOR":
		return RelReadonly
	default:
		return ""
	}
}

// SyncEvent describes one relationship-sync outcome for the audit hook.
// Subject carries a STAFF identity only (account email / actor) — never
// member PII.
type SyncEvent struct {
	Action    string     // "permify.staff_roles.synced" | ".sync_failed" | "permify.creator.granted" | ".grant_failed"
	Tenant    string     //
	Subject   string     // staff identity written as user:{Subject}
	Entity    *EntityRef // resource touched (nil for org role sync)
	Relations []string   // staff relations now held (role sync only)
	Err       error      // nil on success
}

// Syncer performs best-effort-with-audit relationship writes. It is
// safe for concurrent use.
type Syncer struct {
	checker Checker
	mode    string // ModeInProcess | ModeShadow | ModeEnforce
	auditf  func(SyncEvent)
}

// NewSyncer wraps checker (may be NoopClient — the Syncer is then a
// no-op, mirroring the Authorizer's PERMIFY_URL-unset fallback). mode is
// one of the Mode* constants and only controls log prominence.
func NewSyncer(checker Checker, mode string) *Syncer {
	return &Syncer{checker: checker, mode: mode}
}

// NewSyncerFromEnv mirrors NewAuthorizerFromEnv: PERMIFY_URL unset →
// no-op Syncer; PERMIFY_MODE=enforce → enforce mode (sync failures get
// the prominent divergence warning); anything else → shadow.
func NewSyncerFromEnv() *Syncer {
	if strings.TrimSpace(os.Getenv("PERMIFY_URL")) == "" {
		return &Syncer{checker: NoopClient{}, mode: ModeInProcess}
	}
	mode := ModeShadow
	if strings.EqualFold(strings.TrimSpace(os.Getenv("PERMIFY_MODE")), "enforce") {
		mode = ModeEnforce
	}
	return &Syncer{checker: NewFromEnv(), mode: mode}
}

// SetAudit attaches the audit hook (typically the service's WORM audit
// store). Optional; nil disables event emission.
func (s *Syncer) SetAudit(f func(SyncEvent)) { s.auditf = f }

// Enabled reports whether the Syncer talks to a real policy plane
// (false for the PERMIFY_URL-unset no-op).
func (s *Syncer) Enabled() bool {
	if s == nil || s.checker == nil {
		return false
	}
	_, noop := s.checker.(NoopClient)
	return !noop
}

// SyncStaffRoles reconciles the staff account's organization role
// relations with the given platform roles: relations for roles newly
// held are written; relations for roles no longer held are DELETED.
// Every operation is best-effort — individual failures are logged,
// audited, and accumulated; the caller must treat a non-nil error as
// informational (never fatal to onboarding).
func (s *Syncer) SyncStaffRoles(ctx context.Context, tenant, staffID string, roles []string) error {
	if !s.Enabled() {
		return nil // PERMIFY_URL unset: no-op, exactly like the authorizer
	}
	desired := map[string]bool{}
	for _, r := range roles {
		if rel := StaffRoleRelation(r); rel != "" {
			desired[rel] = true
		}
	}
	org := EntityRef{Type: "organization", ID: tenant}
	subject := SubjectRef{Type: "user", ID: staffID}
	var errs []error
	var held []string
	for _, rel := range staffRelations {
		t := Tuple{Entity: org, Relation: rel, Subject: subject}
		op := "grant"
		var err error
		if desired[rel] {
			held = append(held, rel)
			err = s.checker.WriteRelationship(ctx, tenant, t)
		} else {
			op = "revoke"
			err = s.checker.DeleteRelationship(ctx, tenant, t)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", op, rel, err))
			s.logFailure(SyncEvent{
				Action: "permify.staff_roles.sync_failed",
				Tenant: tenant, Subject: staffID, Relations: []string{rel}, Err: err,
			}, op)
		}
	}
	joined := errors.Join(errs...)
	ev := SyncEvent{
		Action: "permify.staff_roles.synced",
		Tenant: tenant, Subject: staffID, Relations: held, Err: joined,
	}
	if joined != nil {
		ev.Action = "permify.staff_roles.sync_failed"
	}
	s.emit(ev)
	return joined
}

// GrantCreator records the maker-checker creator relation
// (ent#creator@user:{actor}) at approval-resource creation. The schema
// excludes the creator from approve/payout/post by set-exclusion, so a
// missing tuple weakens maker-checker — but per the best-effort policy
// a failure is logged + audited, never fatal. Empty actor is a no-op
// (no identity to record).
func (s *Syncer) GrantCreator(ctx context.Context, tenant string, ent EntityRef, actor string) error {
	if !s.Enabled() {
		return nil // PERMIFY_URL unset: no-op, exactly like the authorizer
	}
	actor = strings.TrimSpace(actor)
	if actor == "" {
		return nil
	}
	t := Tuple{Entity: ent, Relation: RelCreator, Subject: SubjectRef{Type: "user", ID: actor}}
	err := s.checker.WriteRelationship(ctx, tenant, t)
	ev := SyncEvent{
		Action: "permify.creator.granted",
		Tenant: tenant, Subject: actor, Entity: &ent, Err: err,
	}
	if err != nil {
		ev.Action = "permify.creator.grant_failed"
		s.logFailure(ev, "grant")
		s.emit(ev)
		return err
	}
	s.emit(ev)
	return nil
}

// logFailure logs a sync failure; in enforce mode the warning is
// prominent because Permify is the live policy plane and its graph is
// now divergent from the platform's source of truth.
func (s *Syncer) logFailure(ev SyncEvent, op string) {
	if s.mode == ModeEnforce {
		log.Printf("[permify] DIVERGENCE: %s in ENFORCE mode — policy plane is LIVE but its graph is stale (tenant=%s subject=%s op=%s relations=%v): %v",
			ev.Action, ev.Tenant, ev.Subject, op, ev.Relations, ev.Err)
		return
	}
	log.Printf("[permify] %s (tenant=%s subject=%s op=%s relations=%v): %v — best-effort, request path unaffected",
		ev.Action, ev.Tenant, ev.Subject, op, ev.Relations, ev.Err)
}

// emit delivers the audit hook (best-effort; a panicking/nil hook never
// escapes into the request path).
func (s *Syncer) emit(ev SyncEvent) {
	if s.auditf == nil {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[permify] audit hook panic swallowed: %v", r)
		}
	}()
	s.auditf(ev)
}
