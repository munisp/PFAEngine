// Package proof — PROOF OF PENSION (Wave 33, RADICAL-TRANSPARENCY).
//
// Every ledger.entry.posted event (a journal commit that already moved
// value, Wave 32 outbox) mints exactly one member-verifiable receipt:
// a SHA-256 hash-chained record, per tenant, transparency-log style.
//
// Why a chain: a lone receipt proves a posting happened; a CHAIN of
// receipts proves the receipt SET was not silently edited. Every receipt
// commits to its predecessor's hash (prev_hash), so deleting or
// inserting a receipt breaks every subsequent link — the tamper is
// detectable by anyone who recomputes the chain. The canonical recipe is
// public (CanonicalReceiptString below, docs/PROOF-OF-PENSION.md, and
// the byte-identical Rust mirror ledger-core/src/receipt.rs), so a
// member — or PenCom, or an auditor — needs nothing from us but the
// receipt fields to recompute the proof.
//
// Canonical form (v1), pipe-joined, hashed with SHA-256 (hex):
//
//	pfaengine/proof-receipt/v1|{tenant}|{entry_id}|{reference}|
//	{amount_kobo}|{posted_at(RFC3339Nano, UTC)}|{prev_hash}
//
// amount_kobo is the entry's total debits (double-entry: == total
// credits); genesis prev_hash is 64 ASCII zeros.
//
// Consistency model (mirrors internal/ledger write-through): receipts
// append to a fast in-memory per-tenant chain and write through to a
// Repo (internal/store.ProofRepo, db/migrations/0046); a persistence
// failure never fails the event hot path but is reported via OnError.
// Restore rehydrates the durable chain on boot; Backfill reconciles any
// receipt the event path missed (entry_id is the idempotency key, so
// live issuance, relay redelivery and backfill converge).
package proof

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

// canonicalPrefix namespaces the hash domain so a proof receipt can never
// be confused with a hash over any other PFAEngine artifact.
const canonicalPrefix = "pfaengine/proof-receipt/v1"

// GenesisHash is the prev_hash of every tenant's first receipt.
var GenesisHash = strings.Repeat("0", 64)

// OnError receives durable write-through failures. Receipt issuance
// never fails the event hot path on a persistence error, but failures
// must never be silent in production: main wires this to the structured
// logger (same convention as ledger.OnError); tests replace it to assert
// on failures.
var OnError = func(error) {}

// Receipt is one member-verifiable proof of a posted journal entry.
// The struct is the exact content the hash commits to (plus the durable
// id/created_at bookkeeping columns, which are NOT hashed).
type Receipt struct {
	ID          int64      `json:"id"`
	TenantID    string     `json:"tenant_id"`
	EntryID     string     `json:"entry_id"`
	Reference   string     `json:"reference"`
	AmountKobo  money.Kobo `json:"amount_kobo"`
	Currency    string     `json:"currency"`
	PostedAt    time.Time  `json:"posted_at"`
	ReceiptHash string     `json:"receipt_hash"`
	PrevHash    string     `json:"prev_hash"`
	CreatedAt   time.Time  `json:"created_at"`
}

// Repo is the durable write-through contract for receipts. The Postgres
// implementation is internal/store.ProofRepo; tests use in-memory fakes.
// SaveReceipt must be idempotent by entry_id: re-saving identical content
// is a no-op; a DIFFERENT hash for an existing entry_id is a tamper
// signal and must return an error.
type Repo interface {
	SaveReceipt(ctx context.Context, r Receipt) error
	LoadChain(ctx context.Context, tenantID string) ([]Receipt, error)
}

// JournalBackend is the read-side journal view the allocation breakdown
// and solvency snapshot consume. ledgerswitch.Backend satisfies it (the
// engine never posts — it only reads the journal it proves).
type JournalBackend interface {
	Entries() []ledger.Entry
}

// postedPayload mirrors ledger.PostedEventPayload (the single canonical
// ledger.entry.posted shape shared by the direct bus publish and the
// Wave 32 outbox relay).
type postedPayload struct {
	EntryID   string `json:"entry_id"`
	Reference string `json:"reference"`
	Postings  []struct {
		AccountID  string `json:"account_id"`
		DebitKobo  int64  `json:"debit_kobo"`
		CreditKobo int64  `json:"credit_kobo"`
	} `json:"postings"`
	PostedAt   time.Time `json:"posted_at"`
	ReversalOf string    `json:"reversal_of"`
}

