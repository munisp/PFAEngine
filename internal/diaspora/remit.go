package diaspora

// remit.go — Wave 33 Track 4: FX quotes, remittance creation, settlement
// and refunds for the diaspora rail (see rail.go for the lifecycle).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

// ---- FX quotes -----------------------------------------------------------

// QuoteFX locks the current provider rate for (currency, amountCents)
// into a single-use Quote valid for QuoteTTL. Fail-closed: no provider,
// an unreachable provider or a bad currency/amount is an error and no
// quote is minted.
func (r *Rail) QuoteFX(ctx context.Context, tenant, currency string, amountCents int64, now time.Time) (Quote, error) {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	if !validCurrency(currency) {
		return Quote{}, ErrBadCurrency
	}
	if amountCents <= 0 {
		return Quote{}, ErrBadAmount
	}
	fx := r.fxSnapshot()
	if fx == nil {
		return Quote{}, ErrFXUnavailable
	}
	rate, err := fx.RateMicros(ctx, currency)
	if err != nil {
		return Quote{}, err
	}
	ngn := Convert(amountCents, rate)
	if ngn <= 0 {
		return Quote{}, fmt.Errorf("%w: amount too small at current rate", ErrBadAmount)
	}
	r.mu.Lock()
	q := Quote{
		ID: r.nextID(tenant, "dq"), TenantID: tenant, Currency: currency,
		AmountCents: amountCents, FXRateMicros: rate, NGNKobo: money.Kobo(ngn),
		ExpiresAt: now.UTC().Add(QuoteTTL),
	}
	r.quotes[q.ID] = q
	r.mu.Unlock()
	return q, nil
}

// takeQuote validates and consumes a quote (single-use, 15-minute window).
// Callers hold r.mu.
func (r *Rail) takeQuote(tenant, quoteID string, now time.Time) (Quote, error) {
	q, ok := r.quotes[quoteID]
	if !ok || q.TenantID != tenant {
		return Quote{}, ErrQuoteNotFound
	}
	if q.consumed {
		return Quote{}, ErrQuoteUsed
	}
	if !now.UTC().Before(q.ExpiresAt) {
		return Quote{}, ErrQuoteExpired
	}
	q.consumed = true
	r.quotes[quoteID] = q
	return q, nil
}

// FXStatus describes the configured FX provider for the ops surface:
// configured=false fails every quote closed; static providers are
// labelled NON-PRODUCTION and expose their fixed rates.
func (r *Rail) FXStatus() map[string]any {
	fx := r.fxSnapshot()
	if fx == nil {
		return map[string]any{"configured": false, "provider": "", "rates": map[string]int64{}}
	}
	out := map[string]any{"configured": true, "provider": fx.Describe(), "rates": map[string]int64{}}
	if sp, ok := fx.(staticProvider); ok {
		out["rates"] = sp.StaticRates()
		out["non_production"] = true
	}
	return out
}

// ---- remittances ---------------------------------------------------------

// CreateRemittance initiates one ad-hoc remittance from a consumed quote
// against a GRANTED link (sponsor must be ACTIVE). Status INITIATED —
// money moves only when the funding webhook confirms (SettleFunded).
func (r *Rail) CreateRemittance(tenant, linkID, quoteID string, now time.Time) (Remittance, error) {
	r.mu.Lock()
	l, ok := r.links[tenant][linkID]
	if !ok {
		r.mu.Unlock()
		return Remittance{}, ErrLinkNotFound
	}
	s := r.sponsors[tenant][l.SponsorID]
	if s.Status != SponsorActive {
		r.mu.Unlock()
		return Remittance{}, fmt.Errorf("%w: sponsor %s is %s", ErrSponsorNotActive, s.ID, s.Status)
	}
	if l.Consent != ConsentGranted {
		r.mu.Unlock()
		return Remittance{}, ErrConsentNotGranted
	}
	q, err := r.takeQuote(tenant, quoteID, now)
	if err != nil {
		r.mu.Unlock()
		return Remittance{}, err
	}
	rem := r.newRemittanceLocked(tenant, l, q.Currency, q.AmountCents, q.FXRateMicros, q.NGNKobo, "", "", now)
	r.mu.Unlock()
	r.writeThroughRemittance(rem)
	return rem, nil
}

