package main

// --- Wave 13 Track B: PPP + child RSA ---
// Routes for the R2 PPP corrections: the 24-hour contingent-withdrawal
// payout SLA (initiate / mark-paid / live SLA report) and child RSA
// registration (under-18 RSAs opened by a parent/guardian). The PPP
// contingent split itself is configured at boot (PPP_CONTINGENT_PCT; see
// pppContingentPctFromEnv and the 40/60-vs-50/50 gazette-conflict note on
// micropension.ContingentPct).

import (
	"context"
	"errors"
	"log"
	"net/http"
	"sort"
	"strconv"
	"time"

	"github.com/munisp/pfaengine/internal/audit"
	"github.com/munisp/pfaengine/internal/httpsrv"
	"github.com/munisp/pfaengine/internal/liveness"
	"github.com/munisp/pfaengine/internal/member"
	"github.com/munisp/pfaengine/internal/micropension"
	"github.com/munisp/pfaengine/internal/money"
	"github.com/munisp/pfaengine/internal/store"
)

// purposeChildRSA is the NDPA consent purpose a guardian grants before a
// child RSA may be opened. The Wave-4 consent_record step is NEVER
// backfilled, so the consent must exist explicitly (kyc.Service) and the
// RSA carries its reference.
const purposeChildRSA = "child_rsa"

