// Package coop implements the Wave 33 Track 2 union-anchored group
// micropension engine for the informal sector — market unions, okada/keke
// cooperatives and trade associations whose members earn daily cash and
// cannot carry a formal monthly payroll schedule.
//
// Model: a UNION (the cooperative the PFA contracts with) anchors a
// roster of MEMBERS, each with a contracted weekly micro-contribution
// (₦200–₦50,000 — the informal-sector band, bounded in the engine AND by
// a DB CHECK). On each market week the engine generates one micro-debit
// per ACTIVE member, posting Dr custody-cash / Cr member-rsa through the
// ledgerswitch.Backend (the same money path every member-svc flow uses,
// so TigerBeetle/Postgres switching is transparent). Every attempt —
// POSTED, FAILED or SKIPPED — is recorded in the WORM coop_debit_run
// table with a deterministic ledger reference
// "coop:debit:{unionID}:{memberRef}:{weekStart}", which makes a re-run of
// the same week idempotent end to end (engine dedupe + ledger ref-scan +
// the UNIQUE constraint in db/migrations/0045_coop_unions.sql).
//
// Governance: suspending a union halts FUTURE debits only — history is
// never deleted (the debit run is WORM money truth). Member onboarding
// goes through an injected MemberVerifier (existence + consent against
// the member registry; wired by cmd/member-svc, faked in tests) so a
// union admin can never attach a non-existent or non-consenting RSA.
//
// All money is integer kobo (DA-03, internal/money). Durability is the
// house write-through pattern (see persist.go — nil-safe repo, DB-wins
// restore), mirroring internal/accrued and internal/agents.
package coop

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/money"
)

// UnionStatus is the union lifecycle state.
type UnionStatus string

const (
	// UnionActive: the union is in good standing; debits are generated.
	UnionActive UnionStatus = "ACTIVE"
	// UnionSuspended: debits are halted (compliance / ops hold); the
	// union, its roster and its history are fully preserved.
	UnionSuspended UnionStatus = "SUSPENDED"
)

// MemberStatus is the membership lifecycle state.
type MemberStatus string

const (
	// MemberActive: the member is debited every market week.
	MemberActive MemberStatus = "ACTIVE"
	// MemberPaused: the member keeps membership and history but is
	// skipped in debit runs (reason recorded).
	MemberPaused MemberStatus = "PAUSED"
	// MemberExited: terminal — never debited again; history preserved.
	MemberExited MemberStatus = "EXITED"
)

// DebitStatus is the outcome of one weekly debit attempt.
type DebitStatus string

const (
	// DebitPosted: the ledger accepted the entry.
	DebitPosted DebitStatus = "POSTED"
	// DebitFailed: the posting was attempted and rejected by the ledger.
	DebitFailed DebitStatus = "FAILED"
	// DebitSkipped: no posting was attempted (paused member etc.) — the
	// reason is recorded so the collection audit trail is complete.
	DebitSkipped DebitStatus = "SKIPPED"
)

// Weekly contribution band (kobo): ₦200 – ₦50,000. Enforced here AND by
// the coop_member CHECK constraint (0045).
const (
	MinWeeklyKobo = money.Kobo(20000)
	MaxWeeklyKobo = money.Kobo(5000000)
)

// Validation / lifecycle errors (mapped to HTTP at the route layer).
var (
	ErrUnionNotFound      = errors.New("coop: union not found")
	ErrUnionSuspended     = errors.New("coop: union is SUSPENDED — debits halted")
	ErrUnionNameRequired  = errors.New("coop: union name is required")
	ErrMemberRefRequired  = errors.New("coop: member_ref is required")
	ErrBadWeeklyAmount    = errors.New("coop: weekly_amount_kobo must be in [20000, 5000000] (₦200–₦50,000)")
	ErrNoProspects        = errors.New("coop: at least one prospect is required")
	ErrBadWeekStart       = errors.New("coop: week_start must be a valid YYYY-MM-DD date")
	ErrLedgerUnconfigured = errors.New("coop: ledger backend not configured")
)

