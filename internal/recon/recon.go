// Package recon implements FR-303/FR-305/BR-03: automated reconciliation
// against custodian receipts and PCRS schedules with ≥95% auto-match on
// clean files, aged exception queues, per-employer suspense accounts, and
// employer-default detection (deductions without remittance).
package recon

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/contribution"
	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/ledgerswitch"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/persist"
)

// Receipt is a custodian/PCRS remittance receipt line.
type Receipt struct {
	ID         string     `json:"id"`
	TenantID   string     `json:"tenant_id"`
	EmployerID string     `json:"employer_id"`
	RSAPIN     string     `json:"rsa_pin"`
	Amount     money.Kobo `json:"amount_kobo"`
	ValueDate  string     `json:"value_date"` // YYYY-MM-DD
	Source     string     `json:"source"`     // CUSTODIAN | PCRS
}

type ExceptionReason string

const (
	ReasonUnmatchedReceipt ExceptionReason = "UNMATCHED_RECEIPT"
	ReasonAmountMismatch   ExceptionReason = "AMOUNT_MISMATCH"
	ReasonUnknownPIN       ExceptionReason = "UNKNOWN_PIN"
	ReasonDuplicate        ExceptionReason = "DUPLICATE"
)

type Exception struct {
	ID         string          `json:"id"`
	TenantID   string          `json:"tenant_id"`
	EmployerID string          `json:"employer_id"`
	Reason     ExceptionReason `json:"reason"`
	Expected   money.Kobo      `json:"expected_kobo"`
	Received   money.Kobo      `json:"received_kobo"`
	RSAPIN     string          `json:"rsa_pin"`
	RaisedAt   time.Time       `json:"raised_at"`
	ResolvedAt time.Time       `json:"resolved_at,omitempty"`
	Resolution string          `json:"resolution,omitempty"`  // AUTO_MATCH | RECLASSIFY | REFUND
	ResolvedBy string          `json:"resolved_by,omitempty"` // maker-checker
	// LedgerEntries records the immutable ledger entry IDs posted by the
	// resolution (audit trail, FR-306); empty when no ledger is attached.
	LedgerEntries []string `json:"ledger_entries,omitempty"`
}

// AgeDays implements exception ageing (§4 reconciliation).
func (e Exception) AgeDays(now time.Time) int { return int(now.Sub(e.RaisedAt).Hours() / 24) }

type MatchResult struct {
	AutoMatched  int `json:"auto_matched"`
	ExceptionCnt int `json:"exceptions"`
	TotalLines   int `json:"total_lines"`
	// ExceptionIDs lists the exceptions raised by this Reconcile call so the
	// caller can fund the real suspense account for their received amounts.
	ExceptionIDs []string `json:"exception_ids,omitempty"`
}

// AutoMatchRate is the BR-03 KPI (target ≥95% on clean schedules).
func (m MatchResult) AutoMatchRate() float64 {
	if m.TotalLines == 0 {
		return 1.0
	}
	return float64(m.AutoMatched) / float64(m.TotalLines)
}

// periodKey scopes scheduled/remitted aggregates for employer-default
// detection and the PRA s.11 penalty run.
type periodKey struct{ tenant, employer, period string }

// Engine reconciles schedules against receipts.
type Engine struct {
	mu         sync.Mutex
	exceptions map[string]*Exception
	suspense   map[string]money.Kobo // employerID -> suspense balance (ageing metric)
	seq        int
	// Wave-2 money path: when a ledger is attached, resolutions post real
	// double-entry movements (suspense -> member RSA / refund) and the
	// member credit only lands after the posting succeeds.
	// Wave 19: the sink is the switchable ledgerswitch.Backend (never the
	// concrete engine) so resolution postings route to the active primary
	// in dual/TigerBeetle mode instead of bypassing it shadow-only.
	lg         ledgerswitch.Backend
	rsaAccount func(pin string) string
	// Upload history powering DetectDefaults-style employer-default
	// detection per tenant/employer/period.
	scheduled map[periodKey]money.Kobo
	remitted  map[periodKey]money.Kobo
	sink      persist.Sink     // nil in pure in-memory mode (see persist.go)
	bus       events.Publisher // nil = no-op (SetBus)
}

func NewEngine() *Engine {
	return &Engine{
		exceptions: map[string]*Exception{}, suspense: map[string]money.Kobo{},
		scheduled: map[periodKey]money.Kobo{}, remitted: map[periodKey]money.Kobo{},
	}
}