// CanonicalReceiptString builds the exact pipe-joined string a receipt
// hash commits to. It is exported (and mirrored byte-for-byte in
// ledger-core/src/receipt.rs) so a member or third party can recompute
// any receipt hash from the receipt fields alone — the trust recipe in
// docs/PROOF-OF-PENSION.md. posted_at renders as RFC3339Nano in UTC.
func CanonicalReceiptString(tenantID, entryID, reference string, amountKobo money.Kobo, postedAt time.Time, prevHash string) string {
	return strings.Join([]string{
		canonicalPrefix,
		tenantID,
		entryID,
		reference,
		strconv.FormatInt(int64(amountKobo), 10),
		postedAt.UTC().Format(time.RFC3339Nano),
		prevHash,
	}, "|")
}

// ComputeReceiptHash is sha256 hex over CanonicalReceiptString.
func ComputeReceiptHash(tenantID, entryID, reference string, amountKobo money.Kobo, postedAt time.Time, prevHash string) string {
	sum := sha256.Sum256([]byte(CanonicalReceiptString(tenantID, entryID, reference, amountKobo, postedAt, prevHash)))
	return hex.EncodeToString(sum[:])
}

// Verification is the outcome of recomputing one receipt from the stored
// chain. Status is VALID only when the stored hash, the presented hash
// and the from-genesis recomputation all agree.
type Verification struct {
	EntryID      string   `json:"entry_id"`
	Status       string   `json:"status"` // VALID | INVALID
	Valid        bool     `json:"valid"`
	Position     int      `json:"position"` // 0-based in the tenant chain; -1 when unknown
	ComputedHash string   `json:"computed_hash"`
	Receipt      *Receipt `json:"receipt,omitempty"`
}

// ChainReport is the whole-tenant chain audit (ops endpoint + tests).
type ChainReport struct {
	TenantID        string `json:"tenant_id"`
	Length          int    `json:"length"`
	Valid           bool   `json:"valid"`
	HeadHash        string `json:"head_hash"`
	BrokenAtEntryID string `json:"broken_at_entry_id,omitempty"`
	BrokenAtPos     int    `json:"broken_at_position,omitempty"`
}

// AllocationLine is one plain-language line of a member's monthly
// allocation breakdown. Source is "recorded" (a journal posting as
// committed) or "derived" (a computed subtotal) — honesty about what is
// bookkeeping versus arithmetic is the point of the feature.
type AllocationLine struct {
	EntryID     string     `json:"entry_id"`
	PostedAt    time.Time  `json:"posted_at"`
	Description string     `json:"description"`
	AmountKobo  money.Kobo `json:"amount_kobo"` // + into the RSA, - out of it
	Source      string     `json:"source"`      // recorded | derived
}

// AllocationReport is the member's plain-language monthly allocation
// breakdown for one RSA account.
type AllocationReport struct {
	RSAAccountID string           `json:"rsa_account_id"`
	Month        string           `json:"month"` // YYYY-MM
	Lines        []AllocationLine `json:"lines"`
	TotalInKobo  money.Kobo       `json:"total_in_kobo"`
	TotalOutKobo money.Kobo       `json:"total_out_kobo"`
	NetKobo      money.Kobo       `json:"net_kobo"`
	Entries      int              `json:"entries"`
}

// SolvencyReport is the public per-fund solvency snapshot. It contains
// NO member PII: only tenant-level aggregates and the chain head.
type SolvencyReport struct {
	FundID           string     `json:"fund_id"`
	Month            string     `json:"month"` // YYYY-MM (UTC, as of call time)
	AUMKobo          money.Kobo `json:"aum_kobo"`
	ContributionsMTD money.Kobo `json:"contributions_mtd"`
	PayoutsMTD       money.Kobo `json:"payouts_mtd"`
	ReceiptCount     int        `json:"receipt_count"`
	ChainHeadHash    string     `json:"chain_head_hash"`
	ChainValid       bool       `json:"chain_valid"`
}

// Engine mints, stores and verifies hash-chained proof receipts.
// Per-tenant chains are independent: each has its own genesis.
type Engine struct {
	mu      sync.Mutex
	chains  map[string][]Receipt      // tenant -> ordered chain
	byEntry map[string]map[string]int // tenant -> entry_id -> chain index
	repo    Repo
	backend JournalBackend
}

