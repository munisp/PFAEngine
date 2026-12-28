package main

// Wave 33 Track 2 (lead integration): the weekly union micro-debit sweep
// the scheduler calls on cron (SCHED_COOP_WEEKLY_DEBITS). Iterates the
// tenant's ACTIVE unions and runs the idempotent market-day debit for the
// current week — the per-union route POST /api/v1/unions/{id}/debits:run
// stays available for staff re-runs of a single union.

import (
	"net/http"
	"time"

	"github.com/munisp/pfaengine/internal/coop"
	"github.com/munisp/pfaengine/internal/httpsrv"
)

// jobCoopWeeklyDebits handles POST /api/v1/jobs/coop-weekly-debits
// (?week_start=YYYY-MM-DD override; defaults to the Monday of the current
// week). Idempotent per (union, member, week) — the engine's deterministic
// ledger reference plus the WORM coop_debit_run unique key make a re-run
// a no-op.
func (d *deps) jobCoopWeeklyDebits(w http.ResponseWriter, r *http.Request) {
	if !requireStaff(w, r) {
		return
	}
	if coopEng == nil {
		httpsrv.WriteError(w, http.StatusServiceUnavailable, "COOP_UNCONFIGURED",
			errString("coop engine not configured"))
		return
	}
	tenant := httpsrv.TenantOf(r)
	started := time.Now().UTC()

	weekStart := mondayOf(started)
	if raw := r.URL.Query().Get("week_start"); raw != "" {
		parsed, err := time.Parse("2006-01-02", raw)
		if err != nil {
			httpsrv.WriteError(w, http.StatusBadRequest, "BAD_WEEK_START", err)
			return
		}
		weekStart = parsed
	}

	if !coopEng.Restored(tenant) {
		if err := coopEng.Restore(r.Context(), tenant); err != nil {
			httpsrv.WriteError(w, http.StatusInternalServerError, "COOP_RESTORE_FAILED", err)
			return
		}
	}

	unions := coopEng.ListUnions(tenant)
	summaries := make([]map[string]any, 0, len(unions))
	totPosted, totFailed, totSkipped := 0, 0, 0
	var totCollected int64
	for _, u := range unions {
		if u.Status != coop.UnionActive {
			continue // suspended unions never debit
		}
		sum, err := coopEng.GenerateWeeklyDebits(r.Context(), tenant, u.ID, weekStart)
		if err != nil {
			summaries = append(summaries, map[string]any{
				"union_id": u.ID, "error": err.Error(),
			})
			continue
		}
		totPosted += sum.Posted
		totFailed += sum.Failed
		totSkipped += sum.Skipped
		totCollected += int64(sum.CollectedKobo)
		summaries = append(summaries, map[string]any{
			"union_id": u.ID, "posted": sum.Posted, "failed": sum.Failed,
			"skipped": sum.Skipped, "collected_kobo": int64(sum.CollectedKobo),
		})
	}
	d.writeJob(w, tenant, "coop-weekly-debits", started, map[string]any{
		"week_start":      weekStart.Format("2006-01-02"),
		"unions":          len(summaries),
		"posted":          totPosted,
		"failed":          totFailed,
		"skipped":         totSkipped,
		"collected_kobo":  totCollected,
		"union_summaries": summaries,
	})
}

// mondayOf returns the Monday (00:00 UTC) of the week containing t.
func mondayOf(t time.Time) time.Time {
	t = t.UTC()
	daysSinceMonday := (int(t.Weekday()) + 6) % 7
	return time.Date(t.Year(), t.Month(), t.Day()-daysSinceMonday, 0, 0, 0, 0, time.UTC)
}

type errString string

func (e errString) Error() string { return string(e) }
