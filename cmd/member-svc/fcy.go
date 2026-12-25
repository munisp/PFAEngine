package main

// fcy.go — the Fund VII (FCY, USD) HTTP surface (FR-508 / BR-22), PenCom's
// diaspora push for Nigerians abroad. Complements the diaspora engine
// (which books FX remittances INTO the member's naira RSA): Fund VII
// accounts hold foreign-currency value end to end — no conversion.
//
// Wave 8 (PenCom Foreign Currency Pension Contributions Guidelines, Sep
// 2025): the contribution split flips to 60% CONTINGENT / 40% RETIREMENT;
// source-account binding (NRNOA for diaspora, Domiciliary for residents)
// is enforced on contributions; the 6-month holding period applies to ANY
// withdrawal; retirement sub-balance withdrawals require a matured
// 1-month pre-retirement notice; withdrawals within 5 years of the first
// contribution assess tax on income (rate policy-configurable via
// internal/regx) with a 21-day PFC remittance-due record.
//
// Ledger design (multi-currency, NO silent conversion):
//   - every Fund VII ledger account is USD-denominated and carries integer
//     minor units (US cents) in the ledger's money.Kobo-typed fields — the
//     ledger is currency-agnostic integer minor units; the Account.Currency
//     ("USD") is the denomination marker. Amounts are NEVER converted:
//     conversion to naira is out of scope here (the diaspora flow books
//     converted remittances via its own FX-rate engine).
//   - per-tenant custody asset:    fcy-custody-usd:{tenant}
//   - per-member RSA liability:    fcy-usd:{memberID}
//   - per-tenant unapplied-funds   fcy-unapplied-usd:{tenant}
//     liability (uncreditable receipts awaiting the BR-22 return)
//   - idempotent references: fcy:{tenant}|{account}|{txid} — a replayed
//     call with the same tx_id is a read-back no-op (no double posting).
//
// Auth: mutations are staff-gated on the verified claims (requireStaff);
// member reads allow staff or the member self-serving their OWN account
// (authn.OwnsRSA — the login-resolved rsa_ids claim; unknown linkage
// fails closed).

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/fcy"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/regx"
)

// fcyCustodyID is the per-tenant USD custody-cash asset account.
func fcyCustodyID(tenant string) string { return "fcy-custody-usd:" + tenant }

// fcyMemberID is the member's Fund VII USD liability account.
func fcyMemberID(memberID string) string { return "fcy-usd:" + memberID }

// fcyUnappliedID is the per-tenant liability holding uncreditable FCY
// receipts until they are returned inside the BR-22 48-hour window.
func fcyUnappliedID(tenant string) string { return "fcy-unapplied-usd:" + tenant }

// fcyTaxPayableID is the per-tenant USD LIABILITY account holding
// early-withdrawal tax withheld at payout (Wave 9, PenCom FCY Guidelines
// Sep 2025): the member receives the net; the withheld tax accrues here
// until the PFC remits it to the tax authority within 21 days.
func fcyTaxPayableID(tenant string) string { return "fcy-tax-payable:" + tenant }

// fcyWithholdPostings builds the withholding payout entry for a Fund VII
// withdrawal: the member RSA is debited the GROSS amount; the USD custody
// asset is credited only the NET (gross − tax) that actually leaves; the
// withheld tax is credited to fcy-tax-payable:{tenant} in the SAME entry,
// so the journal always reconciles gross = net + tax.
func fcyWithholdPostings(memberAcct, custodyAcct, taxAcct string, gross, tax money.Kobo) []ledger.Posting {
	out := []ledger.Posting{
		{AccountID: memberAcct, Debit: gross},
		{AccountID: custodyAcct, Credit: gross - tax},
	}
	if tax > 0 {
		out = append(out, ledger.Posting{AccountID: taxAcct, Credit: tax})
	}
	return out
}

// ensureFCYTaxPayable opens the per-tenant withheld-tax liability account
// (idempotent), USD-denominated like every Fund VII ledger account.
func (d *deps) ensureFCYTaxPayable(tenant string) error {
	err := d.moneyLedger().OpenAccount(ledger.Account{
		ID: fcyTaxPayableID(tenant), TenantID: tenant,
		Name: "FCY early-withdrawal tax payable (USD) " + tenant, Type: ledger.Liability, Currency: "USD",
	})
	if err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		return err
	}
	return nil
}

