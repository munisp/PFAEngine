package diaspora

// rail.go — Wave 33 Track 4: the diaspora remittance-to-pension rail.
//
// Diaspora sponsors abroad (UK/US/EU) fund the RSAs of family members in
// Nigeria in FCY (USD/GBP/EUR); the platform books FX at a locked quote
// and credits the RSA in NGN kobo through the ledger (Dr diaspora-float /
// Cr member-rsa:{beneficiary}).
//
// Lifecycle:
//   - Sponsor: registered PENDING_VERIFICATION (ops intake); staff
//     ACTIVATE after the external KYC/AML check clears, or SUSPEND. Only
//     ACTIVE sponsors can link or remit.
//   - Link: a sponsor -> beneficiary-RSA consent edge, created PENDING.
//     The beneficiary (a member, OwnsRSA-gated at the edge) GRANTs
//     consent; REVOKE stops every future remittance but never rewrites
//     history (settled rows stay; in-flight INITIATED rows fail closed).
//   - Quote: an FX rate locked for QuoteTTL (15 min), single-use. No
//     provider configured -> ErrFXUnavailable (fail closed, 503).
//   - Remittance: created INITIATED from a valid quote against a
//     GRANTED link. Funding arrives externally (card/wire) and confirms
//     via the HMAC-verified webhook -> SettleFunded posts the ledger
//     entry under the deterministic reference "diaspora:in:{id}" (a
//     replayed webhook is a no-op). A settlement failure transitions
//     FAILED with NO partial state (the ledger post is one atomic entry).
//     Refund posts the exact reversal (ledger.Reverse semantics:
//     debit/credit swapped, reference "REV:"+original).
//   - Schedule: recurring standing remittances; RunDueSchedules is
//     idempotent per (schedule, due date) and creates remittance rows
//     only — funding is still external.
//
// Money is integer minor units throughout (DA-03): FCY cents/pence,
// NGN kobo, FX rate micros (see fx.go). Write-through durability via the
// attached RailRepo (best-effort, reported via OnError); Restore
// rehydrates per tenant, DB-wins per row.

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// OnError receives absorbed write-through persistence failures (house
// persist.OnError convention): the hot path never breaks on a repo
// failure, but the failure is never silent. Tests replace it to assert.
var OnError = func(err error) { persist.OnError(err) }

var (
	ErrSponsorNotFound     = errors.New("diaspora: sponsor not found")
	ErrSponsorNotActive    = errors.New("diaspora: sponsor is not ACTIVE")
	ErrLinkNotFound        = errors.New("diaspora: link not found")
	ErrDuplicateLink       = errors.New("diaspora: sponsor already linked to this RSA")
	ErrConsentNotGranted   = errors.New("diaspora: beneficiary consent not granted")
	ErrRemittanceNotFound  = errors.New("diaspora: remittance not found")
	ErrQuoteNotFound       = errors.New("diaspora: quote not found")
	ErrQuoteExpired        = errors.New("diaspora: quote expired (15 minute validity)")
	ErrQuoteUsed           = errors.New("diaspora: quote already consumed")
	ErrQuoteMismatch       = errors.New("diaspora: quote does not match the request")
	ErrBadState            = errors.New("diaspora: invalid state transition")
	ErrScheduleNotFound    = errors.New("diaspora: schedule not found")
	ErrBadCadence          = errors.New("diaspora: cadence must be WEEKLY or MONTHLY")
	ErrNoLedger            = errors.New("diaspora: ledger backend not configured")
	ErrWebhookUnconfigured = errors.New("diaspora: funding webhook secret not configured (set DIASPORA_FUNDING_WEBHOOK_SECRET)")
	ErrBadSignature        = errors.New("diaspora: bad webhook signature")
)

// QuoteTTL is the FX quote validity window.
const QuoteTTL = 15 * time.Minute

type SponsorStatus string

const (
	SponsorPending   SponsorStatus = "PENDING_VERIFICATION"
	SponsorActive    SponsorStatus = "ACTIVE"
	SponsorSuspended SponsorStatus = "SUSPENDED"
)

type ConsentStatus string

const (
	ConsentPending ConsentStatus = "PENDING"
	ConsentGranted ConsentStatus = "GRANTED"
	ConsentRevoked ConsentStatus = "REVOKED"
)

type RemitStatus string

const (
	RemitInitiated RemitStatus = "INITIATED"
	RemitSettled   RemitStatus = "SETTLED"
	RemitFailed    RemitStatus = "FAILED"
	RemitRefunded  RemitStatus = "REFUNDED"
)

