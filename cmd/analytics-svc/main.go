// analytics-svc: read-only JSON API over the Postgres `analytics` schema
// (gold lakehouse models exported by analytics/run.py). This service never
// computes business metrics itself and NEVER fabricates data: when
// DATABASE_URL is unset, Postgres is unreachable, or the analytics schema
// has not been populated yet, every endpoint returns
// 503 ANALYTICS_NOT_READY (fail-closed).
//
// Query layer is an interface (Querier) so handlers are unit-testable
// with an in-memory fake — no live database required in tests.
//
// Endpoints (all read-only GET; all accept an optional ?tenant=<id>
// filter — gap #7, default is the platform-wide aggregation):
//
//	/v1/analytics/overview              member counts, AUM, contribution
//	                                    velocity, case SLA %, KYC funnel
//	/v1/analytics/timeseries?metric=..&from=YYYY-MM-DD&to=YYYY-MM-DD
//	/v1/analytics/employers/health
//	/v1/analytics/funds/aum
//	/v1/analytics/cdc-status            CDC consumer lag/freshness
//	                                    (reads CDC_WATERMARK_PATH file)
//
// Money is integer kobo end-to-end (DA-03); presentation layers format
// naira. Percentages are integer basis points (10000 = 100%).
package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"encoding/json"

	_ "github.com/lib/pq"

	"github.com/munisp/pfaengine/internal/appx"
)

// errNotReady marks "analytics schema not populated / unreachable".
var errNotReady = errors.New("analytics schema not ready (run analytics/run.py)")

// ---- Response types ----

type FunnelStage struct {
	Stage    string `json:"stage"`
	Sessions int64  `json:"sessions"`
}

type Overview struct {
	TotalMembers         int64         `json:"total_members"`
	TotalActiveMembers   int64         `json:"total_active_members"`
	MembersAsOf          string        `json:"members_as_of"`
	AumKobo              int64         `json:"aum_kobo"`
	AumAsOf              string        `json:"aum_as_of"`
	LastMonth            string        `json:"last_contribution_month"`
	LastMonthGrossKobo   int64         `json:"last_month_gross_kobo"`
	PrevMonthGrossKobo   int64         `json:"prev_month_gross_kobo"`
	CaseSLAComplianceBps int64         `json:"case_sla_compliance_bps"`
	CaseSLAMonth         string        `json:"case_sla_month"`
	KycFunnel            []FunnelStage `json:"kyc_funnel"`
}

type TSPoint struct {
	Label  string `json:"label"`            // date or month (YYYY-MM-DD / YYYY-MM-01)
	Value  int64  `json:"value"`            // primary metric
	Value2 int64  `json:"value2,omitempty"` // secondary (e.g. cumulative, volume)
}

type Timeseries struct {
	Metric string    `json:"metric"`
	Points []TSPoint `json:"points"`
}

type EmployerHealth struct {
	TenantID             string  `json:"tenant_id"`
	EmployerID           string  `json:"employer_id"`
	EmployerName         string  `json:"employer_name"`
	ComplianceState      string  `json:"compliance_state"`
	SchedulesTotal       int64   `json:"schedules_total"`
	SchedulesPosted      int64   `json:"schedules_posted"`
	MonthsRemitted       int64   `json:"months_remitted"`
	TotalRemittedKobo    int64   `json:"total_remitted_kobo"`
	LastContributionDate *string `json:"last_contribution_date,omitempty"`
	RemittanceHealth     string  `json:"remittance_health"` // HEALTHY | WATCH | DEFAULTING
}

type FundAUM struct {
	TenantID  string `json:"tenant_id"`
	FundID    string `json:"fund_id"`
	FundName  string `json:"fund_name"`
	AsOf      string `json:"as_of"`
	PriceKobo int64  `json:"price_kobo"`
	UnitsRaw  int64  `json:"units_raw"`
	AumKobo   int64  `json:"aum_kobo"`
}

// ---- Query layer (interface for testability) ----