// fcyRef is the deterministic idempotency reference for one FCY money
// movement (contribution, withdrawal, return). The ledger journal is the
// idempotency store — a replay with the same tx_id never double-posts.
func fcyRef(tenant, account, txID string) string {
	return fmt.Sprintf("fcy:%s|%s|%s", tenant, account, txID)
}

// newFCYTxID generates a unique transaction ID when the caller does not
// supply one. Callers that need replay-safe idempotency MUST pass tx_id.
func newFCYTxID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "fcytx-" + hex.EncodeToString(b)
}

// fcyAccountView is the API form of a Fund VII account.
type fcyAccountView struct {
	MemberID                string    `json:"member_id"`
	Currency                string    `json:"currency"` // USD — never converted
	RetirementCents         int64     `json:"retirement_cents"`
	ContingentCents         int64     `json:"contingent_cents"`
	TotalCents              int64     `json:"total_cents"`
	OpenedAt                time.Time `json:"opened_at"`
	WithdrawalsThisYear     int       `json:"withdrawals_this_year"`
	TotalWithdrawals        int       `json:"total_withdrawals"`
	NFIUThresholdCents      int64     `json:"nfiu_threshold_cents"`
	SourceType              string    `json:"source_type,omitempty"`
	SourceRef               string    `json:"source_ref,omitempty"`
	RetirementNoticeSet     bool      `json:"retirement_notice_set,omitempty"`
	RetirementNoticeAt      time.Time `json:"retirement_notice_at,omitempty"`
	RetirementNoticeMatures time.Time `json:"retirement_notice_matures_at,omitempty"`
	TaxDueCents             int64     `json:"tax_due_cents"`
}

func fcyView(memberID string, a fcy.Account) fcyAccountView {
	return fcyAccountView{
		MemberID:                memberID,
		Currency:                "USD",
		RetirementCents:         int64(a.Retirement),
		ContingentCents:         int64(a.Contingent),
		TotalCents:              int64(a.Retirement + a.Contingent),
		OpenedAt:                a.OpenedAt,
		WithdrawalsThisYear:     a.WithdrawalsThisYear,
		TotalWithdrawals:        a.TotalWithdrawals,
		NFIUThresholdCents:      int64(fcy.NFIUReportCents),
		SourceType:              string(a.SourceType),
		SourceRef:               a.SourceRef,
		RetirementNoticeSet:     a.RetirementNoticeSet,
		RetirementNoticeAt:      a.RetirementNoticeAt,
		RetirementNoticeMatures: a.RetirementNoticeMaturesAt(),
		TaxDueCents:             int64(a.TaxDueCents()),
	}
}

// fcyTaxView is the API form of a 21-day tax remittance-due record.
// ledger_ref links the record to the ledger entry that withheld the tax at
// payout (Wave 9 withholding).
func fcyTaxView(tr fcy.TaxRemittance) map[string]any {
	return map[string]any{
		"id":            tr.ID,
		"withdrawal_at": tr.WithdrawalAt,
		"base_cents":    int64(tr.BaseCents),
		"tax_cents":     int64(tr.TaxCents),
		"rate_mille":    tr.RateMille,
		"due_at":        tr.DueAt,
		"remitted":      tr.Remitted,
		"remitted_at":   tr.RemittedAt,
		"ledger_ref":    tr.LedgerRef,
	}
}

// ensureFCYCustody opens the tenant USD custody asset account (idempotent).
func (d *deps) ensureFCYCustody(tenant string) error {
	err := d.moneyLedger().OpenAccount(ledger.Account{
		ID: fcyCustodyID(tenant), TenantID: tenant,
		Name: "FCY custody cash (USD) " + tenant, Type: ledger.Asset, Currency: "USD",
	})
	if err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		return err
	}
	return nil
}

// fcyMemberExists gates member-scoped FCY routes on the member registry.
func (d *deps) fcyMemberExists(w http.ResponseWriter, id string) bool {
	if _, ok := d.members.Person(id); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("member not found"))
		return false
	}
	return true
}

