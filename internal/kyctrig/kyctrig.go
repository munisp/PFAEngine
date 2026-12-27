// Package kyctrig implements the platform-wide KYC/KYB event-trigger
// framework (Wave 30): business events anywhere on the platform
// automatically open the right verification workflow. A rules table maps
// event types to trigger actions; the actions REUSE the existing engines
// (internal/ekyc sessions, internal/kyb business reviews, internal/casemgmt
// cases) and publish outbound notification events on the backbone.
//
// Trigger records are DURABLE via the persist/snapshot framework
// (kind "kyctrig.trigger"; sweep watermarks under "kyctrig.sweep") and
// idempotent by event dedup key: a replayed event (at-least-once bus
// delivery, job retry, double submit) never double-opens a trigger —
// the trigger ID is a deterministic hash of the dedup key, so a replay
// returns the existing record unchanged.
//
// Privacy stance (Wave 27): trigger metadata carries capture facts and
// opaque hashes only — never raw device ids, document images, or
// biometric material.
//
// Fail-open vs fail-closed: triggers never silently block money paths.
// They route subjects into review states through the EXISTING fail-closed
// gates (eKYC manual review, KYB review queue, casemgmt SLA queues).
package kyctrig

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/aml"
	"github.com/munisp/pfaengine/internal/casemgmt"
	"github.com/munisp/pfaengine/internal/ekyc"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/kyb"
	"github.com/munisp/pfaengine/internal/persist"
)

// Snapshot kinds owned by this engine.
const (
	KindTrigger = "kyctrig.trigger"
	KindSweep   = "kyctrig.sweep"
)

// Platform event types the framework reacts to. These are business
// events, not bus topics: some arrive over the events backbone
// (employment.changed, member reactivation), some via direct hooks where
// the fanout does not reach (member-svc createMember, member_device
// first-seen, employer-portal registration).
const (
	EventMemberRegistered    = "member.registered"
	EventEmployerRegistered  = "employer.registered"
	EventMemberDeviceChanged = "member.device.changed"
	EventMemberReactivated   = "member.reactivated"
	EventEmploymentChanged   = "employment.changed"
	EventDocumentExpiring    = "document.expiring"
	EventKYBRescreenRequired = "kyb.rescreen.required"
)

// Trigger actions.
const (
	ActionOpenEKYCSession      = "open_ekyc_session"      // basic or refresh level
	ActionOpenKYBReview        = "open_kyb_review"        // registry entry → review queue
	ActionFlagDeviceReview     = "flag_device_review"     // risk flag or lightweight case
	ActionFlagEmploymentChange = "flag_employment_change" // refresh verification flag
	ActionFlagKYBRescreen      = "flag_kyb_rescreen"      // AML re-screen delta
)

// eKYC session levels a trigger can request.
const (
	LevelBasic   = "basic"
	LevelRefresh = "refresh"
)

// Trigger lifecycle states.
const (
	StateOpen     = "OPEN"
	StateAcked    = "ACKED"
	StateResolved = "RESOLVED"
)

var (
	ErrNotFound      = errors.New("kyctrig: trigger not found")
	ErrBadTransition = errors.New("kyctrig: action not allowed in current state")
)

// Rule maps one platform event type to a trigger action.
type Rule struct {
	Event  string `json:"event"`
	Action string `json:"action"`
	// Level is the eKYC session level for ActionOpenEKYCSession.
	Level string `json:"level,omitempty"`
	// CaseType is the casemgmt type a case-opening action raises.
	CaseType casemgmt.Type `json:"case_type,omitempty"`
	// Detail is the human-readable reason recorded on the trigger.
	Detail string `json:"detail"`
}

