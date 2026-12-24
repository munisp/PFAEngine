package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/robfig/cron"
)

// TestDefaultCronSpecsParse asserts every registered default schedule is a
// valid cron spec after normalisation, AND that 5-field standard specs fire
// at the documented wall-clock time (robfig/cron v1.2.0's parser is
// seconds-first, so normalization is load-bearing).
func TestDefaultCronSpecsParse(t *testing.T) {
	for _, j := range httpJobs {
		if _, err := cron.Parse(normalizeSpec(j.spec)); err != nil {
			t.Errorf("job %s default spec %q: %v", j.name, j.spec, err)
		}
	}
	if _, err := cron.Parse(normalizeSpec("*/30 * * * *")); err != nil {
		t.Errorf("analytics default spec: %v", err)
	}
	if _, err := cron.Parse(normalizeSpec("not a spec")); err == nil {
		t.Error("invalid spec must be rejected")
	}
}

// TestNormalizeSpecSemantics pins the fire times: a 5-field spec must
// behave like standard crontab (minute-precision), not v1.2.0's
// seconds-first interpretation.
func TestNormalizeSpecSemantics(t *testing.T) {
	cases := []struct {
		spec string
		next time.Time // after from
	}{
		{"7 3 * * *", time.Date(2026, 1, 1, 3, 7, 0, 0, time.UTC)},     // daily 03:07
		{"17 4 1 * *", time.Date(2026, 1, 1, 4, 17, 0, 0, time.UTC)},   // monthly 1st 04:17
		{"*/30 * * * *", time.Date(2026, 1, 1, 0, 30, 0, 0, time.UTC)}, // every 30m
		{"11 */6 * * *", time.Date(2026, 1, 1, 0, 11, 0, 0, time.UTC)}, // every 6h
		{"0 7 3 * * *", time.Date(2026, 1, 1, 3, 7, 0, 0, time.UTC)},   // 6-field passes through
	}
	from := time.Date(2026, 1, 1, 0, 0, 1, 0, time.UTC)
	for _, tc := range cases {
		sched, err := cron.Parse(normalizeSpec(tc.spec))
		if err != nil {
			t.Fatalf("%s: %v", tc.spec, err)
		}
		if got := sched.Next(from); !got.Equal(tc.next) {
			t.Errorf("spec %q: next = %v, want %v", tc.spec, got, tc.next)
		}
	}
	// Without normalization a 5-field spec misfires (regression guard).
	raw, err := cron.Parse("7 3 * * *")
	if err != nil {
		t.Fatal(err)
	}
	if got := raw.Next(from); got.Equal(time.Date(2026, 1, 2, 3, 7, 0, 0, time.UTC)) {
		t.Error("raw 5-field parse unexpectedly matches standard cron — re-check v1.2.0 parser semantics")
	}
}

// TestHTTPJobCaller verifies the scheduler calls the member-svc job route
// with the staff bearer token + tenant header and decodes the envelope.
func TestHTTPJobCaller(t *testing.T) {
	var gotAuth, gotTenant, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotTenant = r.Header.Get("X-Tenant-ID")
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job":        "audit-verify",
			"started_at": time.Now().UTC(),
			"summary":    map[string]any{"ok": true, "entries": 3},
		})
	}))
	defer srv.Close()

	r := &Runner{
		baseURL: srv.URL, token: "staff-token", tenant: "t9",
		client: srv.Client(), running: map[string]bool{},
	}
	r.runHTTPJob("audit-verify", "/api/v1/jobs/audit-verify")

	if gotPath != "/api/v1/jobs/audit-verify" {
		t.Fatalf("path = %q", gotPath)
	}
	if gotAuth != "Bearer staff-token" {
		t.Fatalf("auth = %q", gotAuth)
	}
	if gotTenant != "t9" {
		t.Fatalf("tenant = %q", gotTenant)
	}
	if len(r.recent) != 1 || !r.recent[0].OK || r.recent[0].Error != "" {
		t.Fatalf("run record = %+v", r.recent)
	}
	if r.recent[0].Summary["ok"] != true {
		t.Fatalf("summary = %+v", r.recent[0].Summary)
	}
}