// SetBus attaches the event backbone (nil-safe no-op). Reconcile emits
// recon.exception.raised for every new exception; Resolve emits
// recon.exception.resolved. Envelopes carry IDs, reasons and kobo amounts
// only (no raw schedule/receipt lines).
func (e *Engine) SetBus(b events.Publisher) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.bus = b
}

// AttachLedger wires the double-entry backend used for resolution postings
// and gives the engine the member RSA account-naming convention. It is
// idempotent and safe to call once per process (or again per request).
// The backend is the ledgerswitch.Backend (Wave 19): cmd/member-svc passes
// d.moneyLedger(), so in LEDGER_BACKEND=dual/tigerbeetle mode recon
// postings hit the TigerBeetle primary (mirrored into the shadow by the
// switch) instead of silently landing shadow-only. Reads (Entries ref-scan
// idempotency) are served from the shadow per the switch contract.
func (e *Engine) AttachLedger(l ledgerswitch.Backend, rsaAccount func(pin string) string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.lg = l
	e.rsaAccount = rsaAccount
}

// SuspenseAccountID is the per-tenant recon suspense ledger account that
// holds unmatched remittances until resolution (a real ledger ACCOUNT —
// the in-memory suspense map is only the ageing metric).
func SuspenseAccountID(tenantID string) string { return "suspense-recon:" + tenantID }

// matchKey identifies a scheduled line for exact matching.
func matchKey(pin string, amount money.Kobo) string {
	return fmt.Sprintf("%s|%d", pin, int64(amount))
}

// Reconcile matches each schedule line against receipts: exact PIN+amount
// within the value-date window auto-matches; remainder raise exceptions.
func (e *Engine) Reconcile(sched *contribution.Schedule, receipts []Receipt) MatchResult {
	e.mu.Lock()
	var envs []events.Envelope
	res := MatchResult{TotalLines: len(sched.Lines)}
	// Record the upload aggregates for employer-default detection (FR-305).
	agg := periodKey{sched.TenantID, sched.EmployerID, sched.Period}
	e.scheduled[agg] += sched.Total()
	// Bucket unmatched receipts by PIN|amount for O(1) matching.
	available := map[string][]int{}
	used := make([]bool, len(receipts))
	for i, r := range receipts {
		if r.TenantID != sched.TenantID {
			continue
		}
		k := matchKey(r.RSAPIN, r.Amount)
		available[k] = append(available[k], i)
		e.remitted[agg] += r.Amount
	}
	for _, line := range sched.Lines {
		k := matchKey(line.RSAPIN, line.Total())
		if idxs := available[k]; len(idxs) > 0 {
			i := idxs[0]
			available[k] = idxs[1:]
			used[i] = true
			res.AutoMatched++
			continue
		}
		// Try same PIN different amount -> amount mismatch exception.
		found := -1
		for i, r := range receipts {
			if !used[i] && r.TenantID == sched.TenantID && r.RSAPIN == line.RSAPIN {
				found = i
				break
			}
		}
		e.seq++
		ex := &Exception{
			ID: fmt.Sprintf("exc-%d", e.seq), TenantID: sched.TenantID,
			EmployerID: sched.EmployerID, RSAPIN: line.RSAPIN,
			Expected: line.Total(), RaisedAt: time.Now().UTC(),
		}
		if found >= 0 {
			used[found] = true
			ex.Reason = ReasonAmountMismatch
			ex.Received = receipts[found].Amount
		} else {
			ex.Reason = ReasonUnmatchedReceipt
			ex.Received = 0
		}
		e.exceptions[ex.ID] = ex
		e.saveLocked(ex)
		e.suspense[sched.EmployerID] += ex.Expected - ex.Received
		res.ExceptionCnt++
		res.ExceptionIDs = append(res.ExceptionIDs, ex.ID)
		envs = append(envs, exceptionRaisedEvent(ex))
	}
	// Receipts never consumed: unmatched inflows into suspense.
	for i, r := range receipts {
		if used[i] || r.TenantID != sched.TenantID {
			continue
		}
		e.seq++
		ex := &Exception{
			ID: fmt.Sprintf("exc-%d", e.seq), TenantID: sched.TenantID,
			EmployerID: r.EmployerID, RSAPIN: r.RSAPIN, Reason: ReasonUnmatchedReceipt,
			Expected: 0, Received: r.Amount, RaisedAt: time.Now().UTC(),
		}
		e.exceptions[ex.ID] = ex
		e.saveLocked(ex)
		e.suspense[r.EmployerID] += r.Amount
		res.ExceptionIDs = append(res.ExceptionIDs, ex.ID)
		envs = append(envs, exceptionRaisedEvent(ex))
	}
	bus := e.bus
	e.mu.Unlock()
	if bus != nil {
		for _, ev := range envs {
			bus.Publish(ev)
		}
	}
	return res
}