// Tenant scoping (docs/ANALYTICS.md gap #7): gold rows are per-tenant.
// Every query takes a tenant argument: "" means the platform-ops view
// (an explicit cross-tenant AGGREGATION over the per-tenant rows — one
// grain, no stored '*' rows); a tenant id scopes the query with
// WHERE tenant_id = $n, so an unknown tenant simply yields an empty
// result and rows can never leak across tenants.
type Querier interface {
	Overview(ctx context.Context, tenant string) (*Overview, error)
	Timeseries(ctx context.Context, metric string, from, to *time.Time, tenant string) (*Timeseries, error)
	EmployerHealth(ctx context.Context, tenant string) ([]EmployerHealth, error)
	FundAUM(ctx context.Context, tenant string) ([]FundAUM, error)
}

// tenantPattern is the fail-closed shape check for the ?tenant= filter:
// it must match the platform's tenant-id conventions and can never
// become SQL (the value is always a bind parameter anyway; the pattern
// is defence in depth and rejects garbage early).
var tenantPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

var errBadTenant = errors.New("invalid tenant (want 1-64 chars of [A-Za-z0-9_.-], starting alphanumeric)")

// tenantFilter returns nil for a valid (or empty) tenant, errBadTenant
// otherwise.
func tenantFilter(tenant string) (any, error) {
	if tenant == "" {
		return nil, nil
	}
	if !tenantPattern.MatchString(tenant) {
		return nil, errBadTenant
	}
	return tenant, nil
}

// ---- Postgres implementation ----

type pgQuerier struct{ db *sql.DB }

func newPGQuerier(ctx context.Context, dsn string) (*pgQuerier, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(5 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return &pgQuerier{db: db}, nil
}

// classify maps schema-missing errors (42P01 undefined_table,
// 3F000 invalid_schema_name) onto errNotReady; everything else passes through.
func classify(err error) error {
	if err == nil {
		return nil
	}
	var pqErr interface{ SQLState() string }
	if errors.As(err, &pqErr) {
		switch pqErr.SQLState() {
		case "42P01", "3F000", "42S02":
			return errNotReady
		}
	}
	return err
}

func (q *pgQuerier) Overview(ctx context.Context, tenant string) (*Overview, error) {
	o := &Overview{KycFunnel: []FunnelStage{}}
	// Latest member totals: per-tenant latest rows summed (the platform
	// view is an explicit aggregation; a tenant filter reduces it to one
	// tenant's latest row).
	err := q.db.QueryRowContext(ctx,
		`SELECT COALESCE(sum(total_members), 0)::bigint,
		        COALESCE(sum(total_active_members), 0)::bigint,
		        COALESCE(max(dt)::text, '')
		   FROM (
		        SELECT DISTINCT ON (tenant_id)
		               tenant_id, dt, total_members, total_active_members
		          FROM analytics.gold_member_growth_daily
		         WHERE ($1::text IS NULL OR tenant_id = $1::text)
		         ORDER BY tenant_id, dt DESC
		   ) latest`, tenantOr(tenant)).
		Scan(&o.TotalMembers, &o.TotalActiveMembers, &o.MembersAsOf)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, classify(err)
	}
	// Latest AUM (sum across funds on the most recent NAV date).
	err = q.db.QueryRowContext(ctx,
		`SELECT dt::text, sum(aum_kobo)::bigint FROM analytics.gold_fund_aum_daily
		  WHERE ($1::text IS NULL OR tenant_id = $1::text)
		  GROUP BY dt ORDER BY dt DESC LIMIT 1`, tenantOr(tenant)).Scan(&o.AumAsOf, &o.AumKobo)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, classify(err)
	}
	// Contribution velocity: latest two months of gross remittances.
	rows, err := q.db.QueryContext(ctx,
		`SELECT month::text, sum(gross_kobo)::bigint
		   FROM analytics.gold_contribution_monthly_by_employer
		  WHERE ($1::text IS NULL OR tenant_id = $1::text)
		  GROUP BY month ORDER BY month DESC LIMIT 2`, tenantOr(tenant))
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	for i := 0; rows.Next(); i++ {
		var month string
		var gross int64
		if err := rows.Scan(&month, &gross); err != nil {
			return nil, err
		}
		if i == 0 {
			o.LastMonth, o.LastMonthGrossKobo = month, gross
		} else {
			o.PrevMonthGrossKobo = gross
		}
	}
	if err := rows.Err(); err != nil {
		return nil, classify(err)
	}
	// Latest-month case SLA compliance (weighted across types/queues).
	err = q.db.QueryRowContext(ctx,
		`SELECT month::text,
		        round(10000.0 * (1.0 - sum(breached_cases)::numeric
		                         / nullif(sum(total_cases), 0)))::bigint
		   FROM analytics.gold_case_sla_compliance
		  WHERE month = (SELECT max(month) FROM analytics.gold_case_sla_compliance
		                 WHERE ($1::text IS NULL OR tenant_id = $1::text))
		    AND ($1::text IS NULL OR tenant_id = $1::text)
		  GROUP BY month`, tenantOr(tenant)).Scan(&o.CaseSLAMonth, &o.CaseSLAComplianceBps)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, classify(err)
	}
	// KYC funnel stages.
	frows, err := q.db.QueryContext(ctx,
		`SELECT stage, sum(sessions)::bigint
		   FROM analytics.gold_kyc_funnel
		  WHERE ($1::text IS NULL OR tenant_id = $1::text)
		  GROUP BY stage ORDER BY min(stage_order)`, tenantOr(tenant))
	if err != nil {
		return nil, classify(err)
	}
	defer frows.Close()
	for frows.Next() {
		var s FunnelStage
		if err := frows.Scan(&s.Stage, &s.Sessions); err != nil {
			return nil, err
		}
		o.KycFunnel = append(o.KycFunnel, s)
	}
	return o, classify(frows.Err())
}