// Union is the cooperative master record (coop_union).
type Union struct {
	TenantID   string      `json:"tenant_id"`
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Sector     string      `json:"sector"` // e.g. MARKET_TRADERS, TRANSPORT, ARTISAN
	State      string      `json:"state"`
	LGA        string      `json:"lga"`
	AdminName  string      `json:"admin_name"`
	AdminPhone string      `json:"admin_phone"`
	Status     UnionStatus `json:"status"`
	CreatedAt  time.Time   `json:"created_at"`
	UpdatedAt  time.Time   `json:"updated_at"`
}

// Member is one roster entry (coop_member). MemberRef is the member's RSA
// PIN / registry reference — the same identifier the money path uses to
// address the member-rsa ledger account.
type Member struct {
	TenantID         string       `json:"tenant_id"`
	UnionID          string       `json:"union_id"`
	MemberRef        string       `json:"member_ref"`
	WeeklyAmountKobo money.Kobo   `json:"weekly_amount_kobo"`
	Status           MemberStatus `json:"status"`
	JoinedAt         time.Time    `json:"joined_at"`
	UpdatedAt        time.Time    `json:"updated_at"`
}

// DebitRun is one weekly debit attempt (coop_debit_run, WORM).
type DebitRun struct {
	TenantID   string      `json:"tenant_id"`
	UnionID    string      `json:"union_id"`
	WeekStart  string      `json:"week_start"` // YYYY-MM-DD (market-week anchor)
	MemberRef  string      `json:"member_ref"`
	AmountKobo money.Kobo  `json:"amount_kobo"`
	LedgerRef  string      `json:"ledger_ref"`
	Status     DebitStatus `json:"status"`
	Reason     string      `json:"reason,omitempty"`
	CreatedAt  time.Time   `json:"created_at"`
}

// Prospect is one bulk-onboarding input row.
type Prospect struct {
	MemberRef        string     `json:"member_ref"`
	WeeklyAmountKobo money.Kobo `json:"weekly_amount_kobo"`
}

// OnboardResult is the per-row outcome of a bulk onboarding request.
type OnboardResult struct {
	MemberRef string `json:"member_ref"`
	Status    string `json:"status"` // ONBOARDED | DUPLICATE | REJECTED
	Reason    string `json:"reason,omitempty"`
}

// Onboarded / Duplicate / Rejected row outcomes.
const (
	OnboardOnboarded = "ONBOARDED"
	OnboardDuplicate = "DUPLICATE"
	OnboardRejected  = "REJECTED"
)

// MemberVerifier is the existence + consent seam against the member
// registry: a union admin may only roster a real, consented RSA holder.
// cmd/member-svc wires the live registry; hermetic tests fake it.
type MemberVerifier interface {
	// VerifyMember reports whether memberRef resolves to a known member
	// eligible for union micropension debits. An error fails the row
	// CLOSED (rejected) — unknown linkage is never onboarded.
	VerifyMember(ctx context.Context, tenantID, memberRef string) (bool, error)
}

// DebitSummary is the outcome of one GenerateWeeklyDebits run.
type DebitSummary struct {
	TenantID      string     `json:"tenant_id"`
	UnionID       string     `json:"union_id"`
	WeekStart     string     `json:"week_start"`
	Posted        int        `json:"posted"`
	Failed        int        `json:"failed"`
	Skipped       int        `json:"skipped"`
	CollectedKobo money.Kobo `json:"collected_kobo"`
	Runs          []DebitRun `json:"runs"`
}

// Dashboard is the per-union staff view: roster mix, weekly expectation
// and collection performance over the recorded (WORM) debit runs.
type Dashboard struct {
	TenantID           string      `json:"tenant_id"`
	UnionID            string      `json:"union_id"`
	UnionName          string      `json:"union_name"`
	UnionStatus        UnionStatus `json:"union_status"`
	MembersActive      int         `json:"members_active"`
	MembersPaused      int         `json:"members_paused"`
	MembersExited      int         `json:"members_exited"`
	WeeklyExpectedKobo money.Kobo  `json:"weekly_expected_kobo"` // sum of ACTIVE members' contracted amounts
	AttemptedKobo      money.Kobo  `json:"attempted_kobo"`       // POSTED + FAILED sums over recorded runs
	CollectedKobo      money.Kobo  `json:"collected_kobo"`       // POSTED sums over recorded runs
	// CollectionRateBps is collected/attempted in basis points; 0 when
	// nothing has been attempted yet (no vacuous 100%).
	CollectionRateBps int64 `json:"collection_rate_bps"`
	RunsPosted        int   `json:"runs_posted"`
	RunsFailed        int   `json:"runs_failed"`
	RunsSkipped       int   `json:"runs_skipped"`
}