// New returns an in-memory engine; AttachRepo wires durability.
func New() *Engine {
	return &Engine{
		chains:  map[string][]Receipt{},
		byEntry: map[string]map[string]int{},
	}
}

// AttachRepo wires the durable write-through repository. Passing nil
// detaches it (in-memory fallback) — nil-safe, mirroring ledger.AttachRepo.
func (e *Engine) AttachRepo(r Repo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.repo = r
}

// SetBackend wires the journal read view (allocation + solvency).
// Passing nil detaches it; reads then return empty/zero results.
func (e *Engine) SetBackend(b JournalBackend) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.backend = b
}

// Restore replays the durable chain for one tenant into memory (boot /
// refresh), mirroring ledger.Restore: every durable receipt the engine
// has not seen is merged in durable order. Durable rows already known by
// entry_id are left as-is (the live chain is authoritative for its own
// tail until restart).
func (e *Engine) Restore(ctx context.Context, tenantID string) error {
	e.mu.Lock()
	repo := e.repo
	e.mu.Unlock()
	if repo == nil {
		return nil
	}
	durable, err := repo.LoadChain(ctx, tenantID)
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	known := e.byEntry[tenantID]
	if known == nil {
		known = map[string]int{}
		e.byEntry[tenantID] = known
	}
	for _, r := range durable {
		if _, ok := known[r.EntryID]; ok {
			continue
		}
		known[r.EntryID] = len(e.chains[tenantID])
		e.chains[tenantID] = append(e.chains[tenantID], r)
	}
	return nil
}

// HandleLedgerEvent consumes one ledger.entry.posted envelope (the
// member-svc event-bus bridge subscribes it to events.TopicLedgerPosted;
// under Kafka the consumer delivers the same at-least-once shape). It is
// idempotent by entry_id: relay redelivery and the direct-publish fanout
// mint exactly one receipt. Other topics are ignored.
func (e *Engine) HandleLedgerEvent(env events.Envelope) {
	if env.Topic != events.TopicLedgerPosted {
		return
	}
	var p postedPayload
	if err := json.Unmarshal(env.Payload, &p); err != nil || p.EntryID == "" {
		if err != nil {
			OnError(fmt.Errorf("proof: undecodable %s payload: %w", env.Topic, err))
		}
		return
	}
	var amount int64
	for _, ps := range p.Postings {
		amount += ps.DebitKobo // double-entry: total debits == total credits
	}
	if _, _, err := e.Issue(context.Background(), env.TenantID, p.EntryID, p.Reference, money.Kobo(amount), p.PostedAt); err != nil {
		OnError(err)
	}
}

// Issue mints the receipt for one journal entry and appends it to the
// tenant chain. Idempotent by entry_id: an existing receipt for the same
// entry is returned unchanged with created=false (a DIFFERENT amount or
// timestamp for a known entry_id is reported as an error — the receipt
// set is WORM). The receipt write-throughs to the Repo; a persistence
// failure is reported via OnError and never fails issuance (the in-memory
// chain stays complete; Backfill reconciles on recovery).
func (e *Engine) Issue(ctx context.Context, tenantID, entryID, reference string, amountKobo money.Kobo, postedAt time.Time) (Receipt, bool, error) {
	if tenantID == "" || entryID == "" {
		return Receipt{}, false, errors.New("proof: tenant and entry_id are required")
	}
	if amountKobo < 0 {
		return Receipt{}, false, errors.New("proof: amount_kobo must be non-negative")
	}
	e.mu.Lock()
	known := e.byEntry[tenantID]
	if known == nil {
		known = map[string]int{}
		e.byEntry[tenantID] = known
	}
	if idx, ok := known[entryID]; ok {
		existing := e.chains[tenantID][idx]
		if existing.AmountKobo != amountKobo || !existing.PostedAt.Equal(postedAt.UTC()) || existing.Reference != reference {
			e.mu.Unlock()
			return existing, false, fmt.Errorf("proof: receipt for %s already exists with different content (WORM)", entryID)
		}
		e.mu.Unlock()
		return existing, false, nil
	}
	chain := e.chains[tenantID]
	prev := GenesisHash
	if len(chain) > 0 {
		prev = chain[len(chain)-1].ReceiptHash
	}
	r := Receipt{
		TenantID:    tenantID,
		EntryID:     entryID,
		Reference:   reference,
		AmountKobo:  amountKobo,
		Currency:    "NGN",
		PostedAt:    postedAt.UTC(),
		PrevHash:    prev,
		ReceiptHash: ComputeReceiptHash(tenantID, entryID, reference, amountKobo, postedAt, prev),
		CreatedAt:   time.Now().UTC(),
	}
	known[entryID] = len(chain)
	e.chains[tenantID] = append(chain, r)
	repo := e.repo
	e.mu.Unlock()
	if repo != nil {
		if err := repo.SaveReceipt(ctx, r); err != nil {
			OnError(fmt.Errorf("proof: receipt write-through %s: %w", entryID, err))
		}
	}
	return r, true, nil
}