// tenantOr maps the handler-facing "" (platform view) onto the nil bind
// parameter the ($n::text IS NULL OR tenant_id = $n) filter expects.
func tenantOr(tenant string) any {
	if tenant == "" {
		return nil
	}
	return tenant
}

// metrics whitelist — metric name -> gold query returning
// (label, value, value2). Prevents arbitrary SQL / table injection.
// $1/$2 are the from/to dates; $3 is the tenant filter (NULL = platform
// view, an explicit cross-tenant aggregation — gold rows are per-tenant
// and there are deliberately no '*' rows to double-count).
var metricQueries = map[string]string{
	// member_growth: the platform cumulative is derived by summing the
	// per-tenant daily increments and re-cumulating (a tenant with no
	// opening on a day still holds its book — summing stored per-tenant
	// totals by day would undercount). With a tenant filter this reduces
	// to that tenant's own series.
	"member_growth": `SELECT dt::text, new_members, cumulative FROM (
		SELECT dt, sum(new_members)::bigint AS new_members,
		       sum(sum(new_members)) OVER (ORDER BY dt)::bigint AS cumulative
		  FROM analytics.gold_member_growth_daily
		 WHERE ($3::text IS NULL OR tenant_id = $3::text)
		 GROUP BY dt
	) s
	WHERE ($1::date IS NULL OR dt >= $1::date) AND ($2::date IS NULL OR dt <= $2::date)
	ORDER BY dt`,
	"fund_aum": `SELECT dt::text, sum(aum_kobo)::bigint, count(DISTINCT fund_id)::bigint
		FROM analytics.gold_fund_aum_daily
		WHERE ($1::date IS NULL OR dt >= $1::date) AND ($2::date IS NULL OR dt <= $2::date)
		  AND ($3::text IS NULL OR tenant_id = $3::text)
		GROUP BY dt ORDER BY dt`,
	"contribution_monthly": `SELECT month::text, sum(gross_kobo)::bigint, sum(contributions)::bigint
		FROM analytics.gold_contribution_monthly_by_employer
		WHERE ($1::date IS NULL OR month >= $1::date) AND ($2::date IS NULL OR month <= $2::date)
		  AND ($3::text IS NULL OR tenant_id = $3::text)
		GROUP BY month ORDER BY month`,
	"case_sla": `SELECT month::text,
		round(10000.0 * (1.0 - sum(breached_cases)::numeric / nullif(sum(total_cases), 0)))::bigint,
		sum(total_cases)::bigint
		FROM analytics.gold_case_sla_compliance
		WHERE ($1::date IS NULL OR month >= $1::date) AND ($2::date IS NULL OR month <= $2::date)
		  AND ($3::text IS NULL OR tenant_id = $3::text)
		GROUP BY month ORDER BY month`,
}

