package main

// Runner executes scheduled jobs with a single-run guard and a durable
// job_run ledger. Guard semantics: an in-process mutex covers concurrent
// cron ticks; when Postgres is configured, a job_run row with
// finished_at NULL additionally blocks cross-process/overlapping runs (a
// crashed run leaves a stale row — operators clear it after investigation;
// the run history makes that visible).

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os/exec"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/appx"
)

// RunRecord is one entry in the job_run ledger.
type RunRecord struct {
	ID         int64          `json:"id"`
	TenantID   string         `json:"tenant_id"`
	Job        string         `json:"job"`
	StartedAt  time.Time      `json:"started_at"`
	FinishedAt *time.Time     `json:"finished_at,omitempty"`
	OK         bool           `json:"ok"`
	Summary    map[string]any `json:"summary,omitempty"`
	Error      string         `json:"error,omitempty"`
}

// Runner carries the job execution state.
type Runner struct {
	baseURL string
	token   string
	tenant  string
	client  *http.Client

	// analyticsCmd is the optional shell command for the analytics refresh.
	analyticsCmd string

	// db is nil when DATABASE_URL is unset (in-memory ledger only).
	db *sql.DB

	mu      sync.Mutex
	running map[string]bool
	recent  []RunRecord // in-memory ring (last 100), always maintained
}

const recentCap = 100

// acquire takes the single-run guard. ok=false means another instance of
// the same job is still running and the tick must be skipped (loudly).
func (r *Runner) acquire(job string) (bool, error) {
	r.mu.Lock()
	if r.running[job] {
		r.mu.Unlock()
		return false, nil
	}
	r.running[job] = true
	r.mu.Unlock()
	if r.db != nil {
		var n int
		if err := r.db.QueryRow(
			`SELECT count(*) FROM job_run WHERE job = $1 AND finished_at IS NULL`, job,
		).Scan(&n); err != nil {
			r.release(job)
			return false, fmt.Errorf("single-run guard query: %w", err)
		}
		if n > 0 {
			r.release(job)
			return false, nil
		}
	}
	return true, nil
}

func (r *Runner) release(job string) {
	r.mu.Lock()
	delete(r.running, job)
	r.mu.Unlock()
}

// startRun inserts the in-flight job_run row (finished_at NULL) when the
// ledger is durable; the in-memory ring gets its entry on finish.
func (r *Runner) startRun(job string, started time.Time) (int64, error) {
	if r.db == nil {
		return 0, nil
	}
	var id int64
	err := r.db.QueryRow(
		`INSERT INTO job_run (tenant_id, job, started_at) VALUES ($1, $2, $3) RETURNING id`,
		r.tenant, job, started).Scan(&id)
	return id, err
}

// finishRun records the outcome: Postgres update + in-memory ring append.
func (r *Runner) finishRun(id int64, job string, started time.Time, ok bool,
	summary map[string]any, runErr string) {
	finished := time.Now().UTC()
	if r.db != nil {
		var raw []byte
		if summary != nil {
			raw, _ = json.Marshal(summary)
		}
		if _, err := r.db.Exec(
			`UPDATE job_run SET finished_at = $1, ok = $2, summary = $3, error = $4 WHERE id = $5`,
			finished, ok, nullableJSON(raw), nullableStr(runErr), id,
		); err != nil {
			log.Printf("scheduler: job_run finish update failed (job=%s id=%d): %v", job, id, err)
		}
	}
	rec := RunRecord{
		ID: id, TenantID: r.tenant, Job: job, StartedAt: started,
		FinishedAt: &finished, OK: ok, Summary: summary, Error: runErr,
	}
	r.mu.Lock()
	r.recent = append(r.recent, rec)
	if len(r.recent) > recentCap {
		r.recent = r.recent[len(r.recent)-recentCap:]
	}
	r.mu.Unlock()
	log.Printf("scheduler: job=%s ok=%v started=%s finished=%s error=%q summary=%v",
		job, ok, started.Format(time.RFC3339), finished.Format(time.RFC3339), runErr, summary)
}

func nullableJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

func nullableStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// runHTTPJob is one guarded tick of a member-svc job route.
func (r *Runner) runHTTPJob(job, path string) {
	ok, err := r.acquire(job)
	if err != nil {
		log.Printf("scheduler: job=%s guard error: %v", job, err)
		return
	}
	if !ok {
		log.Printf("scheduler: job=%s SKIPPED — previous instance still running", job)
		return
	}
	defer r.release(job)

	started := time.Now().UTC()
	id, err := r.startRun(job, started)
	if err != nil {
		log.Printf("scheduler: job=%s job_run insert failed (running without ledger row): %v", job, err)
	}
	summary, runErr := r.callMemberSvc(path)
	r.finishRun(id, job, started, runErr == "", summary, runErr)
}

// callMemberSvc invokes the staff-gated job route and decodes the
// {job, started_at, summary} envelope. Non-2xx is a loud failure.
func (r *Runner) callMemberSvc(path string) (map[string]any, string) {
	req, err := http.NewRequest(http.MethodPost, r.baseURL+path, nil)
	if err != nil {
		return nil, err.Error()
	}
	req.Header.Set("X-Tenant-ID", r.tenant)
	if r.token != "" {
		req.Header.Set("Authorization", "Bearer "+r.token)
	} else {
		// Dev bridge only (member-svc AUTH_DEV_MODE=true): legacy identity
		// headers reified into staff claims. See package doc.
		req.Header.Set("X-Actor", "scheduler")
		req.Header.Set("X-Actor-Role", "OPS")
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Sprintf("member-svc call: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Sprintf("read response: %v", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Sprintf("member-svc %s -> %d: %s", path, resp.StatusCode, truncate(string(body), 500))
	}
	var env struct {
		Job       string         `json:"job"`
		StartedAt time.Time      `json:"started_at"`
		Summary   map[string]any `json:"summary"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Sprintf("decode response: %v", err)
	}
	return env.Summary, ""
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}

// runAnalyticsRefresh executes the configured analytics refresh command
// (the gold-model refresh is the Python analytics job, not HTTP) under the
// same guard/ledger semantics as the HTTP jobs.
func (r *Runner) runAnalyticsRefresh() {
	r.runCmdJob(analyticsJobName, r.analyticsCmd, 30*time.Minute)
}

// runCmdJob runs a shell command as a guarded, ledger-recorded job.
func (r *Runner) runCmdJob(job, command string, timeout time.Duration) {
	ok, err := r.acquire(job)
	if err != nil {
		log.Printf("scheduler: job=%s guard error: %v", job, err)
		return
	}
	if !ok {
		log.Printf("scheduler: job=%s SKIPPED — previous instance still running", job)
		return
	}
	defer r.release(job)

	started := time.Now().UTC()
	id, err := r.startRun(job, started)
	if err != nil {
		log.Printf("scheduler: job=%s job_run insert failed (running without ledger row): %v", job, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	out, runErr := cmd.CombinedOutput()
	summary := map[string]any{"command": command, "output_tail": truncate(string(out), 2000)}
	errStr := ""
	if runErr != nil {
		errStr = fmt.Sprintf("exec: %v", runErr)
	}
	r.finishRun(id, job, started, runErr == nil, summary, errStr)
}

// recentRuns handles GET /v1/jobs/runs — newest-first run history (from
// Postgres when durable, else the in-memory ring).
func (r *Runner) recentRuns(w http.ResponseWriter, req *http.Request) {
	if r.db != nil {
		rows, err := r.db.Query(
			`SELECT id, tenant_id, job, started_at, finished_at, ok, summary, coalesce(error, '')
			 FROM job_run ORDER BY id DESC LIMIT 50`)
		if err != nil {
			appx.Err(w, http.StatusInternalServerError, "RUNS_QUERY_FAILED", err)
			return
		}
		defer rows.Close()
		out := []RunRecord{}
		for rows.Next() {
			var rec RunRecord
			var raw []byte
			if err := rows.Scan(&rec.ID, &rec.TenantID, &rec.Job, &rec.StartedAt,
				&rec.FinishedAt, &rec.OK, &raw, &rec.Error); err != nil {
				appx.Err(w, http.StatusInternalServerError, "RUNS_SCAN_FAILED", err)
				return
			}
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &rec.Summary)
			}
			out = append(out, rec)
		}
		appx.JSON(w, http.StatusOK, map[string]any{"runs": out, "source": "postgres"})
		return
	}
	r.mu.Lock()
	out := make([]RunRecord, len(r.recent))
	for i, rec := range r.recent { // newest first
		out[len(r.recent)-1-i] = rec
	}
	r.mu.Unlock()
	appx.JSON(w, http.StatusOK, map[string]any{"runs": out, "source": "memory"})
}