// Receipts returns the tenant's chain in order (genesis first).
func (e *Engine) Receipts(tenantID string) []Receipt {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]Receipt{}, e.chains[tenantID]...)
}

// Receipt returns one receipt by entry id.
func (e *Engine) Receipt(tenantID, entryID string) (Receipt, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	idx, ok := e.byEntry[tenantID][entryID]
	if !ok {
		return Receipt{}, false
	}
	return e.chains[tenantID][idx], true
}

// recomputeLocked recomputes the chain hashes from genesis up to and
// including position idx, checking every prev link against the stored
// hashes. It returns the recomputed hash at idx and the first broken
// position (-1 = chain sound up to idx). Callers hold e.mu.
func (e *Engine) recomputeLocked(chain []Receipt, idx int) (string, int) {
	prev := GenesisHash
	for i := 0; i <= idx && i < len(chain); i++ {
		r := chain[i]
		if r.PrevHash != prev {
			return "", i
		}
		want := ComputeReceiptHash(r.TenantID, r.EntryID, r.Reference, r.AmountKobo, r.PostedAt, prev)
		if want != r.ReceiptHash {
			return "", i
		}
		prev = r.ReceiptHash
	}
	return prev, -1
}

// Verify recomputes the chain from genesis to the receipt and reports
// VALID only when stored hash == recomputed hash == presented hash.
// Position is the receipt's 0-based chain position (-1 when the entry is
// unknown — Status is then INVALID).
func (e *Engine) Verify(tenantID, entryID, receiptHash string) Verification {
	e.mu.Lock()
	defer e.mu.Unlock()
	chain := e.chains[tenantID]
	idx, ok := e.byEntry[tenantID][entryID]
	if !ok {
		return Verification{EntryID: entryID, Status: "INVALID", Valid: false, Position: -1}
	}
	recomputed, broken := e.recomputeLocked(chain, idx)
	r := chain[idx]
	valid := broken == -1 && recomputed == r.ReceiptHash &&
		(receiptHash == "" || receiptHash == r.ReceiptHash)
	status := "INVALID"
	if valid {
		status = "VALID"
	}
	return Verification{
		EntryID: entryID, Status: status, Valid: valid, Position: idx,
		ComputedHash: recomputed, Receipt: &r,
	}
}

// VerifyChain walks the whole tenant chain, checking every prev link and
// recomputing every hash (the ops endpoint + tests).
func (e *Engine) VerifyChain(tenantID string) ChainReport {
	e.mu.Lock()
	defer e.mu.Unlock()
	chain := e.chains[tenantID]
	rep := ChainReport{TenantID: tenantID, Length: len(chain), Valid: true}
	if len(chain) == 0 {
		rep.HeadHash = GenesisHash
		return rep
	}
	prev := GenesisHash
	for i, r := range chain {
		want := ComputeReceiptHash(r.TenantID, r.EntryID, r.Reference, r.AmountKobo, r.PostedAt, prev)
		if r.PrevHash != prev || r.ReceiptHash != want {
			rep.Valid = false
			rep.BrokenAtEntryID = r.EntryID
			rep.BrokenAtPos = i
			rep.HeadHash = chain[len(chain)-1].ReceiptHash
			return rep
		}
		prev = r.ReceiptHash
	}
	rep.HeadHash = prev
	return rep
}

// EntryAccounts lists the accounts a journal entry touches (member-scope
// checks: a member may verify only receipts for entries touching their
// own member-rsa:{id} account). Tenant-scoped via the entry itself.
func (e *Engine) EntryAccounts(tenantID, entryID string) []string {
	e.mu.Lock()
	backend := e.backend
	e.mu.Unlock()
	if backend == nil {
		return nil
	}
	for _, en := range backend.Entries() {
		if en.TenantID != tenantID || en.ID != entryID {
			continue
		}
		out := make([]string, 0, len(en.Postings))
		for _, p := range en.Postings {
			out = append(out, p.AccountID)
		}
		return out
	}
	return nil
}