var errUnknownMetric = errors.New("unknown metric (want one of: member_growth, fund_aum, contribution_monthly, case_sla)")

func (q *pgQuerier) Timeseries(ctx context.Context, metric string, from, to *time.Time, tenant string) (*Timeseries, error) {
	sqlText, ok := metricQueries[metric]
	if !ok {
		return nil, errUnknownMetric
	}
	var fromArg, toArg any
	if from != nil {
		fromArg = from.Format("2006-01-02")
	}
	if to != nil {
		toArg = to.Format("2006-01-02")
	}
	rows, err := q.db.QueryContext(ctx, sqlText, fromArg, toArg, tenantOr(tenant))
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	out := &Timeseries{Metric: metric, Points: []TSPoint{}}
	for rows.Next() {
		var p TSPoint
		if err := rows.Scan(&p.Label, &p.Value, &p.Value2); err != nil {
			return nil, err
		}
		out.Points = append(out.Points, p)
	}
	return out, classify(rows.Err())
}

func (q *pgQuerier) EmployerHealth(ctx context.Context, tenant string) ([]EmployerHealth, error) {
	rows, err := q.db.QueryContext(ctx,
		`SELECT tenant_id, employer_id, employer_name, compliance_state, schedules_total,
		        schedules_posted, months_remitted, total_remitted_kobo,
		        last_contribution_date::text, remittance_health
		   FROM analytics.gold_employer_remittance_health
		  WHERE ($1::text IS NULL OR tenant_id = $1::text)
		  ORDER BY total_remitted_kobo DESC LIMIT 500`, tenantOr(tenant))
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	out := []EmployerHealth{}
	for rows.Next() {
		var e EmployerHealth
		if err := rows.Scan(&e.TenantID, &e.EmployerID, &e.EmployerName, &e.ComplianceState,
			&e.SchedulesTotal, &e.SchedulesPosted, &e.MonthsRemitted,
			&e.TotalRemittedKobo, &e.LastContributionDate, &e.RemittanceHealth); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, classify(rows.Err())
}

func (q *pgQuerier) FundAUM(ctx context.Context, tenant string) ([]FundAUM, error) {
	rows, err := q.db.QueryContext(ctx,
		`SELECT DISTINCT ON (tenant_id, fund_id)
		        tenant_id, fund_id, fund_name, dt::text, price_kobo, units_raw, aum_kobo
		   FROM analytics.gold_fund_aum_daily
		  WHERE ($1::text IS NULL OR tenant_id = $1::text)
		  ORDER BY tenant_id, fund_id, dt DESC`, tenantOr(tenant))
	if err != nil {
		return nil, classify(err)
	}
	defer rows.Close()
	out := []FundAUM{}
	for rows.Next() {
		var f FundAUM
		if err := rows.Scan(&f.TenantID, &f.FundID, &f.FundName, &f.AsOf, &f.PriceKobo, &f.UnitsRaw, &f.AumKobo); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, classify(rows.Err())
}

// ---- CDC lag surface ----

// cdcWatermark mirrors the JSON written by analytics/cdc_consumer.py
// (lake/bronze/cdc_watermark.json). Read fresh per request — the file is
// small and this endpoint is polled by ops tooling, not hot paths.
type cdcWatermark struct {
	Seq       int64  `json:"seq"`
	LSN       any    `json:"lsn"`
	UpdatedAt string `json:"updated_at"`
	Tables    map[string]struct {
		Events        int64  `json:"events"`
		LastSeq       int64  `json:"last_seq"`
		LastOp        string `json:"last_op"`
		LastAppliedAt string `json:"last_applied_at"`
	} `json:"tables"`
	Offsets map[string]map[string]int64 `json:"offsets"`
}

func lagSeconds(ts string) *float64 {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return nil
	}
	s := time.Since(t).Seconds()
	if s < 0 {
		s = 0
	}
	return &s
}

// cdcStatusHandler reports CDC freshness. It deliberately does NOT use
// the Querier: the watermark is a file produced by the Python consumer,
// not a Postgres table. Fail-closed semantics are preserved by the
// caller (q == nil still 503s); when CDC is not configured the endpoint
// reports cdc_enabled=false because full-refresh analytics is a
// supported mode, not an error (docs/CDC.md).
func cdcStatusHandler(wmPath string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if wmPath == "" {
			appx.JSON(w, 200, map[string]any{
				"cdc_enabled": false, "mode": "full-refresh"})
			return
		}
		b, err := os.ReadFile(wmPath)
		if err != nil {
			appx.JSON(w, 200, map[string]any{
				"cdc_enabled": true, "status": "no_watermark",
				"detail": "consumer has not written a watermark yet"})
			return
		}
		var wm cdcWatermark
		if err := json.Unmarshal(b, &wm); err != nil {
			appx.JSON(w, 200, map[string]any{
				"cdc_enabled": true, "status": "unreadable_watermark",
				"detail": err.Error()})
			return
		}
		tables := map[string]any{}
		for name, t := range wm.Tables {
			tables[name] = map[string]any{
				"events":          t.Events,
				"last_op":         t.LastOp,
				"last_applied_at": t.LastAppliedAt,
				"lag_seconds":     lagSeconds(t.LastAppliedAt),
			}
		}
		appx.JSON(w, 200, map[string]any{
			"cdc_enabled": true,
			"status":      "ok",
			"seq":         wm.Seq,
			"lsn":         wm.LSN,
			"updated_at":  wm.UpdatedAt,
			"lag_seconds": lagSeconds(wm.UpdatedAt),
			"tables":      tables,
			"offsets":     wm.Offsets,
		})
	}
}

