package benefit

// sla.go — Wave 13 (Track E, C4): the 48-hour benefits-processing SLA
// report PenCom touts. The report is READ-COMPUTED over the claim
// registers (no cron, no materialized rollups): GET
// /api/v1/reports/benefits-sla?period=YYYY-MM in cmd/member-svc loads
// the tenant's claim snapshots (kind "benefit.claim") and calls
// ComputeSLAReport.
//
// Semantics:
//
//   - Population: claims DECIDED in the period (DecidedAt inside
//     YYYY-MM, any terminal-or-later decision state — approved and
//     rejected claims both count: the SLA measures processing TIME,
//     not approval rate).
//   - Clock: SubmittedAt -> DecidedAt. within_48h counts durations
//     <= the SLA window, so a claim decided in EXACTLY the window
//     (boundary, e.g. exactly 48.0h) is WITHIN — PenCom's "48-hour
//     processing" promise is a deadline, not a breach trigger.
//   - breaches[] lists every claim over the window with its hours.
//   - avg_hours / p95_hours are over the decided population (p95 is
//     nearest-rank).
//   - decided -> paid leg: where PaidAt is recorded (claims paid after
//     the Wave-13 timestamp landed — older snapshot payloads carry no
//     paid_at and are simply excluded, never estimated), paid_count /
//     avg_paid_hours report the payout leg for the same population.
//
// The SLA window defaults to 48h and is overridable via the
// BENEFIT_SLA_HOURS env var (integer hours) for circular changes
// without a redeploy.

import (
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"time"

	"github.com/munisp/pfaengine/internal/persist"
)

// DefaultSLAHours is PenCom's touted 48-hour benefit-processing window.
const DefaultSLAHours = 48

// SLAWindow resolves the SLA window from BENEFIT_SLA_HOURS (integer
// hours), defaulting to 48h. A malformed value falls back to the
// default — the report never fails on configuration.
func SLAWindow() time.Duration {
	if v := os.Getenv("BENEFIT_SLA_HOURS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return time.Duration(n) * time.Hour
		}
	}
	return DefaultSLAHours * time.Hour
}

// SLABreach is one claim over the SLA window.
type SLABreach struct {
	ClaimID     string    `json:"claim_id"`
	RSAID       string    `json:"rsa_id"`
	Type        ClaimType `json:"type"`
	SubmittedAt time.Time `json:"submitted_at"`
	DecidedAt   time.Time `json:"decided_at"`
	Hours       float64   `json:"hours"`
}

// SLAReport is the computed 48-hour SLA report for one period.
type SLAReport struct {
	Period        string      `json:"period"`
	SLAHours      int         `json:"sla_hours"`
	ClaimsDecided int         `json:"claims_decided"`
	WithinSLA     int         `json:"within_48h"`
	Pct           float64     `json:"pct"`
	AvgHours      float64     `json:"avg_hours"`
	P95Hours      float64     `json:"p95_hours"`
	Breaches      []SLABreach `json:"breaches"`
	// decided -> paid leg (only over claims carrying paid_at; see the
	// file comment). PaidCount=0 means "no payout data", not zero
	// payouts.
	PaidCount    int     `json:"paid_count"`
	AvgPaidHours float64 `json:"avg_paid_hours,omitempty"`
}

// ClaimsFromSnapshots unmarshals the claim register out of a generic
// snapshot list (the member-svc SLA route loads the tenant's snapshots
// and filters here; foreign kinds are ignored). A malformed payload is
// a hard error — the report never guesses.
func ClaimsFromSnapshots(snaps []persist.Snapshot) ([]Claim, error) {
	var out []Claim
	for _, sn := range persist.OfKind(snaps, kindClaim) {
		var c Claim
		if err := json.Unmarshal(sn.Payload, &c); err != nil {
			return nil, fmt.Errorf("benefit: sla: snapshot %s: %w", sn.EntityID, err)
		}
		out = append(out, c)
	}
	return out, nil
}

// ComputeSLAReport computes the SLA report for period "YYYY-MM" over
// the given claims (see the file comment for the semantics). An empty
// population yields a zero report (Pct is 0 — there is nothing to
// attest).
func ComputeSLAReport(claims []Claim, period string, sla time.Duration) (SLAReport, error) {
	rep := SLAReport{Period: period, SLAHours: int(sla / time.Hour), Breaches: []SLABreach{}}
	start, err := time.Parse("2006-01", period)
	if err != nil {
		return rep, fmt.Errorf("benefit: sla: period %q must be YYYY-MM", period)
	}
	end := start.AddDate(0, 1, 0)
	var hours []float64
	var total, paidTotal float64
	for _, c := range claims {
		if c.DecidedAt.IsZero() || c.DecidedAt.Before(start) || !c.DecidedAt.Before(end) {
			continue
		}
		d := c.DecidedAt.Sub(c.SubmittedAt)
		h := d.Hours()
		rep.ClaimsDecided++
		total += h
		hours = append(hours, h)
		if d <= sla { // boundary: exactly the SLA window is WITHIN
			rep.WithinSLA++
		} else {
			rep.Breaches = append(rep.Breaches, SLABreach{
				ClaimID: c.ID, RSAID: c.RSAID, Type: c.Type,
				SubmittedAt: c.SubmittedAt, DecidedAt: c.DecidedAt, Hours: h,
			})
		}
		if !c.PaidAt.IsZero() {
			rep.PaidCount++
			paidTotal += c.PaidAt.Sub(c.DecidedAt).Hours()
		}
	}
	if rep.ClaimsDecided > 0 {
		rep.Pct = round2(100 * float64(rep.WithinSLA) / float64(rep.ClaimsDecided))
		rep.AvgHours = round2(total / float64(rep.ClaimsDecided))
		sort.Float64s(hours)
		rep.P95Hours = round2(percentile95(hours))
	}
	if rep.PaidCount > 0 {
		rep.AvgPaidHours = round2(paidTotal / float64(rep.PaidCount))
	}
	// Deterministic breach order: worst offenders first.
	sort.Slice(rep.Breaches, func(i, j int) bool { return rep.Breaches[i].Hours > rep.Breaches[j].Hours })
	return rep, nil
}

// percentile95 returns the nearest-rank p95 of a sorted slice (empty ->
// 0).
func percentile95(sorted []float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := (95*len(sorted) + 99) / 100 // ceil(0.95*n)
	if rank > len(sorted) {
		rank = len(sorted)
	}
	return sorted[rank-1]
}

func round2(f float64) float64 { return float64(int(f*100+0.5)) / 100 }