// Engine is the in-memory union micropension engine with write-through
// durability (persist.go). Construct with NewEngine; the ledger backend
// is the ledgerswitch.Backend money path (nil-safe: debit runs fail
// closed with DebitFailed until a backend is attached).
type Engine struct {
	mu       sync.Mutex
	unions   map[string]map[string]Union             // tenant -> unionID -> Union
	members  map[string]map[string]map[string]Member // tenant -> unionID -> memberRef -> Member
	runs     map[string]map[string]DebitRun          // tenant -> ledgerRef -> DebitRun
	restored map[string]bool
	seq      int
	backend  ledgerswitch.Backend
	verifier MemberVerifier
	repo     Repo
	now      func() time.Time
}

// NewEngine builds the engine. backend is the money path (may be nil —
// SetBackend wires it later, mirroring the ispo.SetLedger idempotent
// wiring convention); verifier is the member existence/consent seam (may
// be nil — onboarding then fails closed per row).
func NewEngine(backend ledgerswitch.Backend, verifier MemberVerifier) *Engine {
	return &Engine{
		unions:   map[string]map[string]Union{},
		members:  map[string]map[string]map[string]Member{},
		runs:     map[string]map[string]DebitRun{},
		restored: map[string]bool{},
		backend:  backend,
		verifier: verifier,
		now:      time.Now,
	}
}

// SetBackend (re)wires the money backend — idempotent, mirroring
// ispo.SetLedger so the route layer can re-wire when tests/builds
// construct deps directly.
func (e *Engine) SetBackend(b ledgerswitch.Backend) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.backend = b
}

// SetVerifier (re)wires the member existence/consent seam.
func (e *Engine) SetVerifier(v MemberVerifier) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.verifier = v
}

// DebitRef is the deterministic idempotency reference for one
// (union, member, week) debit — the ledger's dedupe key and the
// coop_debit_run unique business key.
func DebitRef(unionID, memberRef, weekStart string) string {
	return "coop:debit:" + unionID + ":" + memberRef + ":" + weekStart
}

// rsaAccountID is the member's RSA liability account — the same
// convention as cmd/member-svc's rsaAccount().
func rsaAccountID(memberRef string) string { return "member-rsa:" + memberRef }

// custodyCashID is the tenant-level custody cash asset account (same
// convention as openMemberAccounts in cmd/member-svc).
const custodyCashID = "custody-cash"

// --- union CRUD + lifecycle ------------------------------------------------

// CreateUnionInput carries the staff-supplied union registration fields.
type CreateUnionInput struct {
	Name       string `json:"name"`
	Sector     string `json:"sector"`
	State      string `json:"state"`
	LGA        string `json:"lga"`
	AdminName  string `json:"admin_name"`
	AdminPhone string `json:"admin_phone"`
}

// CreateUnion registers a new ACTIVE union.
func (e *Engine) CreateUnion(tenant string, in CreateUnionInput) (Union, error) {
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return Union{}, ErrUnionNameRequired
	}
	e.mu.Lock()
	e.seq++
	u := Union{
		TenantID:   tenant,
		ID:         "cu-" + strconv.Itoa(e.seq),
		Name:       name,
		Sector:     strings.TrimSpace(in.Sector),
		State:      strings.TrimSpace(in.State),
		LGA:        strings.TrimSpace(in.LGA),
		AdminName:  strings.TrimSpace(in.AdminName),
		AdminPhone: strings.TrimSpace(in.AdminPhone),
		Status:     UnionActive,
		CreatedAt:  e.now().UTC(),
	}
	u.UpdatedAt = u.CreatedAt
	tm := e.unions[tenant]
	if tm == nil {
		tm = map[string]Union{}
		e.unions[tenant] = tm
	}
	tm[u.ID] = u
	e.mu.Unlock()
	e.writeThroughUnion(u)
	return u, nil
}