// ReceiptsForAccount returns the receipts for journal entries touching
// the given account (the member's own-receipts view), in chain order.
func (e *Engine) ReceiptsForAccount(tenantID, accountID string) []Receipt {
	e.mu.Lock()
	backend := e.backend
	e.mu.Unlock()
	if backend == nil {
		return nil
	}
	mine := map[string]bool{}
	for _, en := range backend.Entries() {
		if en.TenantID != tenantID {
			continue
		}
		for _, p := range en.Postings {
			if p.AccountID == accountID {
				mine[en.ID] = true
				break
			}
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := []Receipt{}
	for _, r := range e.chains[tenantID] {
		if mine[r.EntryID] {
			out = append(out, r)
		}
	}
	return out
}

// Backfill walks the journal and issues any missing receipt (idempotent:
// entry_id is the unique key end to end and Issue is a no-op for known
// entries). It reconciles receipts the event path missed — a broker
// outage before Wave 32's outbox, a consumer crash, a pre-feature
// journal. Returns the number of receipts newly minted.
func (e *Engine) Backfill(ctx context.Context, tenantID string) (int, error) {
	e.mu.Lock()
	backend := e.backend
	e.mu.Unlock()
	if backend == nil {
		return 0, errors.New("proof: journal backend not configured")
	}
	entries := []ledger.Entry{}
	for _, en := range backend.Entries() {
		if en.TenantID == tenantID {
			entries = append(entries, en)
		}
	}
	// Journal order is the append order (the durable replay order), which
	// is also the event publication order — receipts minted in this order
	// reproduce the live chain exactly.
	minted := 0
	for _, en := range entries {
		var amount money.Kobo
		for _, p := range en.Postings {
			amount += p.Debit
		}
		_, created, err := e.Issue(ctx, tenantID, en.ID, en.Reference, amount, en.PostedAt)
		if err != nil {
			return minted, err
		}
		if created {
			minted++
		}
	}
	return minted, nil
}

// monthBounds parses YYYY-MM into [start, end) UTC instants.
func monthBounds(month string) (time.Time, time.Time, error) {
	t, err := time.Parse("2006-01", strings.TrimSpace(month))
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf("proof: month must be YYYY-MM: %w", err)
	}
	start := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
	return start, start.AddDate(0, 1, 0), nil
}

// describePosting renders one journal posting as a plain-language line
// for the RSA holder. Classification is by the house reference/account
// conventions (contrib:, recon-suspense:, penalty:, ispo:, custody-cash,
// member-rsa:{id} — see cmd/member-svc/money_path.go); anything
// unrecognised is labelled honestly as an unclassified ledger movement.
func describePosting(reference, accountID string, intoRSA bool, amount money.Kobo) string {
	kind := "Ledger movement"
	switch {
	case strings.HasPrefix(reference, "contrib:"):
		kind = "Employer pension contribution"
	case strings.HasPrefix(reference, "REV:"):
		kind = "Correction (reversal)"
	case strings.HasPrefix(reference, "recon-suspense:"):
		kind = "Reconciliation suspense holding"
	case strings.HasPrefix(reference, "penalty:"):
		kind = "Late-remittance penalty charge"
	case strings.HasPrefix(reference, "ispo:"):
		kind = "Standing-order (ISPO) deduction"
	case strings.HasPrefix(reference, "fcy:"):
		kind = "Foreign-currency contribution"
	case strings.Contains(accountID, "fee"):
		kind = "Fees and charges"
	}
	dir := "into your RSA"
	if !intoRSA {
		dir = "out of your RSA"
	}
	return fmt.Sprintf("%s — ₦%s %s (recorded in the ledger)", kind, nairaString(amount), dir)
}

// nairaString renders kobo as a grouped naira string (1,234,567.89).
func nairaString(k money.Kobo) string {
	neg := k < 0
	if neg {
		k = -k
	}
	naira, rem := int64(k)/100, int64(k)%100
	s := strconv.FormatInt(naira, 10)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if neg {
		s = "-" + s
	}
	return fmt.Sprintf("%s.%02d", s, rem)
}

// Allocation builds the member's plain-language monthly allocation
// breakdown from the journal: every entry posted in the month (UTC) that
// touches the RSA account, one recorded line per posting side as seen by
// the member, plus derived in/out/net totals. Totals are labelled
// derived — they are arithmetic over the recorded lines, not postings.
func (e *Engine) Allocation(tenantID, rsaAccountID, month string) (AllocationReport, error) {
	start, end, err := monthBounds(month)
	if err != nil {
		return AllocationReport{}, err
	}
	e.mu.Lock()
	backend := e.backend
	e.mu.Unlock()
	rep := AllocationReport{RSAAccountID: rsaAccountID, Month: month, Lines: []AllocationLine{}}
	if backend == nil {
		return rep, nil
	}
	for _, en := range backend.Entries() {
		if en.TenantID != tenantID {
			continue
		}
		ts := en.PostedAt.UTC()
		if ts.Before(start) || !ts.Before(end) {
			continue
		}
		touched := false
		for _, p := range en.Postings {
			if p.AccountID == rsaAccountID {
				touched = true
				break
			}
		}
		if !touched {
			continue
		}
		rep.Entries++
		for _, p := range en.Postings {
			var (
				amount money.Kobo
				into   bool
			)
			switch {
			case p.AccountID == rsaAccountID && p.Credit > 0:
				amount, into = p.Credit, true // money allocated to the member
			case p.AccountID == rsaAccountID && p.Debit > 0:
				amount, into = p.Debit, false // money leaving the member's RSA
			default:
				continue // the counterparty side; the member's own leg carries the line
			}
			rep.Lines = append(rep.Lines, AllocationLine{
				EntryID:     en.ID,
				PostedAt:    ts,
				Description: describePosting(en.Reference, p.AccountID, into, amount),
				AmountKobo:  map[bool]money.Kobo{true: amount, false: -amount}[into],
				Source:      "recorded",
			})
			if into {
				rep.TotalInKobo += amount
			} else {
				rep.TotalOutKobo += amount
			}
		}
	}
	rep.NetKobo = rep.TotalInKobo - rep.TotalOutKobo
	return rep, nil
}

// FundSolvency computes the public solvency snapshot for a fund from the
// journal and the receipt chain. It deliberately contains NO member PII
// — tenant-level aggregates only:
//
//   - aum_kobo: total member RSA liability on the cash journal (accounts
//     member-rsa:*), summed over the trial balance — RECORDED. The
//     cash journal does not split custody by fund (unitization lives in
//     the funds registry), so fundID scopes the label, not the cash sum;
//     docs/PROOF-OF-PENSION.md states this caveat plainly.
//   - contributions_mtd: total debits of this month's contribution
//     postings (reference prefix "contrib:") — RECORDED.
//   - payouts_mtd: total debits FROM member RSA accounts this month
//     (money leaving member RSAs, e.g. benefit payments) — DERIVED
//     classification from posting direction.
//   - receipt_count / chain_head_hash: the tenant receipt chain length
//     and head — the transparency-log anchor a dashboard can pin.
func (e *Engine) FundSolvency(tenantID, fundID string) SolvencyReport {
	now := time.Now().UTC()
	start, end, _ := monthBounds(now.Format("2006-01"))
	e.mu.Lock()
	backend := e.backend
	chain := append([]Receipt{}, e.chains[tenantID]...)
	e.mu.Unlock()
	rep := SolvencyReport{
		FundID:       fundID,
		Month:        now.Format("2006-01"),
		ReceiptCount: len(chain),
	}
	if len(chain) > 0 {
		rep.ChainHeadHash = chain[len(chain)-1].ReceiptHash
	} else {
		rep.ChainHeadHash = GenesisHash
	}
	// Chain validity is part of the solvency story: a dashboard quoting a
	// broken chain would be worse than no dashboard.
	rep.ChainValid = e.VerifyChain(tenantID).Valid
	if backend == nil {
		return rep
	}
	for _, en := range backend.Entries() {
		if en.TenantID != tenantID {
			continue
		}
		ts := en.PostedAt.UTC()
		inMonth := !ts.Before(start) && ts.Before(end)
		for _, p := range en.Postings {
			if strings.HasPrefix(p.AccountID, "member-rsa:") {
				rep.AUMKobo += p.Credit - p.Debit // member liability (credit-normal)
				if inMonth && p.Debit > 0 {
					rep.PayoutsMTD += p.Debit
				}
			}
		}
		if inMonth && strings.HasPrefix(en.Reference, "contrib:") {
			for _, p := range en.Postings {
				rep.ContributionsMTD += p.Debit // total debits == entry amount
			}
		}
	}
	return rep
}