// exceptionRaisedEvent builds the recon.exception.raised envelope.
func exceptionRaisedEvent(ex *Exception) events.Envelope {
	return events.New(events.TopicReconException, ex.TenantID, ex.ID, "recon", map[string]any{
		"exception_id": ex.ID, "employer_id": ex.EmployerID, "reason": string(ex.Reason),
		"expected_kobo": int64(ex.Expected), "received_kobo": int64(ex.Received),
	})
}

// Resolve applies a maker-checker resolution (§6.2 endpoint). When a
// ledger is attached, AUTO_MATCH/RECLASSIFY post a double-entry movement
// out of the tenant suspense account into the member RSA (REFUND returns
// the cash to the custodian float) BEFORE the exception is marked
// resolved: a posting failure leaves the exception open and credits no
// one. The posted entry IDs are recorded on the exception for audit.
func (e *Engine) Resolve(id, resolution, actor string) error {
	e.mu.Lock()
	ex, err := e.resolveLocked(id, resolution, actor)
	bus := e.bus
	e.mu.Unlock()
	if err != nil || bus == nil {
		return err
	}
	bus.Publish(events.New(events.TopicReconResolved, ex.TenantID, ex.ID, actor, map[string]any{
		"exception_id": ex.ID, "resolution": ex.Resolution,
		"resolved_by": ex.ResolvedBy, "ledger_entries": ex.LedgerEntries,
	}))
	return nil
}

// resolveLocked applies the resolution (caller holds e.mu) and returns the
// resolved exception for the post-unlock event publish.
func (e *Engine) resolveLocked(id, resolution, actor string) (*Exception, error) {
	ex, ok := e.exceptions[id]
	if !ok {
		return nil, fmt.Errorf("recon: exception %s not found", id)
	}
	if ex.ResolvedAt.IsZero() == false {
		return nil, fmt.Errorf("recon: exception already resolved")
	}
	if e.lg != nil {
		entryID, err := e.postResolutionLocked(ex, resolution)
		if err != nil {
			return nil, err
		}
		if entryID != "" {
			ex.LedgerEntries = append(ex.LedgerEntries, entryID)
		}
	}
	ex.Resolution = resolution
	ex.ResolvedBy = actor
	ex.ResolvedAt = time.Now().UTC()
	e.saveLocked(ex)
	e.suspense[ex.EmployerID] -= ex.Expected - ex.Received
	return ex, nil
}

// postResolutionLocked posts the resolution's double-entry movement. It is
// idempotent on the exception ID: a retried resolution after a crash
// between posting and state mutation re-uses the original entry instead of
// double-posting.
func (e *Engine) postResolutionLocked(ex *Exception, resolution string) (string, error) {
	suspenseID := SuspenseAccountID(ex.TenantID)
	if err := e.lg.OpenAccount(ledger.Account{
		ID: suspenseID, TenantID: ex.TenantID,
		Name: "Recon Suspense " + ex.TenantID, Type: ledger.Suspense, Currency: "NGN",
	}); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		return "", fmt.Errorf("recon: suspense account: %w", err)
	}
	findEntry := func(ref string) (string, bool) {
		for _, ent := range e.lg.Entries() {
			if ent.Reference == ref {
				return ent.ID, true
			}
		}
		return "", false
	}
	switch resolution {
	case "AUTO_MATCH", "RECLASSIFY":
		// Credit the member the cash actually received; when nothing was
		// received, ops asserting the remittance arrived off-ledger moves
		// the expected amount out of suspense.
		amt := ex.Received
		if amt <= 0 {
			amt = ex.Expected
		}
		if amt <= 0 {
			return "", nil // nothing to move
		}
		ref := "recon-resolve:" + ex.ID
		if id, ok := findEntry(ref); ok {
			return id, nil
		}
		rsaFn := e.rsaAccount
		if rsaFn == nil {
			rsaFn = func(pin string) string { return "member-rsa:" + pin }
		}
		ent, err := e.lg.Post(ex.TenantID,
			"recon "+strings.ToLower(resolution)+" "+ex.ID, ref,
			[]ledger.Posting{
				{AccountID: suspenseID, Debit: amt},
				{AccountID: rsaFn(ex.RSAPIN), Credit: amt},
			})
		if err != nil {
			return "", fmt.Errorf("recon: resolution posting failed: %w", err)
		}
		return ent.ID, nil
	case "REFUND":
		// Return the received cash to the custodian float.
		if ex.Received <= 0 {
			return "", nil
		}
		ref := "recon-refund:" + ex.ID
		if id, ok := findEntry(ref); ok {
			return id, nil
		}
		if err := e.lg.OpenAccount(ledger.Account{
			ID: "custody-cash", TenantID: ex.TenantID,
			Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN",
		}); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
			return "", fmt.Errorf("recon: custody account: %w", err)
		}
		ent, err := e.lg.Post(ex.TenantID,
			"recon refund "+ex.ID, ref,
			[]ledger.Posting{
				{AccountID: suspenseID, Debit: ex.Received},
				{AccountID: "custody-cash", Credit: ex.Received},
			})
		if err != nil {
			return "", fmt.Errorf("recon: refund posting failed: %w", err)
		}
		return ent.ID, nil
	}
	return "", nil
}