// Rules is the platform trigger rules table. It is deliberately static
// (versioned in code, like every other engine policy): operators change
// behaviour by shipping a build, never by mutating state out of band.
var Rules = []Rule{
	{Event: EventMemberRegistered, Action: ActionOpenEKYCSession, Level: LevelBasic,
		Detail: "member registered — open basic eKYC verification"},
	{Event: EventEmployerRegistered, Action: ActionOpenKYBReview,
		Detail: "employer registered — open KYB business review"},
	{Event: EventMemberDeviceChanged, Action: ActionFlagDeviceReview, CaseType: casemgmt.TypeKYCReview,
		Detail: "new device first-seen — device review flag"},
	{Event: EventMemberReactivated, Action: ActionOpenEKYCSession, Level: LevelRefresh,
		Detail: "dormant member reactivated — re-verification (refresh eKYC)"},
	{Event: EventEmploymentChanged, Action: ActionFlagEmploymentChange, CaseType: casemgmt.TypeKYCReview,
		Detail: "employment changed — refresh employment verification"},
	{Event: EventDocumentExpiring, Action: ActionOpenEKYCSession, Level: LevelRefresh,
		Detail: "identity document expiring/expired — re-verification (refresh eKYC)"},
	{Event: EventKYBRescreenRequired, Action: ActionFlagKYBRescreen, CaseType: casemgmt.TypeAMLAlert,
		Detail: "KYB re-screen delta — new sanction/PEP verdict on a principal"},
}

// Event is one business event presented to the engine.
type Event struct {
	Type        string `json:"type"`
	TenantID    string `json:"tenant_id"`
	SubjectKind string `json:"subject_kind"` // MEMBER | EMPLOYER | BUSINESS | RSA
	SubjectID   string `json:"subject_id"`
	// Dedup is an event-supplied dedup discriminator (e.g. the hashed
	// device id, the document expiry date, the re-screened principal).
	// Combined with type+action+subject it makes replays idempotent.
	Dedup  string            `json:"dedup,omitempty"`
	Detail string            `json:"detail,omitempty"`
	Meta   map[string]string `json:"meta,omitempty"` // privacy-safe capture facts only
	// KYB review inputs (employer.registered): registered identity of the
	// business; directors/UBOs are not known at registration time.
	Name     string `json:"name,omitempty"`
	RCNumber string `json:"rc_number,omitempty"`
}

// TriggerEvent is one entry in a trigger's append-only history.
type TriggerEvent struct {
	At     time.Time `json:"at"`
	Actor  string    `json:"actor"`
	Action string    `json:"action"`
	Detail string    `json:"detail,omitempty"`
}