// GetUnion returns one union.
func (e *Engine) GetUnion(tenant, unionID string) (Union, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	u, ok := e.unions[tenant][unionID]
	if !ok {
		return Union{}, ErrUnionNotFound
	}
	return u, nil
}

// ListUnions returns the tenant's unions, oldest first (stable id order).
func (e *Engine) ListUnions(tenant string) []Union {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Union, 0, len(e.unions[tenant]))
	for _, u := range e.unions[tenant] {
		out = append(out, u)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// SuspendUnion suspends a union: future debit runs halt (GenerateWeeklyDebits
// fails closed) but the union, roster and full debit history are preserved.
// Re-suspending is idempotent.
func (e *Engine) SuspendUnion(tenant, unionID string) (Union, error) {
	e.mu.Lock()
	u, ok := e.unions[tenant][unionID]
	if !ok {
		e.mu.Unlock()
		return Union{}, ErrUnionNotFound
	}
	u.Status = UnionSuspended
	u.UpdatedAt = e.now().UTC()
	e.unions[tenant][unionID] = u
	e.mu.Unlock()
	e.writeThroughUnion(u)
	return u, nil
}

// ReactivateUnion returns a suspended union to ACTIVE (the suspension was
// an ops hold, not a deletion).
func (e *Engine) ReactivateUnion(tenant, unionID string) (Union, error) {
	e.mu.Lock()
	u, ok := e.unions[tenant][unionID]
	if !ok {
		e.mu.Unlock()
		return Union{}, ErrUnionNotFound
	}
	u.Status = UnionActive
	u.UpdatedAt = e.now().UTC()
	e.unions[tenant][unionID] = u
	e.mu.Unlock()
	e.writeThroughUnion(u)
	return u, nil
}

// --- bulk onboarding ---------------------------------------------------------

// OnboardMembers rosters a batch of prospects into a union. Each row is
// validated independently (amount band, member_ref, verifier existence +
// consent); duplicates are skipped IDEMPOTENTLY (a re-upload of the same
// roster is a no-op, never an error); rejected rows carry the reason.
// The batch never fails wholesale on a bad row — per-row results are the
// contract. ErrUnionNotFound / ErrNoProspects fail the whole call.
func (e *Engine) OnboardMembers(ctx context.Context, tenant, unionID string, prospects []Prospect) ([]OnboardResult, error) {
	if len(prospects) == 0 {
		return nil, ErrNoProspects
	}
	e.mu.Lock()
	_, ok := e.unions[tenant][unionID]
	e.mu.Unlock()
	if !ok {
		return nil, ErrUnionNotFound
	}
	results := make([]OnboardResult, 0, len(prospects))
	for _, p := range prospects {
		ref := strings.TrimSpace(p.MemberRef)
		res := OnboardResult{MemberRef: ref}
		switch {
		case ref == "":
			res.Status, res.Reason = OnboardRejected, ErrMemberRefRequired.Error()
		case p.WeeklyAmountKobo < MinWeeklyKobo || p.WeeklyAmountKobo > MaxWeeklyKobo:
			res.Status, res.Reason = OnboardRejected, ErrBadWeeklyAmount.Error()
		default:
			res = e.onboardOne(ctx, tenant, unionID, ref, p.WeeklyAmountKobo)
		}
		results = append(results, res)
	}
	return results, nil
}

// onboardOne validates + rosters a single prospect (verifier + duplicate
// dedupe). Duplicate includes REACTIVATING an EXITED member? No — exited
// is terminal for that membership row; a genuine re-join is a new
// operational decision, so an EXITED row reports DUPLICATE and staff must
// be deliberate (keeps the audit trail unambiguous).
func (e *Engine) onboardOne(ctx context.Context, tenant, unionID, ref string, amount money.Kobo) OnboardResult {
	res := OnboardResult{MemberRef: ref}
	e.mu.Lock()
	_, dup := e.members[tenant][unionID][ref]
	e.mu.Unlock()
	if dup {
		res.Status, res.Reason = OnboardDuplicate, "member already rostered in this union"
		return res
	}
	e.mu.Lock()
	v := e.verifier
	e.mu.Unlock()
	if v == nil {
		res.Status, res.Reason = OnboardRejected, "member registry not configured"
		return res
	}
	ok, err := v.VerifyMember(ctx, tenant, ref)
	if err != nil {
		res.Status, res.Reason = OnboardRejected, "member verification failed: "+err.Error()
		return res
	}
	if !ok {
		res.Status, res.Reason = OnboardRejected, "unknown or non-consenting member_ref"
		return res
	}
	m := Member{
		TenantID: tenant, UnionID: unionID, MemberRef: ref,
		WeeklyAmountKobo: amount, Status: MemberActive,
		JoinedAt: e.now().UTC(),
	}
	m.UpdatedAt = m.JoinedAt
	e.mu.Lock()
	um := e.members[tenant]
	if um == nil {
		um = map[string]map[string]Member{}
		e.members[tenant] = um
	}
	rm := um[unionID]
	if rm == nil {
		rm = map[string]Member{}
		um[unionID] = rm
	}
	rm[ref] = m
	e.mu.Unlock()
	e.writeThroughMember(m)
	res.Status = OnboardOnboarded
	return res
}

// SetMemberStatus pauses/resumes/exits a rostered member. EXITED is
// terminal; PAUSED members are skipped (with reason) in debit runs.
func (e *Engine) SetMemberStatus(tenant, unionID, memberRef string, status MemberStatus) (Member, error) {
	switch status {
	case MemberActive, MemberPaused, MemberExited:
	default:
		return Member{}, fmt.Errorf("coop: bad member status %q", status)
	}
	e.mu.Lock()
	m, ok := e.members[tenant][unionID][memberRef]
	if !ok {
		e.mu.Unlock()
		return Member{}, ErrUnionNotFound
	}
	if m.Status == MemberExited && status != MemberExited {
		e.mu.Unlock()
		return Member{}, fmt.Errorf("coop: member %s has EXITED (terminal)", memberRef)
	}
	m.Status = status
	m.UpdatedAt = e.now().UTC()
	e.members[tenant][unionID][memberRef] = m
	e.mu.Unlock()
	e.writeThroughMember(m)
	return m, nil
}

// ListMembers returns a union's roster, member_ref order.
func (e *Engine) ListMembers(tenant, unionID string) []Member {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Member, 0, len(e.members[tenant][unionID]))
	for _, m := range e.members[tenant][unionID] {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].MemberRef < out[j].MemberRef })
	return out
}

