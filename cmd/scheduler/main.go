// scheduler: Wave-3 cron runner that drives the member-svc operational
// jobs the audit found were never scheduled:
//
//	retiree liveness campaign (FR-108: 12mo + 3mo grace -> SUSPENDED)
//	retiree pension payroll run (FR-403, suspended retirees gated out)
//	batch statement generation (FR-501 artifacts)
//	WORM audit-chain verification (SC-02; breaks open a compliance case)
//	PRA s.11 penalty accrual (BR-12, idempotent monthly increments)
//	analytics gold-model refresh (external shell command)
//
// Each tick calls the staff-gated job route on member-svc over HTTP. Every
// execution writes a job_run row (db/migrations/0014_scheduler.sql) with
// started/finished/ok/summary/error — no job ever fails silently.
//
// Configuration (env):
//
//	MEMBER_SVC_URL          member-svc base URL (default http://member-svc:8096)
//	SCHEDULER_TOKEN         staff-role bearer token minted by the identity
//	                        service (authn.RoleOps/RoleCompliance...). The
//	                        job routes are gated on verified staff claims.
//	                        DEV NOTE: when member-svc runs with
//	                        AUTH_DEV_MODE=true the token may be left empty;
//	                        the scheduler then sends the legacy
//	                        X-Actor/X-Actor-Role identity headers the dev
//	                        bridge reifies into staff claims. Never do this
//	                        in production.
//	SCHED_TENANT_ID         tenant the jobs run for (default "default")
//	DATABASE_URL            Postgres DSN for job_run persistence; when
//	                        unset, runs are kept in an in-memory ring only
//	                        (dev/test) and the single-run guard is
//	                        in-process only.
//	PORT                    HTTP listen port (default 8098)
//
// Per-job cron specs (standard 5-field cron, local time):
//
//	SCHED_RETIREE_CAMPAIGN  default "7 3 * * *"     (daily 03:07)
//	SCHED_RETIREE_PAYROLL   default "17 4 1 * *"    (monthly 1st 04:17)
//	SCHED_STATEMENTS        default "23 5 2 * *"    (monthly 2nd 05:23)
//	SCHED_AUDIT_VERIFY      default "11 */6 * * *"  (every 6h)
//	SCHED_PENALTIES         default "29 6 3 * *"    (monthly 3rd 06:29)
//	SCHED_ANALYTICS_REFRESH default "*/30 * * * *"  (every 30m)
//	ANALYTICS_REFRESH_CMD   optional shell command executed on the
//	                        analytics schedule (the refresh is the Python
//	                        analytics job, not an HTTP endpoint); when
//	                        unset the schedule is not registered.
package main

import (
	"database/sql"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	_ "github.com/lib/pq"
	"github.com/robfig/cron"

	"github.com/munisp/pfaengine/internal/appx"
)

// httpJob couples a cron schedule with a member-svc job route.
type httpJob struct {
	name string // job name (job_run.job, log lines)
	env  string // env var carrying the cron spec
	spec string // default cron spec
	path string // member-svc route (relative)
}

var httpJobs = []httpJob{
	{name: "retiree-campaign", env: "SCHED_RETIREE_CAMPAIGN", spec: "7 3 * * *", path: "/api/v1/jobs/retiree-campaign"},
	{name: "retiree-payroll-run", env: "SCHED_RETIREE_PAYROLL", spec: "17 4 1 * *", path: "/api/v1/jobs/retiree-payroll-run"},
	{name: "statements-generate", env: "SCHED_STATEMENTS", spec: "23 5 2 * *", path: "/api/v1/jobs/statements-generate"},
	{name: "audit-verify", env: "SCHED_AUDIT_VERIFY", spec: "11 */6 * * *", path: "/api/v1/jobs/audit-verify"},
	{name: "penalties-accrue", env: "SCHED_PENALTIES", spec: "29 6 3 * *", path: "/api/v1/jobs/penalties-accrue"},
}

// analyticsJobName is the job_run name for the analytics shell refresh.
const analyticsJobName = "analytics-refresh"

// normalizeSpec adapts standard 5-field cron specs to robfig/cron v1.2.0's
// seconds-first parser: that parser treats the first field as SECONDS, so a
// raw 5-field spec like "7 3 * * *" would otherwise fire hourly at mm=03
// ss=07 instead of daily at 03:07. Five fields get an explicit leading
// "0" seconds field; six-field specs and descriptors pass through.
func normalizeSpec(spec string) string {
	fields := strings.Fields(spec)
	if len(fields) == 5 {
		return "0 " + spec
	}
	return spec
}

func main() {
	r := &Runner{
		baseURL:      appx.Env("MEMBER_SVC_URL", "http://member-svc:8096"),
		token:        os.Getenv("SCHEDULER_TOKEN"),
		tenant:       appx.Env("SCHED_TENANT_ID", "default"),
		client:       &http.Client{Timeout: 5 * time.Minute},
		running:      map[string]bool{},
		analyticsCmd: os.Getenv("ANALYTICS_REFRESH_CMD"),
	}
	if r.token == "" {
		log.Printf("scheduler: WARNING SCHEDULER_TOKEN unset — falling back to dev identity headers (only valid against member-svc with AUTH_DEV_MODE=true)")
	}
	if dsn := os.Getenv("DATABASE_URL"); dsn != "" {
		db, err := sql.Open("postgres", dsn)
		if err != nil {
			log.Fatalf("scheduler: open DATABASE_URL: %v", err)
		}
		defer db.Close()
		db.SetMaxOpenConns(4)
		if err := db.Ping(); err != nil {
			log.Fatalf("scheduler: DATABASE_URL set but ping failed (run migrate first): %v", err)
		}
		r.db = db
		log.Printf("scheduler: job_run ledger persists to Postgres")
	} else {
		log.Printf("scheduler: DATABASE_URL unset — job_run ledger is in-memory only (dev/test)")
	}

	c := cron.New()
	for _, j := range httpJobs {
		spec := appx.Env(j.env, j.spec)
		job := j
		if err := c.AddFunc(normalizeSpec(spec), func() { r.runHTTPJob(job.name, job.path) }); err != nil {
			log.Fatalf("scheduler: invalid cron spec for %s (%s=%q): %v", job.name, job.env, spec, err)
		}
		log.Printf("scheduler: registered %-20s %q -> POST %s%s", job.name, spec, r.baseURL, job.path)
	}
	if r.analyticsCmd != "" {
		spec := appx.Env("SCHED_ANALYTICS_REFRESH", "*/30 * * * *")
		if err := c.AddFunc(normalizeSpec(spec), r.runAnalyticsRefresh); err != nil {
			log.Fatalf("scheduler: invalid cron spec for %s (SCHED_ANALYTICS_REFRESH=%q): %v", analyticsJobName, spec, err)
		}
		log.Printf("scheduler: registered %-20s %q -> exec %q", analyticsJobName, spec, r.analyticsCmd)
	}
	c.Start()
	defer c.Stop()

	mux := http.NewServeMux()
	appx.Health(mux, "scheduler")
	mux.HandleFunc("GET /v1/jobs/runs", r.recentRuns)
	appx.Serve("scheduler", appx.Env("PORT", "8098"), mux)
}