// Sponsor is an abroad funder (identity payload frozen in Postgres; only
// Status is mutable).
type Sponsor struct {
	ID        string        `json:"id"`
	TenantID  string        `json:"tenant_id"`
	FullName  string        `json:"full_name"`
	Country   string        `json:"country"` // ISO 3166-1 alpha-2 residence
	Email     string        `json:"email"`
	IDDocRef  string        `json:"id_doc_ref"` // external KYC document reference
	Status    SponsorStatus `json:"status"`
	CreatedAt time.Time     `json:"created_at"`
}

// Link is the sponsor -> beneficiary-RSA consent edge.
type Link struct {
	ID             string        `json:"id"`
	TenantID       string        `json:"tenant_id"`
	SponsorID      string        `json:"sponsor_id"`
	BeneficiaryRSA string        `json:"beneficiary_rsa"`
	Consent        ConsentStatus `json:"consent_status"`
	ConsentAt      *time.Time    `json:"consent_at,omitempty"`
	CreatedAt      time.Time     `json:"created_at"`
}

// Remittance is one WORM money-truth row: the FCY amount, the locked FX
// quote and the NGN credit, plus the deterministic ledger reference.
type Remittance struct {
	ID             string      `json:"id"`
	TenantID       string      `json:"tenant_id"`
	SponsorID      string      `json:"sponsor_id"`
	LinkID         string      `json:"link_id"`
	BeneficiaryRSA string      `json:"beneficiary_rsa"`
	Currency       string      `json:"currency"` // USD | GBP | EUR
	AmountCents    int64       `json:"amount_cents"`
	FXRateMicros   int64       `json:"fx_rate_micros"`
	NGNKobo        money.Kobo  `json:"ngn_kobo"`
	LedgerRef      string      `json:"ledger_ref"`
	Status         RemitStatus `json:"status"`
	ScheduleID     string      `json:"schedule_id,omitempty"` // "" = ad-hoc
	DueDate        string      `json:"due_date,omitempty"`    // schedule due date fulfilled (YYYY-MM-DD)
	LedgerEntryID  string      `json:"ledger_entry_id,omitempty"`
	CreatedAt      time.Time   `json:"created_at"`
	SettledAt      *time.Time  `json:"settled_at,omitempty"`
}

// Quote is a locked FX rate, valid for QuoteTTL and single-use.
type Quote struct {
	ID           string     `json:"id"`
	TenantID     string     `json:"tenant_id"`
	Currency     string     `json:"currency"`
	AmountCents  int64      `json:"amount_cents"`
	FXRateMicros int64      `json:"fx_rate_micros"`
	NGNKobo      money.Kobo `json:"ngn_kobo"`
	ExpiresAt    time.Time  `json:"expires_at"`
	consumed     bool
}