// MembershipsOf returns every (union, membership) pair for a member ref
// across the tenant — the member self-service "my unions" view.
func (e *Engine) MembershipsOf(tenant, memberRef string) []Member {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []Member{}
	for unionID, roster := range e.members[tenant] {
		if m, ok := roster[memberRef]; ok {
			out = append(out, m)
			_ = unionID
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UnionID < out[j].UnionID })
	return out
}

// --- market-day micro-debit --------------------------------------------------

// GenerateWeeklyDebits runs one market-week debit for a union: one
// POSTED / FAILED / SKIPPED record per rostered member, idempotent per
// (union, member, week) via the deterministic ledger reference. The
// posting is Dr custody-cash / Cr member-rsa through the ledgerswitch
// backend — the member's contracted weekly micro-contribution sweeping
// from custody into their RSA liability account.
//
// Idempotency layers: (1) the engine's run register (ledger ref key),
// (2) a ref-scan of the ledger journal (crash between Post and record),
// (3) the coop_debit_run UNIQUE constraint (0045). A re-run of the same
// week therefore posts NOTHING twice and returns the already-recorded
// outcome.
func (e *Engine) GenerateWeeklyDebits(ctx context.Context, tenant, unionID string, weekStart time.Time) (DebitSummary, error) {
	if weekStart.IsZero() {
		return DebitSummary{}, ErrBadWeekStart
	}
	week := weekStart.UTC().Format("2006-01-02")
	e.mu.Lock()
	u, ok := e.unions[tenant][unionID]
	e.mu.Unlock()
	if !ok {
		return DebitSummary{}, ErrUnionNotFound
	}
	if u.Status == UnionSuspended {
		return DebitSummary{}, ErrUnionSuspended
	}
	sum := DebitSummary{TenantID: tenant, UnionID: unionID, WeekStart: week, Runs: []DebitRun{}}
	known := e.knownDebitRefs(tenant)
	for _, m := range e.ListMembers(tenant, unionID) {
		ref := DebitRef(unionID, m.MemberRef, week)
		e.mu.Lock()
		run, recorded := e.runs[tenant][ref]
		e.mu.Unlock()
		switch {
		case recorded:
			// Idempotent re-run: reuse the WORM record verbatim.
		case known[ref]:
			// The ledger already holds the entry (crash between Post and
			// record): reconstruct the POSTED record without re-posting.
			run = DebitRun{
				TenantID: tenant, UnionID: unionID, WeekStart: week,
				MemberRef: m.MemberRef, AmountKobo: m.WeeklyAmountKobo,
				LedgerRef: ref, Status: DebitPosted, CreatedAt: e.now().UTC(),
			}
			e.recordRun(run)
		case m.Status == MemberPaused:
			run = DebitRun{
				TenantID: tenant, UnionID: unionID, WeekStart: week,
				MemberRef: m.MemberRef, AmountKobo: 0,
				LedgerRef: ref, Status: DebitSkipped, Reason: "member PAUSED",
				CreatedAt: e.now().UTC(),
			}
			e.recordRun(run)
		case m.Status == MemberExited:
			run = DebitRun{
				TenantID: tenant, UnionID: unionID, WeekStart: week,
				MemberRef: m.MemberRef, AmountKobo: 0,
				LedgerRef: ref, Status: DebitSkipped, Reason: "member EXITED",
				CreatedAt: e.now().UTC(),
			}
			e.recordRun(run)
		default:
			run = e.postDebit(tenant, unionID, week, m, ref)
		}
		switch run.Status {
		case DebitPosted:
			sum.Posted++
			sum.CollectedKobo += run.AmountKobo
		case DebitFailed:
			sum.Failed++
		case DebitSkipped:
			sum.Skipped++
		}
		sum.Runs = append(sum.Runs, run)
	}
	return sum, nil
}