// pppContingentPctFromEnv reads PPP_CONTINGENT_PCT (0–100). nil = the
// engine default (micropension.ContingentPct, 50). REGULATORY CONFLICT
// (Oct 2026): a law-firm summary of the Sep-2025 PPP Guidelines gives
// 50/50, PenCom officials describe 40/60, and the gazette is unverified —
// ops must confirm the ratio before go-live, then set this variable. An
// unset variable keeps the default; an out-of-range value fails safe to
// the default with a loud warning.
func pppContingentPctFromEnv() *int {
	v := httpsrv.Getenv("PPP_CONTINGENT_PCT", "")
	if v == "" {
		return nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 || n > 100 {
		log.Printf("member-svc: PPP_CONTINGENT_PCT=%q invalid (want 0-100) — failing safe to the default %d%%", v, micropension.ContingentPct)
		return nil
	}
	return &n
}

// microContingentPct resolves the effective contingent split for new PPP
// accounts: the env override when set, else the engine default.
func (d *deps) microContingentPct() int {
	if d.microSplitPct != nil {
		return *d.microSplitPct
	}
	return micropension.ContingentPct
}

// microAccount returns the member's PPP account under the lock.
func (d *deps) microAccount(personID string) (*micropension.Account, bool) {
	d.microMu.Lock()
	defer d.microMu.Unlock()
	a, ok := d.micro[personID]
	return a, ok
}

// persistMicroWithdrawal write-throughs one SLA row (best-effort: a
// persistence failure is logged, never fatal to the payout flow).
// deviceID is the OPTIONAL opaque client device id captured at the
// withdrawal request (Wave 26, 0042; ” when the client omitted it or on
// the settle re-save, which never clobbers the stored value).
func (d *deps) persistMicroWithdrawal(ctx context.Context, tenant, personID string, w micropension.Withdrawal, deviceID string) {
	if d.microRepo == nil {
		return
	}
	rec := store.MicropensionWithdrawal{
		ID: w.ID, TenantID: tenant, PersonID: personID, Amount: w.Amount,
		RequestedAt: w.RequestedAt, DueAt: w.DueAt, PaidAt: w.PaidAt, Breach: w.Breach,
		DeviceID: deviceID,
	}
	if err := d.microRepo.SaveWithdrawal(ctx, rec); err != nil {
		log.Printf("member-svc: micropension withdrawal %s write-through: %v", w.ID, err)
	}
}

// --- Wave 20 Track A: durable PPP account registry ---

// persistMicroAccount write-throughs the whole PPP account row
// (best-effort, mirroring persistMicroWithdrawal: a persistence failure
// is logged, never fatal to the member flow). Callers pass a copy taken
// under d.microMu so the durable row never races a live mutation. Nil
// repo = no-op (in-memory mode).
func (d *deps) persistMicroAccount(ctx context.Context, tenant, personID string, acct micropension.Account) {
	if d.microAcctRepo == nil {
		return
	}
	row := micropension.AccountRow{TenantID: tenant, PersonID: personID, Account: acct}
	if err := d.microAcctRepo.SaveAccount(ctx, row); err != nil {
		log.Printf("member-svc: micropension account %s write-through: %v", personID, err)
	}
}

// restoreMicroAccounts rehydrates one tenant's durable PPP account
// registry (micropension_account, Wave 20 Track A write-through) into
// the in-memory account map, DB-wins per person (see
// micropension.RestoreAccounts): balances, the Sep-2025 seasoning
// clocks, the split override and the one-way CPS-conversion flag survive
// restarts; in-memory-only accounts the durable store does not know are
// kept untouched. Runs BEFORE restoreMicroWithdrawals so the durable
// SLA register overlays the restored accounts. Nil-safe: no repo, no-op.
func (d *deps) restoreMicroAccounts(ctx context.Context, tenant string) error {
	if d.microAcctRepo == nil {
		return nil
	}
	rows, err := d.microAcctRepo.LoadAccounts(ctx, tenant)
	if err != nil {
		return err
	}
	d.microMu.Lock()
	defer d.microMu.Unlock()
	micropension.RestoreAccounts(d.micro, rows)
	return nil
}

// --- end Wave 20 Track A: durable PPP account registry ---

// --- Wave 14 Track B: micro-SLA boot restore ---

// restoreMicroWithdrawals rehydrates one tenant's durable
// contingent-withdrawal SLA register (micropension_withdrawal, Wave 13
// Track B write-through) into the in-memory PPP accounts, DB-wins per
// account (see micropension.Account.RestoreWithdrawals). The PPP
// balances themselves restore from micropension_account (Wave 20 Track
// A, restoreMicroAccounts runs first); accounts with no durable account
// row (pre-Wave-20 data, or write-through degraded mode) get a shell
// carrying the restored register (OwnerID keeps withdrawal-ID minting
// owner-prefixed) so the 24-hour payout SLA report survives restarts.
// Accounts with no durable rows are left untouched. Nil-safe: no repo,
// no-op.
func (d *deps) restoreMicroWithdrawals(ctx context.Context, tenant string) error {
	if d.microRepo == nil {
		return nil
	}
	rows, err := d.microRepo.LoadWithdrawals(ctx, tenant)
	if err != nil {
		return err
	}
	byPerson := map[string][]micropension.Withdrawal{}
	order := []string{}
	for _, r := range rows {
		if _, seen := byPerson[r.PersonID]; !seen {
			order = append(order, r.PersonID)
		}
		byPerson[r.PersonID] = append(byPerson[r.PersonID], micropension.Withdrawal{
			ID: r.ID, Amount: r.Amount, RequestedAt: r.RequestedAt,
			DueAt: r.DueAt, PaidAt: r.PaidAt, Breach: r.Breach,
		})
	}
	d.microMu.Lock()
	defer d.microMu.Unlock()
	for _, personID := range order {
		acct, ok := d.micro[personID]
		if !ok {
			acct = &micropension.Account{OwnerID: personID}
			d.micro[personID] = acct
		}
		acct.RestoreWithdrawals(byPerson[personID])
	}
	return nil
}

// --- end Wave 14 Track B: micro-SLA boot restore ---

// microWithdraw handles POST /api/v1/members/{id}/micropension/withdrawals
// — initiate a PPP contingent-balance withdrawal (staff). The engine
// enforces the Sep-2025 rules (3-month seasoning from account opening,
// 7-day cadence) and stamps the 24-hour payout SLA clock; the withdrawal
// settles via the MarkPaid route. Child RSAs are blocked from ALL
// withdrawals until the holder turns 18 (member.Registry.
// WithdrawalBlocked — fail-closed when the DOB is missing).
//
// Wave 20 (Track B): amounts at or above the liveness pairing threshold
// (LIVENESS_REQUIRED_ABOVE_KOBO, default ₦1,000,000) additionally require
// a single-use pairing ticket (liveness_ticket) bound to
// action_type "withdrawal", action_ref "micropension:{memberID}" — proof
// the member passed a live challenge FOR this action, not another one
// (replay-across-actions defence; docs/LIVENESS.md).
func (d *deps) microWithdraw(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	id := r.PathValue("id")
	var in struct {
		AmountKobo     int64  `json:"amount_kobo"`
		LivenessTicket string `json:"liveness_ticket,omitempty"`
		// DeviceID is the OPTIONAL opaque client device id (Wave 26;
		// X-Device-ID header wins — see device.go). Fail-open capture.
		DeviceID string `json:"device_id,omitempty"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	acct, ok := d.microAccount(id)
	if !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("no PPP account for member"))
		return
	}
	// Wave 20 pairing gate: at/above the threshold a valid ticket is
	// mandatory (fail-closed 403 LIVENESS_PAIRING_REQUIRED).
	if in.AmountKobo >= d.livenessPairingThresholdKobo() {
		if !d.requireLivenessPairing(w, r, liveness.ActionTypeWithdrawal, "micropension:"+id, in.LivenessTicket) {
			return
		}
	}
	// Under-18 withdrawal block: child RSAs cannot withdraw until 18
	// (fail-closed on missing DOB).
	blocked, err := d.members.WithdrawalBlocked(id, time.Now().UTC())
	if err == nil && blocked {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "MINOR_WITHDRAWAL_BLOCKED", member.ErrMinorWithdrawal)
		return
	}
	d.microMu.Lock()
	err = acct.WithdrawContingent(money.Kobo(in.AmountKobo), time.Now().UTC())
	var (
		rec      micropension.Withdrawal
		acctCopy micropension.Account
	)
	if err == nil {
		if len(acct.Withdrawals) > 0 {
			rec = acct.Withdrawals[len(acct.Withdrawals)-1]
		}
		acctCopy = *acct // durable snapshot under the lock (Wave 20 Track A)
	}
	d.microMu.Unlock()
	if err != nil {
		code := "WITHDRAWAL_REJECTED"
		switch {
		case errors.Is(err, micropension.ErrInsufficient):
			code = "INSUFFICIENT_CONTINGENT"
		case errors.Is(err, micropension.ErrSeasoning):
			code = "SEASONING"
		case errors.Is(err, micropension.ErrWithdrawalCadence):
			code = "CADENCE"
		case errors.Is(err, micropension.ErrNonPositive):
			code = "BAD_AMOUNT"
		}
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, code, err)
		return
	}
	tenant := httpsrv.TenantOf(r)
	// Wave 26: OPTIONAL device capture (fail-open) — the withdrawal leg
	// is where A5 strikes, so it honestly carries device context.
	deviceID := deviceIDFrom(r, in.DeviceID)
	d.persistMicroWithdrawal(r.Context(), tenant, id, rec, deviceID)
	d.registerDevice(r.Context(), tenant, id, deviceID)
	d.persistMicroAccount(r.Context(), tenant, id, acctCopy) // Wave 20 Track A
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "micropension.withdrawal.requested",
		EntityType: "micropension_withdrawal", EntityID: rec.ID,
		After: map[string]any{"person_id": id, "amount_kobo": int64(rec.Amount),
			"requested_at": rec.RequestedAt, "due_at": rec.DueAt,
			// Only the capture fact is audited, never the raw id.
			"device_captured": deviceID != ""}})
	httpsrv.WriteJSON(w, http.StatusCreated, rec)
}

// microMarkPaid handles POST /api/v1/micropension/withdrawals/{id}/paid
// — settle a contingent withdrawal's 24-hour SLA clock (staff). Paying
// at exactly due_at is on time; strictly after latches the breach flag.
// Idempotent-safe: re-marking a settled withdrawal is 409 (payout
// evidence never rewrites).
func (d *deps) microMarkPaid(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	id := r.PathValue("id")
	tenant := httpsrv.TenantOf(r)
	d.microMu.Lock()
	var (
		settled  *micropension.Withdrawal
		ownerID  string
		markErr  error
		searched bool
	)
	for personID, acct := range d.micro {
		if _, ok := acct.Withdrawal(id); !ok {
			continue
		}
		searched = true
		settled, markErr = acct.MarkWithdrawalPaid(id, time.Now().UTC())
		ownerID = personID
		break
	}
	d.microMu.Unlock()
	if !searched {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", micropension.ErrWithdrawalNotFound)
		return
	}
	if markErr != nil {
		httpsrv.WriteError(w, http.StatusConflict, "ALREADY_PAID", markErr)
		return
	}
	// Settle re-save carries no device id (''): the upsert only advances
	// paid_at/breach, so the request-time capture is never clobbered.
	d.persistMicroWithdrawal(r.Context(), tenant, ownerID, *settled, "")
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "micropension.withdrawal.paid",
		EntityType: "micropension_withdrawal", EntityID: id,
		After: map[string]any{"person_id": ownerID, "paid_at": settled.PaidAt, "breach": settled.Breach}})
	httpsrv.WriteJSON(w, http.StatusOK, settled)
}

// microSLAReport handles GET /api/v1/micropension/sla-report?tenant=
// (staff) — the live 24-hour payout SLA picture, computed on read from
// the engine's withdrawal registers: on-time settlements, late
// settlements, OPEN breaches (unpaid past due_at), and the average
// payout latency in hours.
func (d *deps) microSLAReport(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	tenant := httpsrv.TenantOf(r)
	now := time.Now().UTC()
	type openBreach struct {
		ID          string    `json:"id"`
		PersonID    string    `json:"person_id"`
		AmountKobo  int64     `json:"amount_kobo"`
		RequestedAt time.Time `json:"requested_at"`
		DueAt       time.Time `json:"due_at"`
		HoursOpen   float64   `json:"hours_open"`
	}
	var (
		onTime, late int
		breaches     []openBreach
		totalHours   float64
	)
	d.microMu.Lock()
	for personID, acct := range d.micro {
		// Tenant scope: skip accounts whose person is durably registered
		// to a different tenant; unknown persons stay included (the
		// in-memory account map predates tenant tagging).
		if p, ok := d.members.Person(personID); ok && p.TenantID != tenant {
			continue
		}
		for _, wd := range acct.WithdrawalRegister(now) {
			switch {
			case wd.PaidAt == nil:
				if wd.Breach {
					breaches = append(breaches, openBreach{
						ID: wd.ID, PersonID: personID, AmountKobo: int64(wd.Amount),
						RequestedAt: wd.RequestedAt, DueAt: wd.DueAt,
						HoursOpen: now.Sub(wd.RequestedAt).Hours(),
					})
				}
			case wd.Breach:
				late++
				totalHours += wd.PaidAt.Sub(wd.RequestedAt).Hours()
			default:
				onTime++
				totalHours += wd.PaidAt.Sub(wd.RequestedAt).Hours()
			}
		}
	}
	d.microMu.Unlock()
	sort.Slice(breaches, func(i, j int) bool { return breaches[i].DueAt.Before(breaches[j].DueAt) })
	avg := 0.0
	if paid := onTime + late; paid > 0 {
		avg = totalHours / float64(paid)
	}
	if breaches == nil {
		breaches = []openBreach{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"tenant": tenant, "as_of": now,
		"on_time": onTime, "late": late,
		"open_breaches": breaches, "avg_hours": avg,
	})
}

// childRSAOpen handles POST /api/v1/members/child-rsa — register an
// under-18 RSA for the child of an ACTIVE adult guardian (staff). The
// guardian's NDPA consent (purpose child_rsa) must be recorded and
// referenced — consent_record is never backfilled, so the reference ties
// the RSA to an explicit consent artefact. All DOB validations fail
// closed.
func (d *deps) childRSAOpen(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	var in struct {
		GuardianID   string `json:"guardian_id"`
		ChildName    string `json:"child_name"`
		DOB          string `json:"dob"`
		FundID       string `json:"fund_id"`
		Relationship string `json:"relationship"`
		ConsentRef   string `json:"consent_ref"`
	}
	if err := decode(r, &in); err != nil {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_JSON", err)
		return
	}
	if in.ChildName == "" || in.GuardianID == "" {
		httpsrv.WriteError(w, http.StatusBadRequest, "BAD_REQUEST",
			errors.New("guardian_id and child_name are required"))
		return
	}
	// Consent must be recorded (never backfilled): a granted,
	// non-withdrawn child_rsa consent for the guardian, and the request's
	// consent_ref must tie to it.
	if !d.guardianConsentRecorded(in.GuardianID, in.ConsentRef) {
		httpsrv.WriteError(w, http.StatusUnprocessableEntity, "CONSENT_REQUIRED", member.ErrConsentRequired)
		return
	}
	tenant := httpsrv.TenantOf(r)
	child, rsa, err := d.members.OpenChildRSA(tenant, member.ChildRSAInput{
		GuardianID: in.GuardianID, ChildName: in.ChildName, DOB: in.DOB,
		FundID: in.FundID, Relationship: in.Relationship, ConsentRef: in.ConsentRef,
	})
	if err != nil {
		code := "CHILD_RSA_REJECTED"
		status := http.StatusUnprocessableEntity
		switch {
		case errors.Is(err, member.ErrNotFound):
			code, status = "GUARDIAN_NOT_FOUND", http.StatusNotFound
		case errors.Is(err, member.ErrGuardianNotActive):
			code = "GUARDIAN_NOT_ACTIVE"
		case errors.Is(err, member.ErrGuardianNotAdult):
			code = "GUARDIAN_NOT_ADULT"
		case errors.Is(err, member.ErrChildNotMinor):
			code = "CHILD_NOT_MINOR"
		case errors.Is(err, member.ErrConsentRequired):
			code = "CONSENT_REQUIRED"
		case errors.Is(err, member.ErrRelationshipRequired):
			code = "RELATIONSHIP_REQUIRED"
		}
		httpsrv.WriteError(w, status, code, err)
		return
	}
	d.audit.Append(audit.Record{TenantID: tenant, Actor: "member-svc", Action: "member.child_rsa.opened",
		EntityType: "rsa_account", EntityID: rsa.ID,
		After: map[string]any{"child_person_id": child.ID, "guardian_person_id": in.GuardianID,
			"relationship": in.Relationship, "consent_ref": in.ConsentRef}})
	httpsrv.WriteJSON(w, http.StatusCreated, map[string]any{
		"child_person_id": child.ID, "rsa": rsa,
	})
}

// guardianConsentRecorded reports whether the guardian has a granted,
// non-withdrawn child_rsa consent whose ID matches ref (fail-closed: an
// empty ref or no matching consent fails).
func (d *deps) guardianConsentRecorded(guardianID, ref string) bool {
	if ref == "" || d.kyc == nil {
		return false
	}
	for _, c := range d.kyc.Consents(guardianID) {
		if c.Purpose == purposeChildRSA && c.Granted && c.WithdrawnAt.IsZero() && c.ID == ref {
			return true
		}
	}
	return false
}

// guardianChildren handles GET /api/v1/members/{id}/guardian-children —
// the child RSAs registered under a guardian (staff).
func (d *deps) guardianChildren(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	id := r.PathValue("id")
	if _, ok := d.members.Person(id); !ok {
		httpsrv.WriteError(w, http.StatusNotFound, "NOT_FOUND", errors.New("guardian not found"))
		return
	}
	children := d.members.ChildrenByGuardian(id)
	if children == nil {
		children = []*member.RSA{}
	}
	httpsrv.WriteJSON(w, http.StatusOK, map[string]any{
		"guardian_id": id, "children": children,
	})
}