// Schedule is a recurring standing remittance (funding terms frozen; only
// Active / NextRun / LastRunDate move).
type Schedule struct {
	ID             string     `json:"id"`
	TenantID       string     `json:"tenant_id"`
	SponsorID      string     `json:"sponsor_id"`
	LinkID         string     `json:"link_id"`
	BeneficiaryRSA string     `json:"beneficiary_rsa"`
	Currency       string     `json:"currency"`
	AmountCents    int64      `json:"amount_cents"`
	Cadence        string     `json:"cadence"` // WEEKLY | MONTHLY
	Active         bool       `json:"active"`
	NextRun        time.Time  `json:"next_run"` // date-only (UTC midnight)
	LastRunDate    *time.Time `json:"last_run_date,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
}

// LedgerSink is the money-posting backend (ledgerswitch.Backend — the
// TigerBeetle-primary switch in production, the Postgres engine in dev).
type LedgerSink = ledgerswitch.Backend

// FloatAccountID is the asset account FCY settlement cash clears through
// (the platform's diaspora float; NGN-denominated, like custody-cash).
const FloatAccountID = "diaspora-float"

// RSAAccountID is the beneficiary's RSA liability account (the
// member-rsa:{id} convention every contribution path uses).
func RSAAccountID(rsaID string) string { return "member-rsa:" + rsaID }

// SettlementRef is the deterministic idempotency reference for one
// remittance settlement — a replayed funding webhook or retried settle
// resolves to the same reference and never double-posts.
func SettlementRef(remittanceID string) string { return "diaspora:in:" + remittanceID }

// RefundRef is the reversal reference (ledger.Reverse semantics:
// "REV:"+original).
func RefundRef(remittanceID string) string { return "REV:" + SettlementRef(remittanceID) }

// Rail is the diaspora remittance engine: sponsors, consent links, FX
// quotes, remittances (ledger-settled) and schedules. It is independent
// of the legacy Engine (member enrolment/rates) in this package; both
// may coexist.
type Rail struct {
	mu          sync.Mutex
	sponsors    map[string]map[string]Sponsor    // tenant -> id
	links       map[string]map[string]Link       // tenant -> id
	remittances map[string]map[string]Remittance // tenant -> id
	schedules   map[string]map[string]Schedule   // tenant -> id
	quotes      map[string]Quote                 // id -> quote (ephemeral)
	seq         map[string]int
	restored    map[string]bool
	repo        RailRepo
	fx          FXProvider
	lg          LedgerSink
}

// NewRail returns an empty engine. Attach a RailRepo for durability, an
// FXProvider (or FXProviderFromEnv) for quotes and a LedgerSink for
// settlement; the engine fails closed when a seam it needs is missing.
func NewRail() *Rail {
	return &Rail{
		sponsors:    map[string]map[string]Sponsor{},
		links:       map[string]map[string]Link{},
		remittances: map[string]map[string]Remittance{},
		schedules:   map[string]map[string]Schedule{},
		quotes:      map[string]Quote{},
		seq:         map[string]int{},
		restored:    map[string]bool{},
	}
}

// AttachRepo wires the durable write-through repo (nil-safe: a nil repo
// disables persistence, in-memory mode).
func (r *Rail) AttachRepo(repo RailRepo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.repo = repo
}

// SetRepo is an alias for AttachRepo (house wiring convention).
func (r *Rail) SetRepo(repo RailRepo) { r.AttachRepo(repo) }

// SetFXProvider wires the FX rate seam (nil-safe: a nil provider fails
// every quote closed with ErrFXUnavailable).
func (r *Rail) SetFXProvider(p FXProvider) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fx = p
}

// SetLedger wires the settlement backend (nil-safe: settlement fails
// closed with ErrNoLedger when unset).
func (r *Rail) SetLedger(l LedgerSink) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lg = l
}

func (r *Rail) fxSnapshot() FXProvider {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fx
}

func (r *Rail) ledgerSnapshot() LedgerSink {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lg
}

// nextID mints the next per-tenant sequential id with the given prefix.
// Callers hold r.mu.
func (r *Rail) nextID(tenant, prefix string) string {
	r.seq[tenant]++
	return fmt.Sprintf("%s-%06d", prefix, r.seq[tenant])
}

func validCurrency(c string) bool {
	switch strings.ToUpper(strings.TrimSpace(c)) {
	case "USD", "GBP", "EUR":
		return true
	}
	return false
}

// ---- sponsors ------------------------------------------------------------

// RegisterSponsor intakes a new sponsor PENDING_VERIFICATION.
func (r *Rail) RegisterSponsor(tenant, fullName, country, email, idDocRef string, at time.Time) (Sponsor, error) {
	fullName, email = strings.TrimSpace(fullName), strings.TrimSpace(email)
	country = strings.ToUpper(strings.TrimSpace(country))
	if tenant == "" || fullName == "" || country == "" || email == "" {
		return Sponsor{}, errors.New("diaspora: full_name, country and email are required")
	}
	r.mu.Lock()
	s := Sponsor{
		ID: r.nextID(tenant, "ds"), TenantID: tenant, FullName: fullName,
		Country: country, Email: email, IDDocRef: strings.TrimSpace(idDocRef),
		Status: SponsorPending, CreatedAt: at.UTC(),
	}
	if r.sponsors[tenant] == nil {
		r.sponsors[tenant] = map[string]Sponsor{}
	}
	r.sponsors[tenant][s.ID] = s
	r.mu.Unlock()
	r.writeThroughSponsor(s)
	return s, nil
}

func (r *Rail) setSponsorStatus(tenant, id string, from []SponsorStatus, to SponsorStatus) (Sponsor, error) {
	r.mu.Lock()
	s, ok := r.sponsors[tenant][id]
	if !ok {
		r.mu.Unlock()
		return Sponsor{}, ErrSponsorNotFound
	}
	allowed := false
	for _, f := range from {
		if s.Status == f {
			allowed = true
		}
	}
	if !allowed {
		r.mu.Unlock()
		return Sponsor{}, fmt.Errorf("%w: sponsor %s is %s", ErrBadState, id, s.Status)
	}
	s.Status = to
	r.sponsors[tenant][id] = s
	r.mu.Unlock()
	r.writeThroughSponsor(s)
	return s, nil
}

// ActivateSponsor marks the sponsor ACTIVE (staff ops action after the
// external KYC/AML check clears). PENDING_VERIFICATION or SUSPENDED ->
// ACTIVE.
func (r *Rail) ActivateSponsor(tenant, id string) (Sponsor, error) {
	return r.setSponsorStatus(tenant, id, []SponsorStatus{SponsorPending, SponsorSuspended}, SponsorActive)
}

// SuspendSponsor suspends an ACTIVE sponsor (AML hold). Suspension stops
// new links, remittances and settlements; history is untouched.
func (r *Rail) SuspendSponsor(tenant, id string) (Sponsor, error) {
	return r.setSponsorStatus(tenant, id, []SponsorStatus{SponsorActive}, SponsorSuspended)
}

// Sponsor returns one sponsor.
func (r *Rail) Sponsor(tenant, id string) (Sponsor, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.sponsors[tenant][id]
	return s, ok
}

// Sponsors lists a tenant's sponsors (optional status filter), newest
// first for the ops queue.
func (r *Rail) Sponsors(tenant, statusFilter string) []Sponsor {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Sponsor{}
	for _, s := range r.sponsors[tenant] {
		if statusFilter != "" && string(s.Status) != strings.ToUpper(statusFilter) {
			continue
		}
		out = append(out, s)
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].CreatedAt.After(out[i].CreatedAt) ||
				(out[j].CreatedAt.Equal(out[i].CreatedAt) && out[j].ID > out[i].ID) {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// ---- consent links -------------------------------------------------------

// CreateLink edges a sponsor to a beneficiary RSA, consent PENDING. The
// sponsor must be ACTIVE; the (sponsor, rsa) pair is unique.
func (r *Rail) CreateLink(tenant, sponsorID, beneficiaryRSA string, at time.Time) (Link, error) {
	beneficiaryRSA = strings.TrimSpace(beneficiaryRSA)
	if beneficiaryRSA == "" {
		return Link{}, errors.New("diaspora: beneficiary_rsa is required")
	}
	r.mu.Lock()
	s, ok := r.sponsors[tenant][sponsorID]
	if !ok {
		r.mu.Unlock()
		return Link{}, ErrSponsorNotFound
	}
	if s.Status != SponsorActive {
		r.mu.Unlock()
		return Link{}, fmt.Errorf("%w: sponsor %s is %s", ErrSponsorNotActive, sponsorID, s.Status)
	}
	for _, l := range r.links[tenant] {
		if l.SponsorID == sponsorID && l.BeneficiaryRSA == beneficiaryRSA {
			r.mu.Unlock()
			return Link{}, ErrDuplicateLink
		}
	}
	l := Link{
		ID: r.nextID(tenant, "dl"), TenantID: tenant, SponsorID: sponsorID,
		BeneficiaryRSA: beneficiaryRSA, Consent: ConsentPending, CreatedAt: at.UTC(),
	}
	if r.links[tenant] == nil {
		r.links[tenant] = map[string]Link{}
	}
	r.links[tenant][l.ID] = l
	r.mu.Unlock()
	r.writeThroughLink(l)
	return l, nil
}

// GrantConsent records the beneficiary's consent (member-side action;
// the edge enforces OwnsRSA). PENDING or REVOKED -> GRANTED (re-grant
// after a revocation is the member's prerogative).
func (r *Rail) GrantConsent(tenant, linkID string, at time.Time) (Link, error) {
	return r.setConsent(tenant, linkID, ConsentGranted, at)
}

// RevokeConsent revokes consent: no new remittances, and in-flight
// INITIATED rows fail closed at settlement. Settled history is never
// rewritten.
func (r *Rail) RevokeConsent(tenant, linkID string, at time.Time) (Link, error) {
	return r.setConsent(tenant, linkID, ConsentRevoked, at)
}

func (r *Rail) setConsent(tenant, linkID string, to ConsentStatus, at time.Time) (Link, error) {
	r.mu.Lock()
	l, ok := r.links[tenant][linkID]
	if !ok {
		r.mu.Unlock()
		return Link{}, ErrLinkNotFound
	}
	if l.Consent == to { // idempotent replay
		r.mu.Unlock()
		return l, nil
	}
	l.Consent = to
	t := at.UTC()
	l.ConsentAt = &t
	r.links[tenant][linkID] = l
	r.mu.Unlock()
	r.writeThroughLink(l)
	return l, nil
}

// Link returns one consent link.
func (r *Rail) Link(tenant, id string) (Link, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	l, ok := r.links[tenant][id]
	return l, ok
}

// Links lists a tenant's links, optionally filtered by sponsor.
func (r *Rail) Links(tenant, sponsorID string) []Link {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Link{}
	for _, l := range r.links[tenant] {
		if sponsorID != "" && l.SponsorID != sponsorID {
			continue
		}
		out = append(out, l)
	}
	return out
}