// postDebit attempts the ledger posting for one ACTIVE member and records
// the outcome (POSTED or FAILED) — the failure is data, not silence.
func (e *Engine) postDebit(tenant, unionID, week string, m Member, ref string) DebitRun {
	run := DebitRun{
		TenantID: tenant, UnionID: unionID, WeekStart: week,
		MemberRef: m.MemberRef, AmountKobo: m.WeeklyAmountKobo,
		LedgerRef: ref, CreatedAt: e.now().UTC(),
	}
	e.mu.Lock()
	backend := e.backend
	e.mu.Unlock()
	if backend == nil {
		run.Status = DebitFailed
		run.Reason = ErrLedgerUnconfigured.Error()
		e.recordRun(run)
		return run
	}
	// Idempotent account bootstrap (ErrAccountExist ignored — the same
	// convention as the member-svc money path).
	if err := backend.OpenAccount(ledger.Account{
		ID: custodyCashID, TenantID: tenant, Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN",
	}); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		run.Status = DebitFailed
		run.Reason = "custody account: " + err.Error()
		e.recordRun(run)
		return run
	}
	if err := backend.OpenAccount(ledger.Account{
		ID: rsaAccountID(m.MemberRef), TenantID: tenant, Name: "RSA " + m.MemberRef, Type: ledger.Liability, Currency: "NGN",
	}); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		run.Status = DebitFailed
		run.Reason = "rsa account: " + err.Error()
		e.recordRun(run)
		return run
	}
	_, err := backend.Post(tenant,
		fmt.Sprintf("coop weekly micro-debit %s %s week %s", unionID, m.MemberRef, week),
		ref,
		[]ledger.Posting{
			{AccountID: custodyCashID, Debit: m.WeeklyAmountKobo},
			{AccountID: rsaAccountID(m.MemberRef), Credit: m.WeeklyAmountKobo},
		})
	if err != nil {
		run.Status = DebitFailed
		run.Reason = err.Error()
	} else {
		run.Status = DebitPosted
	}
	e.recordRun(run)
	return run
}