// ---- HTTP layer ----

func parseDate(s string) *time.Time {
	if s == "" {
		return nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return nil
	}
	return &t
}

// routes builds the mux. q may be nil (fail-closed: every endpoint
// answers 503 ANALYTICS_NOT_READY rather than inventing numbers).
func routes(q Querier) *http.ServeMux {
	mux := http.NewServeMux()
	appx.Health(mux, "analytics-svc")

	ready := func(w http.ResponseWriter) bool {
		if q == nil {
			appx.Err(w, 503, "ANALYTICS_NOT_READY", errNotReady)
			return false
		}
		return true
	}
	writeErr := func(w http.ResponseWriter, err error) {
		switch {
		case errors.Is(err, errNotReady):
			appx.Err(w, 503, "ANALYTICS_NOT_READY", err)
		case errors.Is(err, errUnknownMetric):
			appx.Err(w, 400, "UNKNOWN_METRIC", err)
		case errors.Is(err, errBadTenant):
			appx.Err(w, 400, "BAD_TENANT", err)
		default:
			appx.Err(w, 500, "QUERY_FAILED", err)
		}
	}
	// tenantArg extracts and validates the optional ?tenant= filter
	// (gap #7). Empty = platform view; an unknown-but-valid tenant simply
	// yields an empty result (WHERE tenant_id = $n matches nothing), never
	// a cross-tenant leak.
	tenantArg := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		t := r.URL.Query().Get("tenant")
		if _, err := tenantFilter(t); err != nil {
			writeErr(w, err)
			return "", false
		}
		return t, true
	}

	mux.HandleFunc("GET /v1/analytics/overview", func(w http.ResponseWriter, r *http.Request) {
		if !ready(w) {
			return
		}
		tenant, ok := tenantArg(w, r)
		if !ok {
			return
		}
		o, err := q.Overview(r.Context(), tenant)
		if err != nil {
			writeErr(w, err)
			return
		}
		appx.JSON(w, 200, o)
	})

	mux.HandleFunc("GET /v1/analytics/timeseries", func(w http.ResponseWriter, r *http.Request) {
		if !ready(w) {
			return
		}
		tenant, ok := tenantArg(w, r)
		if !ok {
			return
		}
		ts, err := q.Timeseries(r.Context(), r.URL.Query().Get("metric"),
			parseDate(r.URL.Query().Get("from")), parseDate(r.URL.Query().Get("to")), tenant)
		if err != nil {
			writeErr(w, err)
			return
		}
		appx.JSON(w, 200, ts)
	})

	mux.HandleFunc("GET /v1/analytics/employers/health", func(w http.ResponseWriter, r *http.Request) {
		if !ready(w) {
			return
		}
		tenant, ok := tenantArg(w, r)
		if !ok {
			return
		}
		rows, err := q.EmployerHealth(r.Context(), tenant)
		if err != nil {
			writeErr(w, err)
			return
		}
		appx.JSON(w, 200, map[string]any{"employers": rows})
	})

	mux.HandleFunc("GET /v1/analytics/funds/aum", func(w http.ResponseWriter, r *http.Request) {
		if !ready(w) {
			return
		}
		tenant, ok := tenantArg(w, r)
		if !ok {
			return
		}
		funds, err := q.FundAUM(r.Context(), tenant)
		if err != nil {
			writeErr(w, err)
			return
		}
		var total int64
		var asOf string
		for _, f := range funds {
			total += f.AumKobo
			if f.AsOf > asOf {
				asOf = f.AsOf
			}
		}
		appx.JSON(w, 200, map[string]any{"funds": funds, "total_aum_kobo": total, "as_of": asOf})
	})

	// CDC freshness/lag surface (docs/CDC.md). Same 503 fail-closed gate
	// as the data endpoints; the payload itself comes from the consumer's
	// watermark file, never from Postgres.
	mux.Handle("GET /v1/analytics/cdc-status", func() http.Handler {
		h := cdcStatusHandler(appx.Env("CDC_WATERMARK_PATH", ""))
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !ready(w) {
				return
			}
			h(w, r)
		})
	}())

	return mux
}

