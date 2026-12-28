// scheduler: Wave-3 cron runner that drives the member-svc operational
// jobs the audit found were never scheduled:
//
//	retiree liveness campaign (FR-108: 12mo + 3mo grace -> SUSPENDED)
//	retiree pension payroll run (FR-403, suspended retirees gated out)
//	batch statement generation (FR-501 artifacts)
//	WORM audit-chain verification (SC-02; breaks open a compliance case)
//	PRA s.11 penalty accrual (BR-12, idempotent monthly increments)
//	PenCom FCY USD reports (Sep-2025 guidelines: daily + monthly rendition)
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
//	DATABASE_URL            Postgres DSN for job_run persistence AND
//	                        multi-replica leader election; when unset,
//	                        runs are kept in an in-memory ring only
//	                        (dev/test) and the scheduler runs in
//	                        single-instance mode.
//	SCHEDULER_LOCK_NAME     advisory-lock name for leader election
//	                        (default "pfaengine-scheduler"); replicas of
//	                        one deployment must share the name, separate
//	                        deployments must not.
//	INSTANCE_ID             scheduler replica identity recorded in
//	                        job_run summaries (default: HOSTNAME).
//	PORT                    HTTP listen port (default 8098)
//
// Per-job cron specs (standard 5-field cron, local time):
//
//	SCHED_RETIREE_CAMPAIGN  default "7 3 * * *"     (daily 03:07)
//	SCHED_RETIREE_PAYROLL   default "17 4 1 * *"    (monthly 1st 04:17)
//	SCHED_STATEMENTS        default "23 5 2 * *"    (monthly 2nd 05:23)
//	SCHED_AUDIT_VERIFY      default "11 */6 * * *"  (every 6h)
//	SCHED_PENALTIES         default "29 6 3 * *"    (monthly 3rd 06:29)
//	SCHED_FCY_USD_REPORT    default "37 1 * * *"    (daily 01:37 PenCom USD report)
//	SCHED_FCY_USD_REPORT_MONTHLY default "47 2 1 * *" (monthly 1st 02:47)
//	SCHED_SECLEND_MTM       default "41 2 * * *"     (daily 02:41 seclend MTM)
//	SCHED_PPP_CPS_CONVERSION default "43 3 * * *"    (daily 03:43 PPP→CPS)
//	SCHED_CSSA_BREACHES     default "17 4 * * *"     (daily 04:17 CSSA review breaches)
//	SCHED_GROUP_LIFE_SWEEP  default "29 5 * * *"     (daily 05:29 PRA s.4(5) group-life expiry sweep)
//	SCHED_DP_AUDIT_RETURN   default "3 7 1 3 *"      (annual Mar 1 07:03 NDPA audit-return + VAPT reminder)
//	SCHED_AUTOPAY_RUN       default "11 6 * * *"     (daily 06:11 standing micro-debit run, Wave 13 Track D)
//	SCHED_PPP_ACTIVATION    default "41 6 * * 1"     (Mondays 06:41 unfunded-PPP activation sweep, Wave 13 Track D)
//	SCHED_AUTOPAY_CALENDAR  default "53 6 * * *"     (daily 06:53 programmed-withdrawal payout calendar, Wave 13 Track F)
//	SCHED_ESIGN_EXPIRE      default "17 7 * * *"     (daily 07:17 e-sign OTP-session expiry sweep, Wave 14 Track B)
//	SCHED_ISPO_DEDUCTIONS   default "31 7 * * *"     (daily 07:31 ISPO deduction generation, Wave 15 Track C)
//	SCHED_TB_PARITY         default "13 8 * * *"     (daily 08:13 TigerBeetle/Postgres ledger replay parity, Wave 16 Track C)
//	SCHED_VERIFICATION_DOC_EXPIRY default "53 1 * * *" (daily 01:53 document-expiry re-verification sweep, Wave 30 Track B)
//	SCHED_KYB_RESCREEN      default "47 5 * * *"     (daily 05:47 KYB director/UBO AML re-screen, Wave 30 Track B)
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
	// Wave 8: PenCom FCY Guidelines (Sep 2025) — daily + monthly USD reports.
	{name: "fcy-usd-report", env: "SCHED_FCY_USD_REPORT", spec: "37 1 * * *", path: "/api/v1/jobs/fcy-usd-report"},
	{name: "fcy-usd-report-monthly", env: "SCHED_FCY_USD_REPORT_MONTHLY", spec: "47 2 1 * *", path: "/api/v1/jobs/fcy-usd-report?kind=monthly"},
	// Wave 9: seclend daily MTM confirmation (Sep-2025 circular) and PPP
	// auto-conversion to the CPS after 1 month of formal remittances.
	{name: "seclend-mtm", env: "SCHED_SECLEND_MTM", spec: "41 2 * * *", path: "/api/v1/jobs/seclend-mtm"},
	{name: "ppp-cps-conversion", env: "SCHED_PPP_CPS_CONVERSION", spec: "43 3 * * *", path: "/api/v1/jobs/ppp-cps-conversion"},
	// Wave 10 (Track B): daily CSSA annual-review breach alarm (Sep-2025
	// shared-services circular) — 04:17 sits clear of the other dailies.
	{name: "cssa-breaches", env: "SCHED_CSSA_BREACHES", spec: "17 4 * * *", path: "/api/v1/jobs/cssa-breaches"},
	// Wave 12 (Track B): daily PRA s.4(5) group-life expiry sweep — 05:29
	// sits clear of the other dailies (01:37/02:41/02:47/03:43/04:17).
	{name: "group-life-sweep", env: "SCHED_GROUP_LIFE_SWEEP", spec: "29 5 * * *", path: "/api/v1/jobs/group-life-sweep"},
	// --- Wave 13 Track C: NDPA + VAPT ---
	// Annual NDPA 2023 + GAID 2025 compliance audit-return reminder (due
	// 31 March — Mar 1 07:03 is 30 days out) plus the PenCom Revised ICT
	// Guidelines annual VAPT cadence check. 5-field spec; normalizeSpec
	// adds the seconds-first leading "0".
	{name: "dp-annual-reminder", env: "SCHED_DP_AUDIT_RETURN", spec: "3 7 1 3 *", path: "/api/v1/jobs/dp-annual-reminder"},
	// --- end Wave 13 Track C ---
	// --- Wave 13 Track D: autopay + activation ---
	// Daily standing micro-debit run (06:11 sits clear of the other
	// dailies 01:37/02:41/02:47/03:43/04:17/05:29) and the weekly
	// unfunded-PPP-account activation sweep (06:41 Mondays).
	{name: "autopay-run", env: "SCHED_AUTOPAY_RUN", spec: "11 6 * * *", path: "/api/v1/jobs/autopay-run"},
	{name: "ppp-activation-sweep", env: "SCHED_PPP_ACTIVATION", spec: "41 6 * * 1", path: "/api/v1/jobs/ppp-activation-sweep"},
	// --- end Wave 13 Track D: autopay + activation ---
	// --- Wave 13 Track F: annuity + autopay ---
	// Daily programmed-withdrawal autopay payout calendar (06:53 sits
	// clear of the other dailies 01:37/02:41/02:47/03:43/04:17/05:29/
	// 06:11/06:41). 5-field spec; normalizeSpec adds the seconds-first
	// leading "0".
	{name: "autopay-calendar-run", env: "SCHED_AUTOPAY_CALENDAR", spec: "53 6 * * *", path: "/api/v1/jobs/autopay-calendar-run"},
	// --- end Wave 13 Track F: annuity + autopay ---
	// --- Wave 14 Track B: e-sign expiry ---
	// Daily e-sign OTP-session expiry sweep (07:17 sits clear of the other
	// dailies 01:37/02:41/02:47/03:43/04:17/05:29/06:11/06:41/06:53 and
	// the Mar-1 07:03 annual). 5-field spec; normalizeSpec adds the
	// seconds-first leading "0".
	{name: "esign-expire", env: "SCHED_ESIGN_EXPIRE", spec: "17 7 * * *", path: "/api/v1/jobs/esign-expire"},
	// --- end Wave 14 Track B: e-sign expiry ---
	// --- Wave 15 Track C: ISPO ---
	// Daily ISPO (Irrevocable Standing Payment Order) deduction
	// generation for the current YYYY-MM period (07:31 sits clear of the
	// other dailies 01:37/02:41/02:47/03:43/04:17/05:29/06:11/06:41/
	// 06:53/07:17 and the Mar-1 07:03 annual). 5-field spec;
	// normalizeSpec adds the seconds-first leading "0".
	{name: "ispo-generate", env: "SCHED_ISPO_DEDUCTIONS", spec: "31 7 * * *", path: "/api/v1/jobs/ispo-generate"},
	// --- end Wave 15 Track C: ISPO ---
	// --- Wave 16 Track C: TigerBeetle replay parity ---
	// Daily TigerBeetle/Postgres ledger replay-parity check (AC-05
	// "ledger-replay-parity" as a continuous capability; divergences
	// escalate to a P1 case on the member-svc side). 08:13 sits clear of
	// the other dailies 01:37/02:41/02:47/03:43/04:17/05:29/06:11/06:41/
	// 06:53/07:17/07:31 and the Mar-1 07:03 annual. 5-field spec;
	// normalizeSpec adds the seconds-first leading "0".
	{name: "tb-parity", env: "SCHED_TB_PARITY", spec: "13 8 * * *", path: "/api/v1/jobs/tb-parity"},
	// --- end Wave 16 Track C: TigerBeetle replay parity ---
	// --- Wave 30 Track B: KYC/KYB trigger sweeps ---
	// Daily document-expiry sweep (re-verification triggers for lapsed
	// identity documents; 01:53 sits clear of the other dailies 01:37/
	// 02:41/03:07/03:43/04:17/05:29/06:11/06:41/06:53/07:17/07:31/08:13)
	// and the daily KYB re-screen sweep (AML re-screen of every
	// director+UBO; changed verdicts open cases + flag businesses). Both
	// are idempotent with durable watermarks (internal/kyctrig).
	{name: "verification-doc-expiry", env: "SCHED_VERIFICATION_DOC_EXPIRY", spec: "53 1 * * *", path: "/api/v1/jobs/verification-doc-expiry"},
	{name: "kyb-rescreen", env: "SCHED_KYB_RESCREEN", spec: "47 5 * * *", path: "/api/v1/jobs/kyb-rescreen"},
	// --- Wave 33: union micro-debits + diaspora schedules ---
	// Weekly union market-day micro-debit sweep, Mondays 07:47 (sits
	// clear of the other dailies 01:37/.../08:13; idempotent per
	// (union, member, week)). Diaspora recurring-schedule runner daily
	// 09:11 (idempotent per (schedule, due date)).
	{name: "coop-weekly-debits", env: "SCHED_COOP_WEEKLY_DEBITS", spec: "47 7 * * 1", path: "/api/v1/jobs/coop-weekly-debits"},
	{name: "diaspora-schedules-run", env: "SCHED_DIASPORA_RUN", spec: "11 9 * * *", path: "/api/v1/diaspora/schedules/run"},
	// --- end Wave 33 ---
	// --- end Wave 30 Track B ---
}

// analyticsJobName is the job_run name for the analytics shell refresh.
const analyticsJobName = "analytics-refresh"

// instanceID derives this replica's identity (INSTANCE_ID, else HOSTNAME)
// for job_run summary attribution.
func instanceID() string {
	if v := os.Getenv("INSTANCE_ID"); v != "" {
		return v
	}
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "scheduler-unknown"
}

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
		instance:     instanceID(),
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
		// Multi-replica failover: only the advisory-lock holder fires
		// jobs; standbys poll until the holder's session dies.
		lockName := appx.Env("SCHEDULER_LOCK_NAME", "pfaengine-scheduler")
		r.leader = NewElector(db, lockName)
		go r.leader.Run()
		defer r.leader.Stop()
		log.Printf("scheduler: leader election on advisory lock %q (instance %s)", lockName, r.instance)
	} else {
		log.Printf("scheduler: DATABASE_URL unset — single-instance mode, job_run ledger is in-memory only (dev/test)")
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