// fcyMemberRead allows staff, or the member self-serving their OWN account
// (verified rsa_ids claim; unknown linkage fails closed — Wave-6 pattern).
func fcyMemberRead(w http.ResponseWriter, r *http.Request, memberID string) bool {
	if cl := authn.ClaimsOf(r); cl != nil && !cl.HasStaffRole() {
		if !cl.OwnsRSA(memberID) {
			httpsrv.WriteError(w, http.StatusForbidden, "FORBIDDEN",
				errors.New("members may only read their own FCY account"))
			return false
		}
	}
	return true
}

// parseFCYSource validates the optional regulatory source-account pair
// (source_type NRNOA|DOMICILIARY + source_ref) from a request body. The
// zero source (both fields empty) is valid — the account binds on its
// first source-carrying contribution.
func parseFCYSource(sourceType, sourceRef string) (fcy.Source, error) {
	src := fcy.Source{Type: fcy.SourceType(sourceType), Ref: sourceRef}
	if src.Empty() {
		return fcy.Source{}, nil
	}
	if err := src.Validate(); err != nil {
		return fcy.Source{}, err
	}
	return src, nil
}

// fcyOpenAccount handles POST /api/v1/members/{id}/fcy/account — open the
// member's Fund VII USD account (staff; idempotent: re-open returns 200).
// The optional source_type/source_ref pair binds the regulatory source
// account at open; otherwise the first contribution binds it.
func (d *deps) fcyOpenAccount(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	id := r.PathValue("id")
	if !d.fcyMemberExists(w, id) {
		return
	}
	var in struct {
		SourceType string `json:"source_type,omitempty"`
		SourceRef  string `json:"source_ref,omitempty"`
	}
	// Body is optional (legacy empty-body callers keep working).
	if r.ContentLength > 0 {
		if err := decode(r, &in); err != nil {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
			return
		}
	}
	src, err := parseFCYSource(in.SourceType, in.SourceRef)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_SOURCE", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	// Ledger accounts first (money path fail-closed): the custody asset and
	// the member's USD liability must exist before any money movement.
	if err := d.ensureFCYCustody(tenant); err != nil {
		httpsrv.WriteError(w, http.StatusInternalServerError, "LEDGER_ACCOUNT_FAILED", err)
		return
	}
	err = d.moneyLedger().OpenAccount(ledger.Account{
		ID: fcyMemberID(id), TenantID: tenant,
		Name: "Fund VII FCY RSA (USD) " + id, Type: ledger.Liability, Currency: "USD",
	})
	if err != nil && !errors.Is(err, ledger.ErrAccountExist) {
		httpsrv.WriteError(w, http.StatusInternalServerError, "LEDGER_ACCOUNT_FAILED", err)
		return
	}
	a, created, err := d.fcy.Open(tenant, id, time.Now().UTC(), src)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_SOURCE", err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
		d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "fcy.account.opened",
			EntityType: "fcy_account", EntityID: id, After: map[string]any{
				"currency": "USD", "source_type": string(src.Type), "source_ref": src.Ref}})
	}
	httpsrv.WriteJSON(w, status, map[string]any{
		"account": fcyView(id, a), "created": created,
	})
}