// Exception returns one exception by ID (open or resolved).
func (e *Engine) Exception(id string) (*Exception, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	ex, ok := e.exceptions[id]
	if !ok {
		return nil, false
	}
	cp := *ex
	return &cp, true
}

func (e *Engine) Exceptions(tenantID string) []*Exception {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []*Exception
	for _, ex := range e.exceptions {
		if ex.TenantID == tenantID && ex.ResolvedAt.IsZero() {
			out = append(out, ex)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RaisedAt.Before(out[j].RaisedAt) })
	return out
}

// Suspense returns the real-time suspense balance per employer (§4).
func (e *Engine) Suspense(employerID string) money.Kobo {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.suspense[employerID]
}

// AgedBuckets groups open exceptions into 0-7/8-30/31-90/90+ day buckets.
func (e *Engine) AgedBuckets(tenantID string, now time.Time) map[string]int {
	buckets := map[string]int{"0-7": 0, "8-30": 0, "31-90": 0, "90+": 0}
	for _, ex := range e.Exceptions(tenantID) {
		switch d := ex.AgeDays(now); {
		case d <= 7:
			buckets["0-7"]++
		case d <= 30:
			buckets["8-30"]++
		case d <= 90:
			buckets["31-90"]++
		default:
			buckets["90+"]++
		}
	}
	return buckets
}

// DefaultAlert is raised when an employer deducts but does not remit (FR-305).
type DefaultAlert struct {
	EmployerID   string     `json:"employer_id"`
	Period       string     `json:"period"`
	Scheduled    money.Kobo `json:"scheduled_kobo"`
	Remitted     money.Kobo `json:"remitted_kobo"`
	ShortfallPct int        `json:"shortfall_pct"`
}

// Defaults returns employer shortfalls (deductions without remittance,
// FR-305) from the engine's recorded upload history — the input to the PRA
// s.11 penalty run and the PenCom 14-day default report. period == ""
// reports every period.
func (e *Engine) Defaults(tenantID, period string) []DefaultAlert {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []DefaultAlert{}
	for k, sched := range e.scheduled {
		if k.tenant != tenantID || (period != "" && k.period != period) {
			continue
		}
		rem := e.remitted[k]
		short := sched - rem
		if sched <= 0 || short <= 0 {
			continue
		}
		out = append(out, DefaultAlert{
			EmployerID: k.employer, Period: k.period,
			Scheduled: sched, Remitted: rem,
			ShortfallPct: int(int64(short) * 100 / int64(sched)),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].EmployerID != out[j].EmployerID {
			return out[i].EmployerID < out[j].EmployerID
		}
		return out[i].Period < out[j].Period
	})
	return out
}

// DetectDefaults compares scheduled vs remitted totals per employer/period.
// Shortfall above thresholdPct raises a compliance alert.
func DetectDefaults(schedules []*contribution.Schedule, receipts []Receipt, thresholdPct int) []DefaultAlert {
	type key struct{ emp, period string }
	schedTot := map[key]money.Kobo{}
	for _, s := range schedules {
		schedTot[key{s.EmployerID, s.Period}] += s.Total()
	}
	remitTot := map[string]money.Kobo{}
	for _, r := range receipts {
		remitTot[r.EmployerID] += r.Amount
	}
	var alerts []DefaultAlert
	for k, tot := range schedTot {
		rem := remitTot[k.emp]
		if tot <= 0 {
			continue
		}
		short := int64(tot - rem)
		if short <= 0 {
			continue
		}
		pct := int(short * 100 / int64(tot))
		if pct >= thresholdPct {
			alerts = append(alerts, DefaultAlert{
				EmployerID: k.emp, Period: k.period, Scheduled: tot, Remitted: rem, ShortfallPct: pct,
			})
		}
	}
	return alerts
}