// TestHTTPJobFailureIsRecorded ensures a failing member-svc call is never
// silently skipped: the run record carries ok=false and the error.
func TestHTTPJobFailureIsRecorded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"boom","code":"PENALTY_POST_FAILED"}`, http.StatusInternalServerError)
	}))
	defer srv.Close()
	r := &Runner{
		baseURL: srv.URL, token: "t", tenant: "t1",
		client: srv.Client(), running: map[string]bool{},
	}
	r.runHTTPJob("penalties-accrue", "/api/v1/jobs/penalties-accrue")
	if len(r.recent) != 1 || r.recent[0].OK || r.recent[0].Error == "" {
		t.Fatalf("failed run must be recorded loudly: %+v", r.recent)
	}
}

// TestSingleRunGuard covers the in-process guard: concurrent ticks of the
// same job skip; different jobs run independently.
func TestSingleRunGuard(t *testing.T) {
	r := &Runner{running: map[string]bool{}}
	ok, err := r.acquire("audit-verify")
	if err != nil || !ok {
		t.Fatalf("first acquire: ok=%v err=%v", ok, err)
	}
	ok, err = r.acquire("audit-verify")
	if err != nil || ok {
		t.Fatalf("second acquire must skip: ok=%v err=%v", ok, err)
	}
	ok, _ = r.acquire("penalties-accrue")
	if !ok {
		t.Fatal("different job must not be blocked")
	}
	r.release("penalties-accrue")
	r.release("audit-verify")
	ok, err = r.acquire("audit-verify")
	if err != nil || !ok {
		t.Fatalf("acquire after release: ok=%v err=%v", ok, err)
	}
	r.release("audit-verify")
}

// TestJobRunPersistence exercises the durable job_run ledger end-to-end
// against the live Postgres (skipped when TEST_DATABASE_URL is unset).
func TestJobRunPersistence(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL unset")
	}
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	migration, err := os.ReadFile("../../db/migrations/0014_scheduler.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(migration)); err != nil {
		t.Fatalf("apply 0014_scheduler.sql: %v", err)
	}
	if _, err := db.Exec(`DELETE FROM job_run WHERE job LIKE 'test-%'`); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"job": "test-job", "started_at": time.Now().UTC(),
			"summary": map[string]any{"generated": 2},
		})
	}))
	defer srv.Close()
	r := &Runner{
		baseURL: srv.URL, token: "t", tenant: "t1",
		client: srv.Client(), running: map[string]bool{}, db: db,
	}
	r.runHTTPJob("test-job", "/api/v1/jobs/test")

	var ok bool
	var summary []byte
	var finished *time.Time
	if err := db.QueryRow(
		`SELECT ok, summary, finished_at FROM job_run WHERE job = 'test-job' ORDER BY id DESC LIMIT 1`,
	).Scan(&ok, &summary, &finished); err != nil {
		t.Fatalf("job_run row missing: %v", err)
	}
	if !ok || finished == nil {
		t.Fatalf("row ok=%v finished=%v", ok, finished)
	}
	var parsed map[string]any
	if err := json.Unmarshal(summary, &parsed); err != nil || parsed["generated"] != float64(2) {
		t.Fatalf("summary = %s (%v)", summary, err)
	}

	// DB-level guard: an unfinished row blocks the next run — the atomic
	// startRun insert must refuse (ok=false, no row) instead of inserting.
	if _, err := db.Exec(
		`INSERT INTO job_run (tenant_id, job, started_at) VALUES ('t1', 'test-guard', now())`); err != nil {
		t.Fatal(err)
	}
	r2 := &Runner{running: map[string]bool{}, db: db, tenant: "t1", instance: "test-replica"}
	id, got, err := r2.startRun("test-guard", time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if got || id != 0 {
		t.Fatal("unfinished job_run row must block the atomic guard")
	}
	// After the unfinished row is cleared the guard opens again.
	if _, err := db.Exec(`DELETE FROM job_run WHERE job = 'test-guard'`); err != nil {
		t.Fatal(err)
	}
	id, got, err = r2.startRun("test-guard", time.Now().UTC())
	if err != nil || !got || id == 0 {
		t.Fatalf("guard must open once no unfinished run exists: id=%d ok=%v err=%v", id, got, err)
	}
	// Instance attribution lands in the summary jsonb (no schema change).
	var raw []byte
	if err := db.QueryRow(`SELECT summary FROM job_run WHERE id = $1`, id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	if meta["scheduler_instance"] != "test-replica" {
		t.Fatalf("summary must carry scheduler_instance: %s", raw)
	}
	if _, err := db.Exec(`DELETE FROM job_run WHERE job = 'test-guard'`); err != nil {
		t.Fatal(err)
	}
}

// TestAnalyticsCmdJob runs a trivial shell command through the same
// guard/ledger path as the HTTP jobs.
func TestAnalyticsCmdJob(t *testing.T) {
	r := &Runner{running: map[string]bool{}, tenant: "t1"}
	r.runCmdJob(analyticsJobName, "echo hello", time.Minute)
	if len(r.recent) != 1 || !r.recent[0].OK {
		t.Fatalf("cmd run = %+v", r.recent)
	}
	r.runCmdJob(analyticsJobName, "exit 3", time.Minute)
	if len(r.recent) != 2 || r.recent[1].OK || r.recent[1].Error == "" {
		t.Fatalf("failing cmd must be recorded: %+v", r.recent[1])
	}
}
