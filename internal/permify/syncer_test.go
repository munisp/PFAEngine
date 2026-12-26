package permify

// Syncer tests (Wave 21): role mapping, delete semantics, no-op when
// PERMIFY_URL is unset, creator-relation tuples, and best-effort error
// accumulation with audit events.

import (
	"context"
	"errors"
	"reflect"
	"testing"
)

// recChecker records relationship writes/deletes and can be scripted to
// fail specific relations.
type recChecker struct {
	writes  []Tuple
	deletes []Tuple
	failOn  map[string]bool // relation -> error
}

func (r *recChecker) Check(context.Context, CheckRequest) (bool, error) { return false, nil }
func (r *recChecker) WriteRelationship(_ context.Context, _ string, t Tuple) error {
	r.writes = append(r.writes, t)
	if r.failOn[t.Relation] {
		return errors.New("permify down")
	}
	return nil
}
func (r *recChecker) DeleteRelationship(_ context.Context, _ string, t Tuple) error {
	r.deletes = append(r.deletes, t)
	if r.failOn[t.Relation] {
		return errors.New("permify down")
	}
	return nil
}
func (r *recChecker) SchemaWrite(context.Context, string, string) (string, error) {
	return "", nil
}

func TestStaffRoleRelationMapping(t *testing.T) {
	cases := map[string]string{
		"TENANT_ADMIN": RelPFAAdmin,
		"ADMIN":        RelPFAAdmin, // legacy header alias
		"OPS":          RelOps,
		"COMPLIANCE":   RelCompliance,
		"STAFF":        RelSupport, // legacy alias
		"AUDITOR":      RelReadonly,
		"ops":          RelOps, // case-insensitive
		" compliance ": RelCompliance,
		"MEMBER":       "", // not staff
		"EMPLOYER":     "", // not staff
		"SUPERUSER":    "", // unknown
		"":             "",
	}
	for in, want := range cases {
		if got := StaffRoleRelation(in); got != want {
			t.Errorf("StaffRoleRelation(%q) = %q, want %q", in, got, want)
		}
	}
}

func relationsOf(ts []Tuple) []string {
	var out []string
	for _, t := range ts {
		out = append(out, t.Relation)
	}
	return out
}

func TestSyncStaffRolesGrantsAndRevokes(t *testing.T) {
	rc := &recChecker{}
	s := NewSyncer(rc, ModeShadow)
	var events []SyncEvent
	s.SetAudit(func(ev SyncEvent) { events = append(events, ev) })

	// OPS + AUDITOR held: those two relations written, the other three
	// staff relations deleted (roles no longer held).
	err := s.SyncStaffRoles(context.Background(), "demo", "ada@pfa.ng", []string{"OPS", "AUDITOR", "MEMBER"})
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got, want := relationsOf(rc.writes), []string{RelOps, RelReadonly}; !reflect.DeepEqual(got, want) {
		t.Errorf("writes = %v, want %v", got, want)
	}
	if got, want := relationsOf(rc.deletes), []string{RelPFAAdmin, RelCompliance, RelSupport}; !reflect.DeepEqual(got, want) {
		t.Errorf("deletes = %v, want %v", got, want)
	}
	// Tuples target organization:{tenant} with the staff ID as the user
	// subject — never member PII.
	for _, tup := range append(append([]Tuple{}, rc.writes...), rc.deletes...) {
		if tup.Entity != (EntityRef{Type: "organization", ID: "demo"}) {
			t.Errorf("tuple entity = %+v, want organization:demo", tup.Entity)
		}
		if tup.Subject != (SubjectRef{Type: "user", ID: "ada@pfa.ng"}) {
			t.Errorf("tuple subject = %+v, want user:ada@pfa.ng", tup.Subject)
		}
	}
	if len(events) != 1 || events[0].Action != "permify.staff_roles.synced" || events[0].Err != nil {
		t.Fatalf("audit events = %+v, want one clean synced event", events)
	}
	if want := []string{RelOps, RelReadonly}; !reflect.DeepEqual(events[0].Relations, want) {
		t.Errorf("event relations = %v, want %v", events[0].Relations, want)
	}
}

func TestSyncStaffRolesRevokesAllWhenNoStaffRoles(t *testing.T) {
	rc := &recChecker{}
	s := NewSyncer(rc, ModeShadow)
	// Demotion to MEMBER-only: every staff relation must be deleted.
	if err := s.SyncStaffRoles(context.Background(), "demo", "ada@pfa.ng", []string{"MEMBER"}); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if len(rc.writes) != 0 {
		t.Errorf("writes = %v, want none", rc.writes)
	}
	if got, want := relationsOf(rc.deletes), StaffRelations(); !reflect.DeepEqual(got, want) {
		t.Errorf("deletes = %v, want %v", got, want)
	}
}

