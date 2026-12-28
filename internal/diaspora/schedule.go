package diaspora

// schedule.go — Wave 33 Track 4: recurring standing remittances and the
// HMAC-verified funding webhook seam.
//
// RunDueSchedules creates remittance ROWS only (INITIATED) — funding is
// external (the sponsor's card/wire confirms via the webhook, exactly
// like an ad-hoc remittance). The run is idempotent per (schedule, due
// date): the unique (tenant, schedule_id, due_date) anchor in Postgres
// plus the in-memory scan mean a re-run — or a crash mid-run — never
// duplicates a row, and next_run advances exactly once per fulfilment.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// dayOfUTC truncates to the UTC calendar day (schedule dates are
// date-only).
func dayOfUTC(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
}

// CreateSchedule opens a recurring standing remittance against a GRANTED
// link (sponsor ACTIVE). Funding terms are frozen once created — a change
// of terms is a new schedule.
func (r *Rail) CreateSchedule(tenant, linkID, currency string, amountCents int64, cadence string, nextRun, at time.Time) (Schedule, error) {
	currency = strings.ToUpper(strings.TrimSpace(currency))
	cadence = strings.ToUpper(strings.TrimSpace(cadence))
	if !validCurrency(currency) {
		return Schedule{}, ErrBadCurrency
	}
	if amountCents <= 0 {
		return Schedule{}, ErrBadAmount
	}
	if cadence != "WEEKLY" && cadence != "MONTHLY" {
		return Schedule{}, ErrBadCadence
	}
	r.mu.Lock()
	l, ok := r.links[tenant][linkID]
	if !ok {
		r.mu.Unlock()
		return Schedule{}, ErrLinkNotFound
	}
	if s := r.sponsors[tenant][l.SponsorID]; s.Status != SponsorActive {
		r.mu.Unlock()
		return Schedule{}, fmt.Errorf("%w: sponsor %s is %s", ErrSponsorNotActive, l.SponsorID, s.Status)
	}
	if l.Consent != ConsentGranted {
		r.mu.Unlock()
		return Schedule{}, ErrConsentNotGranted
	}
	sc := Schedule{
		ID: r.nextID(tenant, "dsc"), TenantID: tenant, SponsorID: l.SponsorID,
		LinkID: l.ID, BeneficiaryRSA: l.BeneficiaryRSA, Currency: currency,
		AmountCents: amountCents, Cadence: cadence, Active: true,
		NextRun: dayOfUTC(nextRun), CreatedAt: at.UTC(),
	}
	if r.schedules[tenant] == nil {
		r.schedules[tenant] = map[string]Schedule{}
	}
	r.schedules[tenant][sc.ID] = sc
	r.mu.Unlock()
	r.writeThroughSchedule(sc)
	return sc, nil
}

// SetScheduleActive pauses/resumes a schedule.
func (r *Rail) SetScheduleActive(tenant, id string, active bool) (Schedule, error) {
	r.mu.Lock()
	sc, ok := r.schedules[tenant][id]
	if !ok {
		r.mu.Unlock()
		return Schedule{}, ErrScheduleNotFound
	}
	if sc.Active == active {
		r.mu.Unlock()
		return sc, nil
	}
	sc.Active = active
	r.schedules[tenant][id] = sc
	r.mu.Unlock()
	r.writeThroughSchedule(sc)
	return sc, nil
}

// Schedule returns one schedule.
func (r *Rail) Schedule(tenant, id string) (Schedule, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sc, ok := r.schedules[tenant][id]
	return sc, ok
}