// fcyContribute handles POST /api/v1/members/{id}/fcy/contributions — a
// diaspora FCY contribution into the member's Fund VII account (staff).
// The 60/40 contingent/retirement split (PenCom Sep-2025) is applied by
// the engine; the response flags NFIU-reportable amounts (strictly over
// $10,000, reported to the NFIU within 24 hours). The optional
// source_type/source_ref pair declares the funding source account: once
// the account is bound, a mismatched or missing source is rejected (422).
func (d *deps) fcyContribute(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	id := r.PathValue("id")
	if !d.fcyMemberExists(w, id) {
		return
	}
	var in struct {
		AmountCents int64  `json:"amount_cents"`
		TxID        string `json:"tx_id,omitempty"` // client idempotency key
		SourceType  string `json:"source_type,omitempty"`
		SourceRef   string `json:"source_ref,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.AmountCents <= 0 {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_AMOUNT",
			errors.New("amount_cents must be positive (integer US cents)"))
		return
	}
	src, err := parseFCYSource(in.SourceType, in.SourceRef)
	if err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_SOURCE", err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	txID := in.TxID
	if txID == "" {
		txID = newFCYTxID()
	}
	ref := fcyRef(tenant, id, txID)
	// Read-back idempotency: a replayed tx_id already posted — no-op.
	if ledgerReferences(d.ledger, "fcy:")[ref] {
		a, _ := d.fcy.Account(tenant, id)
		httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
			"account": fcyView(id, a), "tx_id": txID, "reference": ref,
			"duplicate": true, "nfiu_reportable": fcy.NFIUReportable(fcy.Cents(in.AmountCents)),
		})
		return
	}
	post := func() error {
		if err := d.ensureFCYCustody(tenant); err != nil {
			return err
		}
		amt := money.Kobo(in.AmountCents)
		_, err := d.moneyLedger().Post(tenant, "FCY contribution "+txID, ref, []ledger.Posting{
			{AccountID: fcyCustodyID(tenant), Debit: amt},
			{AccountID: fcyMemberID(id), Credit: amt},
		})
		return err
	}
	a, err := d.fcy.Contribute(tenant, id, fcy.Cents(in.AmountCents), time.Now().UTC(), src, post)
	if err != nil {
		status := http.StatusInternalServerError
		code := "POST_FAILED"
		switch {
		case errors.Is(err, fcy.ErrNoAccount):
			status, code = http.StatusUnprocessableEntity, "NO_FCY_ACCOUNT"
		case errors.Is(err, fcy.ErrNonPositive):
			status, code = http.StatusBadRequest, "BAD_AMOUNT"
		case errors.Is(err, fcy.ErrSourceMismatch):
			status, code = http.StatusUnprocessableEntity, "SOURCE_MISMATCH"
		case errors.Is(err, fcy.ErrBadSource):
			status, code = http.StatusBadRequest, "BAD_SOURCE"
		}
		httpsrv.WriteError(w, status, code, err)
		return
	}
	reportable := fcy.NFIUReportable(fcy.Cents(in.AmountCents))
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "fcy.contribution.posted",
		EntityType: "fcy_account", EntityID: id, After: map[string]any{
			"amount_cents": in.AmountCents, "tx_id": txID, "reference": ref, "nfiu_reportable": reportable,
			"source_type": string(src.Type), "source_ref": src.Ref,
		}})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{
		"account": fcyView(id, a), "tx_id": txID, "reference": ref,
		"nfiu_reportable": reportable,
	})
}

// fcyWithdrawError maps an engine withdrawal error onto the HTTP surface.
func fcyWithdrawError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, fcy.ErrNoAccount):
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "NO_FCY_ACCOUNT", err)
	case errors.Is(err, fcy.ErrInsufficient), errors.Is(err, fcy.ErrInsufficientRet),
		errors.Is(err, fcy.ErrSeasoning), errors.Is(err, fcy.ErrWithdrawalCap),
		errors.Is(err, fcy.ErrRetirementNotice), errors.Is(err, fcy.ErrNoticeImmature),
		errors.Is(err, fcy.ErrNonPositive):
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "WITHDRAWAL_REJECTED", err)
	default:
		httpsrv.WriteError(w, http.StatusInternalServerError, "POST_FAILED", err)
	}
}

// fcyWithdraw handles POST /api/v1/members/{id}/fcy/withdrawals — a
// contingent-balance withdrawal under the engine rules (6-month minimum
// holding, 2 per rolling year shared across sub-balances; staff).
// Withdrawals within 5 years of the first contribution assess the
// early-withdrawal tax on income (rate from internal/regx) and record
// the PFC's 21-day remittance-due obligation.
func (d *deps) fcyWithdraw(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	id := r.PathValue("id")
	if !d.fcyMemberExists(w, id) {
		return
	}
	var in struct {
		AmountCents int64  `json:"amount_cents"`
		TxID        string `json:"tx_id,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.AmountCents <= 0 {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_AMOUNT",
			errors.New("amount_cents must be positive (integer US cents)"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	txID := in.TxID
	if txID == "" {
		txID = newFCYTxID()
	}
	ref := fcyRef(tenant, id, txID)
	if ledgerReferences(d.ledger, "fcy:")[ref] {
		a, _ := d.fcy.Account(tenant, id)
		httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
			"account": fcyView(id, a), "tx_id": txID, "reference": ref, "duplicate": true,
		})
		return
	}
	now := time.Now().UTC()
	rateMille := regx.FCYEarlyWithdrawalTaxMille()
	// Wave 9 withholding-at-payout: preview the early-withdrawal tax with
	// the same deterministic rule the engine applies, so the ledger entry
	// can post the member NET and the tax to fcy-tax-payable:{tenant} in
	// one reconciling entry (gross = net + tax).
	var previewTax fcy.Cents
	if cur, ok := d.fcy.Account(tenant, id); ok {
		previewTax = fcy.EarlyWithdrawalTax(cur, fcy.Cents(in.AmountCents), now, rateMille)
	}
	post := func() error {
		if err := d.ensureFCYCustody(tenant); err != nil {
			return err
		}
		if previewTax > 0 {
			if err := d.ensureFCYTaxPayable(tenant); err != nil {
				return err
			}
		}
		_, err := d.moneyLedger().Post(tenant, "FCY withdrawal "+txID, ref,
			fcyWithholdPostings(fcyMemberID(id), fcyCustodyID(tenant), fcyTaxPayableID(tenant),
				money.Kobo(in.AmountCents), money.Kobo(previewTax)))
		return err
	}
	a, tax, err := d.fcy.Withdraw(tenant, id, fcy.Cents(in.AmountCents), now, rateMille, post)
	if err != nil {
		fcyWithdrawError(w, err)
		return
	}
	early := tax.TaxCents > 0
	if early {
		// The remittance record links the withholding ledger entry (the
		// deterministic reference IS the entry's idempotency key).
		if err := d.fcy.LinkTaxLedgerRef(tenant, id, tax.ID, ref); err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "TAX_LINK_FAILED", err)
			return
		}
		tax.LedgerRef = ref
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "fcy.withdrawal.posted",
		EntityType: "fcy_account", EntityID: id, After: map[string]any{
			"amount_cents": in.AmountCents, "tx_id": txID, "reference": ref,
			"early_withdrawal": early, "tax_cents": int64(tax.TaxCents),
			"net_cents": in.AmountCents - int64(tax.TaxCents),
		}})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{
		"account": fcyView(id, a), "tx_id": txID, "reference": ref,
		"early_withdrawal": early, "tax_remittance": fcyTaxView(tax),
		"gross_cents": in.AmountCents, "net_cents": in.AmountCents - int64(tax.TaxCents),
	})
}