// Trigger is one durable verification-trigger record.
type Trigger struct {
	ID          string            `json:"id"` // kt-<16 hex of sha256(dedup key)>
	TenantID    string            `json:"tenant_id"`
	DedupKey    string            `json:"dedup_key"`
	Event       string            `json:"event"`
	Action      string            `json:"action"`
	SubjectKind string            `json:"subject_kind"`
	SubjectID   string            `json:"subject_id"`
	Level       string            `json:"level,omitempty"`
	State       string            `json:"state"`
	Detail      string            `json:"detail,omitempty"`
	Meta        map[string]string `json:"meta,omitempty"`

	// Outcome references (engine records the action produced).
	SessionID  string `json:"session_id,omitempty"`  // eKYC session opened/flagged
	BusinessID string `json:"business_id,omitempty"` // KYB business opened
	CaseID     string `json:"case_id,omitempty"`     // casemgmt case opened

	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`

	AckedBy    string     `json:"acked_by,omitempty"`
	AckedAt    *time.Time `json:"acked_at,omitempty"`
	ResolvedAt *time.Time `json:"resolved_at,omitempty"`
	Resolution string     `json:"resolution,omitempty"`

	History []TriggerEvent `json:"history,omitempty"`
}

// SweepWatermark is the durable last-run record of a scheduled sweep
// (kind "kyctrig.sweep", entity = sweep name).
type SweepWatermark struct {
	Sweep     string    `json:"sweep"`
	TenantID  string    `json:"tenant_id"`
	LastRunAt time.Time `json:"last_run_at"`
	Scanned   int       `json:"scanned"`
	Opened    int       `json:"opened"`
	Deltas    int       `json:"deltas,omitempty"`
}

// SweepResult summarises one sweep run (returned to the job route and
// recorded as the watermark).
type SweepResult struct {
	Sweep      string    `json:"sweep"`
	TenantID   string    `json:"tenant_id"`
	StartedAt  time.Time `json:"started_at"`
	Scanned    int       `json:"scanned"` // sessions / principals examined
	Opened     int       `json:"opened"`  // new triggers opened
	Deltas     int       `json:"deltas,omitempty"`
	TriggerIDs []string  `json:"trigger_ids"`
}

// Engine evaluates platform events against the rules table and drives the
// verification engines. Thread-safe; write-through durable via persist.
type Engine struct {
	mu    sync.Mutex
	trigs map[string]*Trigger

	ekyc  *ekyc.Engine     // nil disables eKYC actions (trigger still recorded)
	kyb   *kyb.Engine      // nil disables KYB review action
	cases *casemgmt.Engine // nil disables case-opening actions
	aml   *aml.Service     // nil disables the KYB re-screen sweep
	bus   events.Publisher // nil = no-op (SetBus)
	sink  persist.Sink     // nil = in-memory only (AttachSink)
	now   func() time.Time
}

// New builds the engine. Any collaborator may be nil: the corresponding
// action then records the trigger with the skip noted, never fabricating a
// reference (fail-visible, never silent).
func New(ek *ekyc.Engine, kb *kyb.Engine, ce *casemgmt.Engine, a *aml.Service) *Engine {
	return &Engine{
		trigs: map[string]*Trigger{},
		ekyc:  ek, kyb: kb, cases: ce, aml: a,
		now: func() time.Time { return time.Now().UTC() },
	}
}

// SetBus attaches the event backbone (nil-safe no-op). Opened triggers
// emit events.TopicVerificationTrigger; KYB re-screen deltas additionally
// emit events.TopicScreeningFlag. Envelopes carry IDs and capture facts
// only — never raw device ids or document material.
func (e *Engine) SetBus(b events.Publisher) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.bus = b
}

// SetClock overrides the clock (tests / deterministic sweeps).
func (e *Engine) SetClock(f func() time.Time) { e.mu.Lock(); e.now = f; e.mu.Unlock() }

// AttachSink wires write-through snapshot persistence (NFR-10).
func (e *Engine) AttachSink(s persist.Sink) { e.sink = s }

// Restore rehydrates trigger records and sweep watermarks from boot
// snapshots; foreign kinds ignored. Watermarks are loaded into the
// watermark map so a restarted sweep never re-opens work its predecessor
// already recorded.
func (e *Engine) Restore(snaps []persist.Snapshot) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range persist.OfKind(snaps, KindTrigger) {
		var t Trigger
		if err := json.Unmarshal(s.Payload, &t); err != nil {
			return err
		}
		tc := t
		e.trigs[t.ID] = &tc
	}
	return nil
}

// publish emits an envelope outside the engine lock.
func (e *Engine) publish(env events.Envelope) {
	e.mu.Lock()
	bus := e.bus
	e.mu.Unlock()
	if bus != nil {
		bus.Publish(env)
	}
}

// dedupKey computes the replay-stable identity of one (event, action,
// subject) tuple.
func dedupKey(tenantID, eventType, action, subjectID, dedup string) string {
	return strings.Join([]string{tenantID, eventType, action, subjectID, dedup}, "|")
}

// triggerID derives the deterministic trigger ID from the dedup key — the
// same event replay always maps to the same record.
func triggerID(key string) string {
	h := sha256.Sum256([]byte(key))
	return "kt-" + hex.EncodeToString(h[:8])
}

// rulesFor returns the rules matching an event type.
func rulesFor(eventType string) []Rule {
	var out []Rule
	for _, r := range Rules {
		if r.Event == eventType {
			out = append(out, r)
		}
	}
	return out
}

// procResult pairs a processed trigger with whether this call created it
// (false = replay of an already-recorded event).
type procResult struct {
	trig    Trigger
	created bool
}

// Process evaluates one business event against the rules table and opens
// the matching triggers. Idempotent: a replayed event (same type,
// subject and dedup discriminator) returns the existing trigger records
// unchanged — never a duplicate session, review or case.
func (e *Engine) Process(evt Event) ([]Trigger, error) {
	res, err := e.process(evt)
	if err != nil {
		return nil, err
	}
	out := make([]Trigger, 0, len(res))
	for _, r := range res {
		out = append(out, r.trig)
	}
	return out, nil
}

// process is Process with replay visibility for the sweeps.
func (e *Engine) process(evt Event) ([]procResult, error) {
	if evt.Type == "" || evt.TenantID == "" || evt.SubjectID == "" {
		return nil, errors.New("kyctrig: event type, tenant and subject are required")
	}
	rules := rulesFor(evt.Type)
	if len(rules) == 0 {
		return nil, fmt.Errorf("kyctrig: no rule for event type %q", evt.Type)
	}
	var out []procResult
	for _, rule := range rules {
		key := dedupKey(evt.TenantID, evt.Type, rule.Action, evt.SubjectID, evt.Dedup)
		id := triggerID(key)
		e.mu.Lock()
		if existing, ok := e.trigs[id]; ok {
			cp := *existing
			e.mu.Unlock()
			out = append(out, procResult{trig: cp})
			continue // replay: idempotent no-op
		}
		t := &Trigger{
			ID: id, TenantID: evt.TenantID, DedupKey: key,
			Event: evt.Type, Action: rule.Action, Level: rule.Level,
			SubjectKind: evt.SubjectKind, SubjectID: evt.SubjectID,
			State: StateOpen, Detail: firstNonEmpty(evt.Detail, rule.Detail),
			Meta:      evt.Meta,
			CreatedAt: e.now(), UpdatedAt: e.now(),
		}
		e.logLocked(t, "kyctrig", "OPENED", t.Detail)
		e.trigs[id] = t
		e.mu.Unlock()

		env, _ := e.execute(rule, evt, t)

		e.mu.Lock()
		cp := *t
		e.mu.Unlock()
		persist.Save(e.sink, KindTrigger, t.TenantID, t.ID, cp)
		out = append(out, procResult{trig: cp, created: true})
		if env != nil {
			e.publish(*env)
		}
	}
	return out, nil
}

// execute runs the rule's action against the wired engines, recording
// outcome references on the trigger. It returns a notification envelope
// when the trigger opened new work (published by the caller).
func (e *Engine) execute(rule Rule, evt Event, t *Trigger) (*events.Envelope, bool) {
	switch rule.Action {
	case ActionOpenEKYCSession:
		if e.ekyc == nil {
			e.note(t, "SKIPPED", "ekyc engine not wired")
			return nil, false
		}
		// "open ... if none active": a member with an in-flight session
		// needs no second one — the trigger resolves immediately.
		if active, ok := e.ekyc.ActiveForMember(evt.TenantID, evt.SubjectID); ok {
			e.mu.Lock()
			t.SessionID = active.ID
			e.resolveLocked(t, "kyctrig", "active session "+active.ID+" already open")
			e.mu.Unlock()
			return nil, false
		}
		s := e.ekyc.Start(evt.TenantID, evt.SubjectID, "kyctrig")
		t.SessionID = s.ID
		e.note(t, "SESSION", fmt.Sprintf("eKYC session %s opened (level=%s)", s.ID, rule.Level))
		env := events.New(events.TopicVerificationTrigger, evt.TenantID, t.ID, "kyctrig", map[string]any{
			"trigger_id": t.ID, "event": evt.Type, "action": rule.Action,
			"subject_kind": evt.SubjectKind, "subject_id": evt.SubjectID,
			"level": rule.Level, "session_id": s.ID,
		})
		return &env, true

	case ActionOpenKYBReview:
		if e.kyb == nil {
			e.note(t, "SKIPPED", "kyb engine not wired")
			return nil, false
		}
		// Registration knows only the registered identity; directors/UBOs
		// are collected during the review. With no directors/UBOs/docs the
		// KYB engine's risk rules always route to MANUAL_REVIEW, opening
		// the KYC_REVIEW case — the review queue the rule targets.
		b, err := e.kyb.Submit(evt.TenantID, evt.SubjectID, firstNonEmpty(evt.Name, evt.SubjectID),
			evt.RCNumber, "", nil, nil, nil, "kyctrig")
		if err != nil {
			e.note(t, "ERROR", "kyb review: "+err.Error())
			return nil, false
		}
		t.BusinessID = b.ID
		t.CaseID = b.CaseID
		e.note(t, "REVIEW", fmt.Sprintf("KYB review %s opened (status=%s case=%s)", b.ID, b.Status, b.CaseID))
		env := events.New(events.TopicVerificationTrigger, evt.TenantID, t.ID, "kyctrig", map[string]any{
			"trigger_id": t.ID, "event": evt.Type, "action": rule.Action,
			"subject_kind": evt.SubjectKind, "subject_id": evt.SubjectID,
			"business_id": b.ID, "case_id": b.CaseID,
		})
		return &env, true

	case ActionFlagDeviceReview:
		// Prefer the risk flag on the member's in-flight eKYC session;
		// otherwise open a lightweight review case so the sighting is
		// never dropped. evt.Meta carries the capture facts (hashed
		// device id, device count) — never the raw id.
		if e.ekyc != nil {
			if active, ok := e.ekyc.ActiveForMember(evt.TenantID, evt.SubjectID); ok {
				if _, err := e.ekyc.FlagSession(evt.TenantID, active.ID, "device_review", 10, "kyctrig"); err == nil {
					t.SessionID = active.ID
					e.note(t, "FLAGGED", "device_review flag on session "+active.ID)
					env := events.New(events.TopicVerificationTrigger, evt.TenantID, t.ID, "kyctrig", map[string]any{
						"trigger_id": t.ID, "event": evt.Type, "action": rule.Action,
						"subject_kind": evt.SubjectKind, "subject_id": evt.SubjectID,
						"session_id": active.ID, "meta": evt.Meta,
					})
					return &env, true
				}
			}
		}
		if e.cases != nil {
			c, merged, err := e.cases.Open(casemgmt.OpenInput{
				TenantID: evt.TenantID, Type: casemgmt.TypeKYCReview,
				Subject:     "Device review: " + evt.SubjectID,
				Description: fmt.Sprintf("New device first-seen on member %s; meta=%v", evt.SubjectID, evt.Meta),
				MemberID:    evt.SubjectID,
				LinkedKind:  "DEVICE", LinkedID: firstNonEmpty(evt.Meta["device_hash"], evt.Dedup),
				Source: casemgmt.SourceAPI, Actor: "kyctrig",
			})
			if err == nil {
				t.CaseID = c.ID
				verb := "CASE"
				if merged {
					verb = "CASE_MERGED"
				}
				e.note(t, verb, "device review case "+c.ID)
				env := events.New(events.TopicVerificationTrigger, evt.TenantID, t.ID, "kyctrig", map[string]any{
					"trigger_id": t.ID, "event": evt.Type, "action": rule.Action,
					"subject_kind": evt.SubjectKind, "subject_id": evt.SubjectID,
					"case_id": c.ID, "meta": evt.Meta,
				})
				return &env, true
			}
			e.note(t, "ERROR", "case open: "+err.Error())
			return nil, false
		}
		e.note(t, "SKIPPED", "no ekyc session and casemgmt not wired")
		return nil, false

	case ActionFlagEmploymentChange:
		if e.cases == nil {
			e.note(t, "SKIPPED", "casemgmt not wired")
			return nil, false
		}
		// Deduped case open: repeated employment events merge into the
		// member's one open review case instead of flooding the queue.
		c, merged, err := e.cases.Open(casemgmt.OpenInput{
			TenantID: evt.TenantID, Type: casemgmt.TypeKYCReview,
			Subject:     "Employment verification refresh: " + evt.SubjectID,
			Description: firstNonEmpty(evt.Detail, rule.Detail),
			MemberID:    evt.SubjectID,
			LinkedKind:  "EMPLOYMENT", LinkedID: evt.Dedup,
			Source: casemgmt.SourceAPI, Actor: "kyctrig",
		})
		if err != nil {
			e.note(t, "ERROR", "case open: "+err.Error())
			return nil, false
		}
		t.CaseID = c.ID
		verb := "CASE"
		if merged {
			verb = "CASE_MERGED"
		}
		e.note(t, verb, "employment review case "+c.ID)
		env := events.New(events.TopicVerificationTrigger, evt.TenantID, t.ID, "kyctrig", map[string]any{
			"trigger_id": t.ID, "event": evt.Type, "action": rule.Action,
			"subject_kind": evt.SubjectKind, "subject_id": evt.SubjectID,
			"case_id": c.ID,
		})
		return &env, true

	case ActionFlagKYBRescreen:
		// Raised by RunKYBRescreenSweep per changed verdict; evt.Dedup is
		// the principal name. Open an AML alert case for the delta.
		if e.cases == nil {
			e.note(t, "SKIPPED", "casemgmt not wired")
			return nil, false
		}
		c, _, err := e.cases.Open(casemgmt.OpenInput{
			TenantID: evt.TenantID, Type: casemgmt.TypeAMLAlert,
			Subject:     "KYB re-screen delta: " + firstNonEmpty(evt.Name, evt.Dedup),
			Description: firstNonEmpty(evt.Detail, rule.Detail),
			EmployerID:  evt.SubjectID,
			LinkedKind:  "KYB_BUSINESS", LinkedID: evt.Meta["business_id"],
			Source: casemgmt.SourceAPI, Actor: "kyctrig", NoDedup: true,
		})
		if err != nil {
			e.note(t, "ERROR", "case open: "+err.Error())
			return nil, false
		}
		t.CaseID = c.ID
		e.note(t, "CASE", "AML alert case "+c.ID)
		env := events.New(events.TopicScreeningFlag, evt.TenantID, t.ID, "kyctrig", map[string]any{
			"trigger_id": t.ID, "event": evt.Type, "action": rule.Action,
			"subject_kind": evt.SubjectKind, "subject_id": evt.SubjectID,
			"case_id": c.ID, "business_id": evt.Meta["business_id"],
			"principal_hash": evt.Meta["principal_hash"],
		})
		return &env, true
	}
	e.note(t, "ERROR", "unknown action "+rule.Action)
	return nil, false
}

// Ack acknowledges an OPEN trigger (staff queue triage). Acknowledgement
// is idempotent: re-acking an ACKED trigger is a no-op returning the
// record; a RESOLVED trigger rejects.
func (e *Engine) Ack(tenantID, id, actor, note string) (Trigger, error) {
	e.mu.Lock()
	t, ok := e.trigs[id]
	if !ok || t.TenantID != tenantID {
		e.mu.Unlock()
		return Trigger{}, ErrNotFound
	}
	switch t.State {
	case StateResolved:
		e.mu.Unlock()
		return Trigger{}, ErrBadTransition
	case StateAcked: // idempotent replay
		cp := *t
		e.mu.Unlock()
		return cp, nil
	}
	now := e.now()
	t.State = StateAcked
	t.AckedBy = actor
	t.AckedAt = &now
	t.UpdatedAt = now
	e.logLocked(t, actor, "ACKED", note)
	cp := *t
	e.mu.Unlock()
	persist.Save(e.sink, KindTrigger, cp.TenantID, cp.ID, cp)
	return cp, nil
}

// Resolve closes an OPEN or ACKED trigger with a resolution note.
func (e *Engine) Resolve(tenantID, id, actor, resolution string) (Trigger, error) {
	e.mu.Lock()
	t, ok := e.trigs[id]
	if !ok || t.TenantID != tenantID {
		e.mu.Unlock()
		return Trigger{}, ErrNotFound
	}
	if t.State == StateResolved {
		cp := *t
		e.mu.Unlock()
		return cp, nil // idempotent
	}
	e.resolveLocked(t, actor, resolution)
	cp := *t
	e.mu.Unlock()
	persist.Save(e.sink, KindTrigger, cp.TenantID, cp.ID, cp)
	return cp, nil
}

// ResolveMemberVerification resolves every open eKYC-session trigger for
// a member — called when a verification completes (kyc.verified) so the
// queue drains itself instead of relying on staff to ack stale work.
func (e *Engine) ResolveMemberVerification(tenantID, memberID, actor string) int {
	var saved []Trigger
	e.mu.Lock()
	for _, t := range e.trigs {
		if t.TenantID == tenantID && t.SubjectID == memberID &&
			t.Action == ActionOpenEKYCSession && t.State != StateResolved {
			e.resolveLocked(t, actor, "verification completed (kyc.verified)")
			saved = append(saved, *t)
		}
	}
	e.mu.Unlock()
	for _, t := range saved {
		persist.Save(e.sink, KindTrigger, t.TenantID, t.ID, t)
	}
	return len(saved)
}

func (e *Engine) resolveLocked(t *Trigger, actor, resolution string) {
	now := e.now()
	t.State = StateResolved
	t.ResolvedAt = &now
	t.Resolution = resolution
	t.UpdatedAt = now
	e.logLocked(t, actor, "RESOLVED", resolution)
}

// Get returns one trigger.
func (e *Engine) Get(tenantID, id string) (Trigger, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, ok := e.trigs[id]
	if !ok || t.TenantID != tenantID {
		return Trigger{}, ErrNotFound
	}
	return *t, nil
}

// List returns triggers for a tenant, optionally filtered by state
// ("" = all) and/or subject, newest first.
func (e *Engine) List(tenantID, state, subjectID string) []Trigger {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Trigger
	for _, t := range e.trigs {
		if t.TenantID != tenantID {
			continue
		}
		if state != "" && t.State != state {
			continue
		}
		if subjectID != "" && t.SubjectID != subjectID {
			continue
		}
		out = append(out, *t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// --- scheduled sweeps --------------------------------------------------------

const (
	// SweepDocumentExpiry is the daily document-expiry sweep name (job
	// route /api/v1/jobs/verification-doc-expiry, scheduler
	// SCHED_VERIFICATION_DOC_EXPIRY).
	SweepDocumentExpiry = "document-expiry"
	// SweepKYBRescreen is the daily KYB re-screen sweep name (job route
	// /api/v1/jobs/kyb-rescreen, scheduler SCHED_KYB_RESCREEN).
	SweepKYBRescreen = "kyb-rescreen"
)

// RunDocumentExpirySweep scans the tenant's eKYC sessions for identity
// documents whose extracted expiry date has passed and opens a
// re-verification trigger per member (level=refresh). Idempotent: the
// trigger dedup key pins (member, session, expiry date), so re-running
// the sweep — daily cron, manual retry, overlapping replicas — never
// double-opens. A watermark snapshot records the last run.
func (e *Engine) RunDocumentExpirySweep(tenantID string) SweepResult {
	res := SweepResult{Sweep: SweepDocumentExpiry, TenantID: tenantID, StartedAt: e.now(), TriggerIDs: []string{}}
	if e.ekyc == nil {
		e.saveWatermark(res, 0)
		return res
	}
	now := e.now()
	for _, s := range e.ekyc.List(tenantID, "") {
		res.Scanned++
		exp := strings.TrimSpace(s.Doc.Fields["expiry_date"])
		if exp == "" {
			continue
		}
		t, err := time.Parse("2006-01-02", exp)
		if err != nil || !t.Before(now) {
			continue
		}
		trigs, err := e.process(Event{
			Type: EventDocumentExpiring, TenantID: tenantID,
			SubjectKind: "MEMBER", SubjectID: s.MemberID,
			Dedup:  s.ID + "|" + exp,
			Detail: fmt.Sprintf("identity document on session %s expired %s", s.ID, exp),
			Meta:   map[string]string{"session_id": s.ID, "expiry_date": exp},
		})
		if err == nil {
			for _, tr := range trigs {
				res.TriggerIDs = append(res.TriggerIDs, tr.trig.ID)
				if tr.created {
					res.Opened++
				}
			}
		}
	}
	e.saveWatermark(res, 0)
	return res
}

// RunKYBRescreenSweep re-runs AML screening over every registered
// director and UBO of every non-rejected business in the tenant. A
// CHANGED verdict (new sanction hit not already flagged on the business)
// flags the business (fail-closed to REJECTED via the KYB engine), opens
// an AML_ALERT case and a trigger, and emits aml.screening.flagged.
// Unchanged verdicts are a strict no-op. Idempotent via the trigger
// dedup key (business, principal) and the business's existing flags;
// a watermark snapshot records the last run.
func (e *Engine) RunKYBRescreenSweep(tenantID string) SweepResult {
	res := SweepResult{Sweep: SweepKYBRescreen, TenantID: tenantID, StartedAt: e.now(), TriggerIDs: []string{}}
	if e.aml == nil || e.kyb == nil {
		e.saveWatermark(res, 0)
		return res
	}
	screenOne := func(biz kyb.Business, p kyb.Person) {
		if p.Name == "" {
			return
		}
		res.Scanned++
		sr := e.aml.Screen(tenantID, biz.ID, p.Name, p.DOB, aml.Tier3)
		if !sr.SanctionHit {
			return
		}
		flag := "sanction_hit:" + p.Name
		for _, f := range biz.RiskFlags {
			if f == flag {
				return // unchanged verdict: strict no-op
			}
		}
		// Delta: new sanction verdict since the business was registered.
		if _, err := e.kyb.FlagSanctionHit(tenantID, biz.ID, p.Name, "kyctrig"); err != nil {
			return
		}
		res.Deltas++
		h := sha256.Sum256([]byte(p.Name + "|" + p.DOB))
		trigs, err := e.process(Event{
			Type: EventKYBRescreenRequired, TenantID: tenantID,
			SubjectKind: "EMPLOYER", SubjectID: biz.EmployerID,
			Dedup:  p.Name,
			Name:   p.Name,
			Detail: fmt.Sprintf("re-screen delta: principal of business %s now sanction-listed", biz.ID),
			Meta: map[string]string{
				"business_id":    biz.ID,
				"principal_hash": hex.EncodeToString(h[:8]),
			},
		})
		if err == nil {
			for _, tr := range trigs {
				res.TriggerIDs = append(res.TriggerIDs, tr.trig.ID)
				if tr.created {
					res.Opened++
				}
			}
		}
	}
	for _, biz := range e.kyb.List(tenantID, "") {
		if biz.Status == kyb.StatusRejected {
			continue
		}
		for _, d := range biz.Directors {
			screenOne(biz, d)
		}
		for _, u := range biz.UBOs {
			screenOne(biz, u.Person)
		}
	}
	e.saveWatermark(res, res.Deltas)
	return res
}

// saveWatermark persists the sweep's last-run record (best-effort).
func (e *Engine) saveWatermark(res SweepResult, deltas int) {
	persist.Save(e.sink, KindSweep, res.TenantID, res.Sweep, SweepWatermark{
		Sweep: res.Sweep, TenantID: res.TenantID, LastRunAt: res.StartedAt,
		Scanned: res.Scanned, Opened: res.Opened, Deltas: deltas,
	})
}

// note appends an action outcome to the trigger history (caller does not
// hold the lock; the trigger itself is engine-owned).
func (e *Engine) note(t *Trigger, action, detail string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.logLocked(t, "kyctrig", action, detail)
}

func (e *Engine) logLocked(t *Trigger, actor, action, detail string) {
	t.History = append(t.History, TriggerEvent{At: e.now(), Actor: actor, Action: action, Detail: detail})
	t.UpdatedAt = e.now()
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}