// newRemittanceLocked appends an INITIATED remittance row. Callers hold
// r.mu and have already validated sponsor + consent.
func (r *Rail) newRemittanceLocked(tenant string, l Link, currency string, amountCents, rateMicros int64, ngn money.Kobo, scheduleID, dueDate string, now time.Time) Remittance {
	id := r.nextID(tenant, "dr")
	rem := Remittance{
		ID: id, TenantID: tenant, SponsorID: l.SponsorID, LinkID: l.ID,
		BeneficiaryRSA: l.BeneficiaryRSA, Currency: currency,
		AmountCents: amountCents, FXRateMicros: rateMicros, NGNKobo: ngn,
		LedgerRef: SettlementRef(id), Status: RemitInitiated,
		ScheduleID: scheduleID, DueDate: dueDate, CreatedAt: now.UTC(),
	}
	if r.remittances[tenant] == nil {
		r.remittances[tenant] = map[string]Remittance{}
	}
	r.remittances[tenant][id] = rem
	return rem
}

// fxMemo records the FX details of a remittance — the settlement entry's
// memo (the audit-trail companion to the bare money postings).
func fxMemo(verb string, rem Remittance) string {
	return fmt.Sprintf("diaspora %s %s: %d %s cents @ %d micros -> %d kobo (sponsor %s, rsa %s)",
		verb, rem.ID, rem.AmountCents, rem.Currency, rem.FXRateMicros, int64(rem.NGNKobo), rem.SponsorID, rem.BeneficiaryRSA)
}

// hasReference scans the backend journal for one reference (the shadow
// serves reads per the ledgerswitch contract; O(journal) like every
// member-svc ref-scan).
func hasReference(lg LedgerSink, ref string) bool {
	for _, e := range lg.Entries() {
		if e.Reference == ref {
			return true
		}
	}
	return false
}

// ensureAccounts opens the float + beneficiary RSA accounts (idempotent
// — ErrAccountExist is success).
func ensureAccounts(lg LedgerSink, tenant, rsa string) error {
	for _, a := range []ledger.Account{
		{ID: FloatAccountID, TenantID: tenant, Name: "Diaspora FCY float", Type: ledger.Asset, Currency: "NGN"},
		{ID: RSAAccountID(rsa), TenantID: tenant, Name: "RSA " + rsa, Type: ledger.Liability, Currency: "NGN"},
	} {
		if err := lg.OpenAccount(a); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
			return err
		}
	}
	return nil
}

// SettleFunded confirms an externally funded remittance (HMAC-verified
// card/wire webhook): posts Dr diaspora-float / Cr member-rsa:{beneficiary}
// in NGN kobo under the deterministic reference "diaspora:in:{id}", with
// the FX details in the entry memo. All-or-nothing: a ledger failure
// transitions FAILED with NO partial state. Idempotent: an already
// SETTLED row (or a journal that already holds the reference — the
// crash-between-post-and-save window) replays to success without
// double-posting. Consent or sponsor status revoked/suspended after
// initiation fails the settlement closed (FAILED) — no money moves.
func (r *Rail) SettleFunded(_ context.Context, tenant, remittanceID string, now time.Time) (Remittance, error) {
	r.mu.Lock()
	rem, ok := r.remittances[tenant][remittanceID]
	if !ok {
		r.mu.Unlock()
		return Remittance{}, ErrRemittanceNotFound
	}
	if rem.Status == RemitSettled { // idempotent webhook replay
		r.mu.Unlock()
		return rem, nil
	}
	if rem.Status != RemitInitiated {
		r.mu.Unlock()
		return Remittance{}, fmt.Errorf("%w: remittance %s is %s", ErrBadState, remittanceID, rem.Status)
	}
	// Fail closed on consent/sponsor revocation after initiation.
	if l, lok := r.links[tenant][rem.LinkID]; !lok || l.Consent != ConsentGranted {
		rem = r.failRemittanceLocked(rem, now)
		r.mu.Unlock()
		r.writeThroughRemittance(rem)
		return rem, ErrConsentNotGranted
	}
	if s := r.sponsors[tenant][rem.SponsorID]; s.Status != SponsorActive {
		rem = r.failRemittanceLocked(rem, now)
		r.mu.Unlock()
		r.writeThroughRemittance(rem)
		return rem, fmt.Errorf("%w: sponsor %s is %s", ErrSponsorNotActive, rem.SponsorID, s.Status)
	}
	r.mu.Unlock()

	lg := r.ledgerSnapshot()
	if lg == nil {
		return Remittance{}, ErrNoLedger
	}
	ref := SettlementRef(remittanceID)
	entryID := ""
	switch posted, err := r.postSettlement(lg, rem, ref); {
	case err != nil:
		rem = r.transitionRemittance(rem, RemitFailed, "", now)
		return rem, err
	default:
		entryID = posted
	}
	rem = r.transitionRemittance(rem, RemitSettled, entryID, now)
	return rem, nil
}