func main() {
	// Read-only analytics: data comes from the `analytics` schema populated
	// by analytics/run.py. Missing DSN or schema => 503s, never fake data.
	//
	// Wave 28 (docs/PG-HA.md): this service issues ONLY read-only SELECTs
	// against the analytics marts, so it resolves appx.ReadDSN() —
	// READ_DATABASE_URL (a streaming read replica) when set, else
	// DATABASE_URL. LAG CAVEAT: mart rows may trail the primary by the
	// replication lag; analytics consumers are explicitly freshness-
	// tolerant (the /v1/analytics/cdc-status endpoint already surfaces
	// pipeline lag), so this is a safe replica read path.
	var q Querier
	if dsn := appx.ReadDSN(); dsn != "" {
		pq, err := newPGQuerier(context.Background(), dsn)
		if err != nil {
			log.Printf("analytics-svc: read DSN set but connection failed (%v) — serving 503 ANALYTICS_NOT_READY", err)
		} else {
			q = pq
			log.Printf("analytics-svc: serving from Postgres analytics schema (read DSN: replica when READ_DATABASE_URL set, else primary)")
		}
	} else {
		log.Printf("analytics-svc: DATABASE_URL unset — serving 503 ANALYTICS_NOT_READY")
	}

	appx.Serve("analytics-svc", appx.Env("PORT", "8097"), staffOnly(routes(q)))
}

// staffOnly limits the analytics marts to staff. The role header is set
// by the api-gateway only from a verified session token (client-sent
// copies are stripped at the edge); health checks stay open.
func staffOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v1/analytics") && !staffRoleHeader(r.Header.Get("X-Actor-Role")) {
			appx.Err(w, 403, "STAFF_REQUIRED", errors.New("authenticated staff identity required"))
			return
		}
		next.ServeHTTP(w, r)
	})
}

func staffRoleHeader(h string) bool {
	for _, role := range strings.Split(h, ",") {
		switch strings.TrimSpace(role) {
		case "TENANT_ADMIN", "OPS", "COMPLIANCE", "AUDITOR", "ADMIN", "STAFF":
			return true
		}
	}
	return false
}