// recordRun inserts the run into the register and writes it through
// (WORM — never updated afterwards).
func (e *Engine) recordRun(run DebitRun) {
	e.mu.Lock()
	tm := e.runs[run.TenantID]
	if tm == nil {
		tm = map[string]DebitRun{}
		e.runs[run.TenantID] = tm
	}
	tm[run.LedgerRef] = run
	e.mu.Unlock()
	e.writeThroughRun(run)
}

// knownDebitRefs scans the ledger journal for coop debit references — the
// crash-recovery dedupe layer (same ref-scan convention as member-svc's
// ledgerReferences).
func (e *Engine) knownDebitRefs(tenant string) map[string]bool {
	out := map[string]bool{}
	e.mu.Lock()
	backend := e.backend
	e.mu.Unlock()
	if backend == nil {
		return out
	}
	for _, en := range backend.Entries() {
		if en.TenantID == tenant && strings.HasPrefix(en.Reference, "coop:debit:") {
			out[en.Reference] = true
		}
	}
	return out
}

// DebitRuns returns the union's recorded debit runs, newest week first
// (then member_ref), optionally bounded to one week ("" = all).
func (e *Engine) DebitRuns(tenant, unionID, week string) []DebitRun {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []DebitRun{}
	for _, r := range e.runs[tenant] {
		if r.UnionID != unionID {
			continue
		}
		if week != "" && r.WeekStart != week {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].WeekStart != out[j].WeekStart {
			return out[i].WeekStart > out[j].WeekStart
		}
		return out[i].MemberRef < out[j].MemberRef
	})
	return out
}

// --- dashboard aggregates ------------------------------------------------------

// Dashboard aggregates one union's roster mix and collection performance.
func (e *Engine) Dashboard(tenant, unionID string) (Dashboard, error) {
	e.mu.Lock()
	u, ok := e.unions[tenant][unionID]
	e.mu.Unlock()
	if !ok {
		return Dashboard{}, ErrUnionNotFound
	}
	d := Dashboard{TenantID: tenant, UnionID: unionID, UnionName: u.Name, UnionStatus: u.Status}
	for _, m := range e.ListMembers(tenant, unionID) {
		switch m.Status {
		case MemberActive:
			d.MembersActive++
			d.WeeklyExpectedKobo += m.WeeklyAmountKobo
		case MemberPaused:
			d.MembersPaused++
		case MemberExited:
			d.MembersExited++
		}
	}
	e.mu.Lock()
	for _, r := range e.runs[tenant] {
		if r.UnionID != unionID {
			continue
		}
		switch r.Status {
		case DebitPosted:
			d.RunsPosted++
			d.CollectedKobo += r.AmountKobo
			d.AttemptedKobo += r.AmountKobo
		case DebitFailed:
			d.RunsFailed++
			d.AttemptedKobo += r.AmountKobo
		case DebitSkipped:
			d.RunsSkipped++
		}
	}
	e.mu.Unlock()
	if d.AttemptedKobo > 0 {
		d.CollectionRateBps = int64(d.CollectedKobo) * 10000 / int64(d.AttemptedKobo)
	}
	return d, nil
}

// TenantDashboards returns the per-union totals for the tenant
// (the staff overview), union id order.
func (e *Engine) TenantDashboards(tenant string) []Dashboard {
	ids := []string{}
	for _, u := range e.ListUnions(tenant) {
		ids = append(ids, u.ID)
	}
	out := make([]Dashboard, 0, len(ids))
	for _, id := range ids {
		d, err := e.Dashboard(tenant, id)
		if err == nil {
			out = append(out, d)
		}
	}
	return out
}