// postSettlement posts the money entry unless the journal already holds
// the reference (replay recovery). Returns the durable entry ID ("" when
// replayed).
func (r *Rail) postSettlement(lg LedgerSink, rem Remittance, ref string) (string, error) {
	if hasReference(lg, ref) {
		return "", nil
	}
	if err := ensureAccounts(lg, rem.TenantID, rem.BeneficiaryRSA); err != nil {
		return "", err
	}
	e, err := lg.Post(rem.TenantID, fxMemo("settlement", rem), ref, []ledger.Posting{
		{AccountID: FloatAccountID, Debit: rem.NGNKobo},
		{AccountID: RSAAccountID(rem.BeneficiaryRSA), Credit: rem.NGNKobo},
	})
	if err != nil {
		return "", fmt.Errorf("diaspora: settlement posting %s: %w", ref, err)
	}
	return e.ID, nil
}

// failRemittanceLocked transitions INITIATED -> FAILED. Callers hold r.mu.
func (r *Rail) failRemittanceLocked(rem Remittance, now time.Time) Remittance {
	rem.Status = RemitFailed
	r.remittances[rem.TenantID][rem.ID] = rem
	return rem
}

// transitionRemittance moves a remittance to a terminal state and
// persists the row.
func (r *Rail) transitionRemittance(rem Remittance, to RemitStatus, entryID string, now time.Time) Remittance {
	r.mu.Lock()
	rem.Status = to
	rem.LedgerEntryID = entryID
	if to == RemitSettled {
		t := now.UTC()
		rem.SettledAt = &t
	}
	r.remittances[rem.TenantID][rem.ID] = rem
	r.mu.Unlock()
	r.writeThroughRemittance(rem)
	return rem
}

// RefundRemittance reverses one SETTLED remittance: posts the exact
// reversal (ledger.Reverse semantics — debits/credits swapped, reference
// "REV:"+original, FX details echoed in the memo) and transitions
// REFUNDED. A refund failure leaves the row SETTLED so ops can retry;
// a replayed refund after a successful reversal is a no-op.
func (r *Rail) RefundRemittance(tenant, remittanceID string, now time.Time) (Remittance, error) {
	r.mu.Lock()
	rem, ok := r.remittances[tenant][remittanceID]
	if !ok {
		r.mu.Unlock()
		return Remittance{}, ErrRemittanceNotFound
	}
	if rem.Status == RemitRefunded { // idempotent replay
		r.mu.Unlock()
		return rem, nil
	}
	if rem.Status != RemitSettled {
		r.mu.Unlock()
		return Remittance{}, fmt.Errorf("%w: only SETTLED remittances can be refunded (%s is %s)", ErrBadState, remittanceID, rem.Status)
	}
	r.mu.Unlock()

	lg := r.ledgerSnapshot()
	if lg == nil {
		return Remittance{}, ErrNoLedger
	}
	ref := RefundRef(remittanceID)
	if !hasReference(lg, ref) {
		if err := ensureAccounts(lg, rem.TenantID, rem.BeneficiaryRSA); err != nil {
			return Remittance{}, err
		}
		// Exact reversal of the settlement: Dr member-rsa / Cr float.
		if _, err := lg.Post(rem.TenantID, fxMemo("refund", rem), ref, []ledger.Posting{
			{AccountID: RSAAccountID(rem.BeneficiaryRSA), Debit: rem.NGNKobo},
			{AccountID: FloatAccountID, Credit: rem.NGNKobo},
		}); err != nil {
			return Remittance{}, fmt.Errorf("diaspora: refund posting %s: %w", ref, err)
		}
	}
	rem = r.transitionRemittance(rem, RemitRefunded, "", now)
	return rem, nil
}

// Remittance returns one remittance.
func (r *Rail) Remittance(tenant, id string) (Remittance, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rem, ok := r.remittances[tenant][id]
	return rem, ok
}

// Remittances lists a tenant's remittances, newest first, with optional
// status / sponsor filters.
func (r *Rail) Remittances(tenant, statusFilter, sponsorFilter string) []Remittance {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Remittance{}
	for _, rem := range r.remittances[tenant] {
		if statusFilter != "" && string(rem.Status) != strings.ToUpper(statusFilter) {
			continue
		}
		if sponsorFilter != "" && rem.SponsorID != sponsorFilter {
			continue
		}
		out = append(out, rem)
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