func TestSyncStaffRolesBestEffortOnFailure(t *testing.T) {
	rc := &recChecker{failOn: map[string]bool{RelOps: true}}
	s := NewSyncer(rc, ModeEnforce)
	var events []SyncEvent
	s.SetAudit(func(ev SyncEvent) { events = append(events, ev) })

	err := s.SyncStaffRoles(context.Background(), "demo", "ada@pfa.ng", []string{"TENANT_ADMIN", "OPS"})
	if err == nil {
		t.Fatal("want joined error for the failed grant")
	}
	// Best-effort: the pfa_admin grant still happened despite ops failing.
	if got, want := relationsOf(rc.writes), []string{RelPFAAdmin, RelOps}; !reflect.DeepEqual(got, want) {
		t.Errorf("writes = %v, want %v (all ops attempted)", got, want)
	}
	// Audit saw the failure.
	var failed bool
	for _, ev := range events {
		if ev.Action == "permify.staff_roles.sync_failed" && ev.Err != nil {
			failed = true
		}
	}
	if !failed {
		t.Errorf("audit events = %+v, want a sync_failed event", events)
	}
}

func TestSyncerNoopWhenUnconfigured(t *testing.T) {
	t.Setenv("PERMIFY_URL", "")
	s := NewSyncerFromEnv()
	if s.Enabled() {
		t.Fatal("PERMIFY_URL unset: Syncer must be a no-op")
	}
	// No-op returns nil and never panics, exactly like the authorizer
	// falling back to in-process RBAC.
	if err := s.SyncStaffRoles(context.Background(), "demo", "ada@pfa.ng", []string{"OPS"}); err != nil {
		t.Fatalf("unset PERMIFY_URL sync = %v, want nil", err)
	}
	if err := s.GrantCreator(context.Background(), "demo", EntityRef{Type: "kyc_case", ID: "c1"}, "ada@pfa.ng"); err != nil {
		t.Fatalf("unset PERMIFY_URL grant = %v, want nil", err)
	}
	// Nil Syncer (unwired deps) is also a safe no-op.
	var nilSync *Syncer
	if nilSync.Enabled() {
		t.Fatal("nil Syncer must report disabled")
	}
}

func TestGrantCreatorTuple(t *testing.T) {
	rc := &recChecker{}
	s := NewSyncer(rc, ModeShadow)
	var events []SyncEvent
	s.SetAudit(func(ev SyncEvent) { events = append(events, ev) })

	ent := EntityRef{Type: "benefit_claim", ID: "cf-000001"}
	if err := s.GrantCreator(context.Background(), "demo", ent, "ada@pfa.ng"); err != nil {
		t.Fatalf("grant: %v", err)
	}
	if len(rc.writes) != 1 {
		t.Fatalf("writes = %+v, want exactly one tuple", rc.writes)
	}
	got := rc.writes[0]
	want := Tuple{Entity: ent, Relation: RelCreator, Subject: SubjectRef{Type: "user", ID: "ada@pfa.ng"}}
	if got != want {
		t.Errorf("tuple = %+v, want %+v", got, want)
	}
	if len(events) != 1 || events[0].Action != "permify.creator.granted" || events[0].Err != nil {
		t.Fatalf("audit events = %+v, want one clean granted event", events)
	}

	// Empty actor records nothing (no identity to attribute).
	if err := s.GrantCreator(context.Background(), "demo", ent, "  "); err != nil {
		t.Fatalf("empty actor grant = %v, want nil", err)
	}
	if len(rc.writes) != 1 {
		t.Errorf("empty actor wrote a tuple: %+v", rc.writes)
	}
}

func TestGrantCreatorFailureAuditedNotFatal(t *testing.T) {
	rc := &recChecker{failOn: map[string]bool{RelCreator: true}}
	s := NewSyncer(rc, ModeEnforce)
	var events []SyncEvent
	s.SetAudit(func(ev SyncEvent) { events = append(events, ev) })

	err := s.GrantCreator(context.Background(), "demo", EntityRef{Type: "kyc_case", ID: "ky-1"}, "ada@pfa.ng")
	if err == nil {
		t.Fatal("want error returned for the failed grant")
	}
	if len(events) != 1 || events[0].Action != "permify.creator.grant_failed" || events[0].Err == nil {
		t.Fatalf("audit events = %+v, want one grant_failed event", events)
	}
}

func TestNewSyncerFromEnvModes(t *testing.T) {
	t.Setenv("PERMIFY_URL", "http://permify:3476")
	t.Setenv("PERMIFY_MODE", "enforce")
	if s := NewSyncerFromEnv(); !s.Enabled() || s.mode != ModeEnforce {
		t.Errorf("enforce: enabled=%v mode=%s", s.Enabled(), s.mode)
	}
	t.Setenv("PERMIFY_MODE", "")
	if s := NewSyncerFromEnv(); !s.Enabled() || s.mode != ModeShadow {
		t.Errorf("default: enabled=%v mode=%s, want shadow", s.Enabled(), s.mode)
	}
}