// Schedules lists a tenant's schedules by id.
func (r *Rail) Schedules(tenant string) []Schedule {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := []Schedule{}
	for _, sc := range r.schedules[tenant] {
		out = append(out, sc)
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].ID < out[i].ID {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

// advance returns the run date after d for the cadence.
func advance(cadence string, d time.Time) time.Time {
	if cadence == "WEEKLY" {
		return d.AddDate(0, 0, 7)
	}
	return d.AddDate(0, 1, 0)
}

// RunDueSchedules fulfils every active schedule whose next_run is on or
// before today: one INITIATED remittance row per (schedule, due date) at
// the CURRENT provider rate (the FX rate locks when the row is created),
// then next_run advances one cadence step. Idempotent: a re-run of the
// same day finds the row for (schedule, due date) and only advances the
// watermark; a crash between row creation and watermark advance is
// healed by the same dedupe on the next run.
//
// Fail-closed per schedule: FX unavailable, consent revoked or sponsor
// suspended skips THAT schedule (reported via OnError, watermark held so
// the next run retries) and never fails the whole run.
func (r *Rail) RunDueSchedules(ctx context.Context, tenant string, today time.Time) ([]Remittance, error) {
	today = dayOfUTC(today)
	fx := r.fxSnapshot()
	created := []Remittance{}

	r.mu.Lock()
	var due []Schedule
	for _, sc := range r.schedules[tenant] {
		if sc.Active && !sc.NextRun.After(today) {
			due = append(due, sc)
		}
	}
	r.mu.Unlock()

	for _, sc := range due {
		r.mu.Lock()
		cur := r.schedules[tenant][sc.ID]
		if !cur.Active || cur.NextRun.After(today) {
			r.mu.Unlock()
			continue // paused / advanced concurrently
		}
		l, lok := r.links[tenant][cur.LinkID]
		s := r.sponsors[tenant][cur.SponsorID]
		switch {
		case !lok || l.Consent != ConsentGranted:
			r.mu.Unlock()
			OnError(fmt.Errorf("diaspora: schedule %s skipped — consent not granted", cur.ID))
			continue
		case s.Status != SponsorActive:
			r.mu.Unlock()
			OnError(fmt.Errorf("diaspora: schedule %s skipped — sponsor %s is %s", cur.ID, cur.SponsorID, s.Status))
			continue
		}
		dueDate := cur.NextRun
		// Idempotency anchor: already created for (schedule, due date)?
		exists := false
		for _, rem := range r.remittances[tenant] {
			if rem.ScheduleID == cur.ID && rem.DueDate == dueDate.Format("2006-01-02") {
				exists = true
				break
			}
		}
		if exists {
			// Crash recovery: advance the watermark without duplicating.
			cur.LastRunDate = &dueDate
			cur.NextRun = advance(cur.Cadence, dueDate)
			r.schedules[tenant][cur.ID] = cur
			r.mu.Unlock()
			r.writeThroughSchedule(cur)
			continue
		}
		r.mu.Unlock()

		if fx == nil {
			OnError(fmt.Errorf("diaspora: schedule %s skipped: %w", cur.ID, ErrFXUnavailable))
			continue
		}
		rate, err := fx.RateMicros(ctx, cur.Currency)
		if err != nil {
			OnError(fmt.Errorf("diaspora: schedule %s skipped: %w", cur.ID, err))
			continue
		}
		ngn := Convert(cur.AmountCents, rate)
		if ngn <= 0 {
			OnError(fmt.Errorf("diaspora: schedule %s skipped — amount too small at current rate", cur.ID))
			continue
		}

		r.mu.Lock()
		// Re-check under the lock (consent may have flipped meanwhile).
		l = r.links[tenant][cur.LinkID]
		cur = r.schedules[tenant][sc.ID]
		if l.Consent != ConsentGranted || !cur.Active || cur.NextRun.After(today) {
			r.mu.Unlock()
			continue
		}
		rem := r.newRemittanceLocked(tenant, l, cur.Currency, cur.AmountCents, rate, money.Kobo(ngn), cur.ID, cur.NextRun.Format("2006-01-02"), today)
		cur.LastRunDate = &dueDate
		cur.NextRun = advance(cur.Cadence, dueDate)
		r.schedules[tenant][cur.ID] = cur
		r.mu.Unlock()
		r.writeThroughRemittance(rem)
		r.writeThroughSchedule(cur)
		created = append(created, rem)
	}
	return created, nil
}

// ---- funding webhook (HMAC seam) ----------------------------------------

// FundingWebhookSecret resolves the shared HMAC secret from
// DIASPORA_FUNDING_WEBHOOK_SECRET. Empty fails the webhook closed (503).
func FundingWebhookSecret() []byte {
	return []byte(strings.TrimSpace(os.Getenv("DIASPORA_FUNDING_WEBHOOK_SECRET")))
}

// SignFunding computes "sha256=<hex HMAC-SHA256 of body>" — the
// X-Diaspora-Signature header value partners send and tests mint.
func SignFunding(secret, body []byte) string {
	h := hmac.New(sha256.New, secret)
	h.Write(body)
	return "sha256=" + hex.EncodeToString(h.Sum(nil))
}

// VerifyFundingSignature reports whether the header is the valid HMAC of
// the raw body under the secret (constant-time compare). An empty secret
// never verifies — fail closed.
func VerifyFundingSignature(secret, body []byte, header string) bool {
	if len(secret) == 0 {
		return false
	}
	return hmac.Equal([]byte(SignFunding(secret, body)), []byte(strings.TrimSpace(header)))
}