// fcyRetirementNotice handles POST /api/v1/members/{id}/fcy/retirement-notice
// — the member's recorded 1-month pre-retirement notice (staff). The
// response carries the notice timestamp and its maturity date; a
// retirement withdrawal before maturity is rejected (422).
func (d *deps) fcyRetirementNotice(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	id := r.PathValue("id")
	if !d.fcyMemberExists(w, id) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	now := time.Now().UTC()
	a, err := d.fcy.RecordRetirementNotice(tenant, id, now)
	if err != nil {
		if errors.Is(err, fcy.ErrNoAccount) {
			httpsrv.WriteError(w, http.StatusUnprocessableEntity, "NO_FCY_ACCOUNT", err)
			return
		}
		httpsrv.WriteError(w, http.StatusInternalServerError, "NOTICE_FAILED", err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "fcy.retirement_notice.recorded",
		EntityType: "fcy_account", EntityID: id, After: map[string]any{
			"notice_at": now, "matures_at": a.RetirementNoticeMaturesAt(),
		}})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{
		"account":    fcyView(id, a),
		"notice_at":  now,
		"matures_at": a.RetirementNoticeMaturesAt(),
	})
}

// fcyRetirementWithdraw handles POST /api/v1/members/{id}/fcy/retirement-withdrawals
// — a retirement sub-balance withdrawal (staff). Requires the 6-month
// holding period AND a matured 1-month pre-retirement notice (consumed by
// the withdrawal); shares the 2-per-rolling-year cap with contingent
// withdrawals. The early-withdrawal tax rule applies identically.
func (d *deps) fcyRetirementWithdraw(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	id := r.PathValue("id")
	if !d.fcyMemberExists(w, id) {
		return
	}
	var in struct {
		AmountCents int64  `json:"amount_cents"`
		TxID        string `json:"tx_id,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.AmountCents <= 0 {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_AMOUNT",
			errors.New("amount_cents must be positive (integer US cents)"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	txID := in.TxID
	if txID == "" {
		txID = newFCYTxID()
	}
	ref := fcyRef(tenant, id, "ret-"+txID)
	if ledgerReferences(d.ledger, "fcy:")[ref] {
		a, _ := d.fcy.Account(tenant, id)
		httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
			"account": fcyView(id, a), "tx_id": txID, "reference": ref, "duplicate": true,
		})
		return
	}
	now := time.Now().UTC()
	rateMille := regx.FCYEarlyWithdrawalTaxMille()
	// Wave 9 withholding-at-payout (same rule as fcyWithdraw).
	var previewTax fcy.Cents
	if cur, ok := d.fcy.Account(tenant, id); ok {
		previewTax = fcy.EarlyWithdrawalTax(cur, fcy.Cents(in.AmountCents), now, rateMille)
	}
	post := func() error {
		if err := d.ensureFCYCustody(tenant); err != nil {
			return err
		}
		if previewTax > 0 {
			if err := d.ensureFCYTaxPayable(tenant); err != nil {
				return err
			}
		}
		_, err := d.moneyLedger().Post(tenant, "FCY retirement withdrawal "+txID, ref,
			fcyWithholdPostings(fcyMemberID(id), fcyCustodyID(tenant), fcyTaxPayableID(tenant),
				money.Kobo(in.AmountCents), money.Kobo(previewTax)))
		return err
	}
	a, tax, err := d.fcy.WithdrawRetirement(tenant, id, fcy.Cents(in.AmountCents), now, rateMille, post)
	if err != nil {
		fcyWithdrawError(w, err)
		return
	}
	early := tax.TaxCents > 0
	if early {
		if err := d.fcy.LinkTaxLedgerRef(tenant, id, tax.ID, ref); err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "TAX_LINK_FAILED", err)
			return
		}
		tax.LedgerRef = ref
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "fcy.retirement_withdrawal.posted",
		EntityType: "fcy_account", EntityID: id, After: map[string]any{
			"amount_cents": in.AmountCents, "tx_id": txID, "reference": ref,
			"early_withdrawal": early, "tax_cents": int64(tax.TaxCents),
			"net_cents": in.AmountCents - int64(tax.TaxCents),
		}})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{
		"account": fcyView(id, a), "tx_id": txID, "reference": ref,
		"early_withdrawal": early, "tax_remittance": fcyTaxView(tax),
		"gross_cents": in.AmountCents, "net_cents": in.AmountCents - int64(tax.TaxCents),
	})
}

// fcyTaxRemitted handles POST /api/v1/members/{id}/fcy/tax-remittances/{taxId}/remitted
// — marks the PFC's 21-day remittance of one early-withdrawal tax record
// as completed (staff; idempotent re-mark is a no-op read-back).
func (d *deps) fcyTaxRemitted(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	id := r.PathValue("id")
	if !d.fcyMemberExists(w, id) {
		return
	}
	taxID := r.PathValue("taxId")
	tenant := httpsrv.TenantOf(r)
	now := time.Now().UTC()
	tr, err := d.fcy.MarkTaxRemitted(tenant, id, taxID, now)
	if err != nil {
		switch {
		case errors.Is(err, fcy.ErrNoAccount):
			httpsrv.WriteError(w, http.StatusUnprocessableEntity, "NO_FCY_ACCOUNT", err)
		case errors.Is(err, fcy.ErrNoTaxRemittance):
			httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", err)
		default:
			httpsrv.WriteError(w, http.StatusInternalServerError, "REMIT_FAILED", err)
		}
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "fcy.tax_remitted",
		EntityType: "fcy_account", EntityID: id, After: map[string]any{
			"tax_id": taxID, "tax_cents": int64(tr.TaxCents), "remitted_at": now,
		}})
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"remittance": fcyTaxView(tr),
	})
}

// fcyBalance handles GET /api/v1/members/{id}/fcy/balance — the member's
// Fund VII balances (engine split + ledger projection, both USD cents).
func (d *deps) fcyBalance(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !d.fcyMemberExists(w, id) {
		return
	}
	if !fcyMemberRead(w, r, id) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	a, ok := d.fcy.Account(tenant, id)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NO_FCY_ACCOUNT",
			errors.New("no Fund VII account for member"))
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"account":              fcyView(id, a),
		"ledger_balance_cents": int64(d.ledger.Balance(fcyMemberID(id))),
	})
}

// fcyStatement handles GET /api/v1/members/{id}/fcy/statement?period=
// YYYY-MM — the member's Fund VII statement derived from the ledger
// journal (opening balance + transactions with a running balance, USD
// cents). The RSA account is credit-normal (liability).
func (d *deps) fcyStatement(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !d.fcyMemberExists(w, id) {
		return
	}
	if !fcyMemberRead(w, r, id) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	a, ok := d.fcy.Account(tenant, id)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NO_FCY_ACCOUNT",
			errors.New("no Fund VII account for member"))
		return
	}
	period := r.URL.Query().Get("period")
	if period == "" {
		period = time.Now().UTC().Format("2006-01")
	}
	opening, txns := memberStatementActivity(d.ledger, fcyMemberID(id), period)
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"account":       fcyView(id, a),
		"period":        period,
		"currency":      "USD",
		"opening_cents": int64(opening),
		"closing_cents": int64(d.ledger.Balance(fcyMemberID(id))),
		"transactions":  txns,
	})
}

// fcyInitiateReturn handles POST /api/v1/fcy/returns — the BR-22 return of
// an uncreditable FCY contribution (staff; called by the Temporal worker's
// InitiateFCYReturn activity with a service token). The cash leg is
// fail-closed and idempotent on the return reference: the unapplied-funds
// liability is cleared against the USD custody asset. A duplicate ref is
// 409 — the activity reconciles via the read-back GET.
func (d *deps) fcyInitiateReturn(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		Ref         string `json:"ref"`
		AmountCents int64  `json:"amount_cents"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		return
	}
	if in.Ref == "" || in.AmountCents <= 0 {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("ref and positive amount_cents are required"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	ledgerRef := fcyRef(tenant, "returns", in.Ref)
	post := func() error {
		if err := d.ensureFCYCustody(tenant); err != nil {
			return err
		}
		if err := d.moneyLedger().OpenAccount(ledger.Account{
			ID: fcyUnappliedID(tenant), TenantID: tenant,
			Name: "FCY unapplied funds (USD) " + tenant, Type: ledger.Liability, Currency: "USD",
		}); err != nil && !errors.Is(err, ledger.ErrAccountExist) {
			return err
		}
		amt := money.Kobo(in.AmountCents)
		// Return leg: clear the held obligation (liability debit) against
		// the custodial cash leaving (asset credit). The receipt side of an
		// uncreditable remittance credits the same liability account when booked.
		_, err := d.moneyLedger().Post(tenant, "FCY return "+in.Ref, ledgerRef, []ledger.Posting{
			{AccountID: fcyUnappliedID(tenant), Debit: amt},
			{AccountID: fcyCustodyID(tenant), Credit: amt},
		})
		return err
	}
	ret, err := d.fcy.InitiateReturn(tenant, in.Ref, fcy.Cents(in.AmountCents), time.Now().UTC(), post)
	if err != nil {
		switch {
		case errors.Is(err, fcy.ErrReturnExists):
			httpsrv.WriteError(w, http.StatusConflict, "FCY_RETURN_EXISTS", err)
		case errors.Is(err, fcy.ErrBadRef), errors.Is(err, fcy.ErrNonPositive):
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST", err)
		default:
			httpsrv.WriteError(w, http.StatusInternalServerError, "POST_FAILED", err)
		}
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "fcy.return.initiated",
		EntityType: "fcy_return", EntityID: in.Ref, After: map[string]any{
			"amount_cents": in.AmountCents, "reference": ledgerRef,
		}})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{
		"return": ret, "reference": ledgerRef,
	})
}

// fcyReturnGet handles GET /api/v1/fcy/returns/{ref} — the read-back probe
// the InitiateFCYReturn activity uses to reconcile duplicate-delivery 4xx
// responses (staff/service token).
func (d *deps) fcyReturnGet(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	ref := r.PathValue("ref")
	ret, ok := d.fcy.Return(httpsrv.TenantOf(r), ref)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("fcy return not found"))
		return
	}
	httpsrv.WriteJSON(w, http.StatusOK, ret)
}
