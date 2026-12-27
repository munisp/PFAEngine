package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"testing"
	"time"
)

// fakeQuerier is an in-memory Querier for handler tests (no database).
type fakeQuerier struct {
	overview  *Overview
	ts        *Timeseries
	employers []EmployerHealth
	funds     []FundAUM
	err       error // injected failure (e.g. errNotReady)

	// lastTenant records the tenant filter the handler passed through, so
	// tests can prove the ?tenant= parameter reaches the query layer.
	lastTenant string
}

func (f *fakeQuerier) Overview(_ context.Context, tenant string) (*Overview, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.lastTenant = tenant
	return f.overview, nil
}

func (f *fakeQuerier) Timeseries(_ context.Context, metric string, _, _ *time.Time, tenant string) (*Timeseries, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.lastTenant = tenant
	if metric != "member_growth" {
		return nil, errUnknownMetric
	}
	return f.ts, nil
}

func (f *fakeQuerier) EmployerHealth(_ context.Context, tenant string) ([]EmployerHealth, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.lastTenant = tenant
	return f.employers, nil
}

func (f *fakeQuerier) FundAUM(_ context.Context, tenant string) ([]FundAUM, error) {
	if f.err != nil {
		return nil, f.err
	}
	f.lastTenant = tenant
	return f.funds, nil
}

func get(t *testing.T, h http.Handler, path string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
	return rr
}

func TestFailClosedWhenQuerierNil(t *testing.T) {
	h := routes(nil)
	for _, p := range []string{
		"/v1/analytics/overview",
		"/v1/analytics/timeseries?metric=member_growth",
		"/v1/analytics/employers/health",
		"/v1/analytics/funds/aum",
	} {
		rr := get(t, h, p)
		if rr.Code != 503 {
			t.Fatalf("%s: got %d, want 503", p, rr.Code)
		}
		var body map[string]string
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["code"] != "ANALYTICS_NOT_READY" {
			t.Fatalf("%s: code = %q", p, body["code"])
		}
	}
}

func TestOverview(t *testing.T) {
	h := routes(&fakeQuerier{overview: &Overview{
		TotalMembers: 3, TotalActiveMembers: 3, MembersAsOf: "2024-06-01",
		AumKobo: 30000, AumAsOf: "2024-06-01",
		LastMonth: "2024-05-01", LastMonthGrossKobo: 43000000, PrevMonthGrossKobo: 10000000,
		CaseSLAComplianceBps: 5000, CaseSLAMonth: "2024-06-01",
		KycFunnel: []FunnelStage{{Stage: "started", Sessions: 2}},
	}})
	rr := get(t, h, "/v1/analytics/overview")
	if rr.Code != 200 {
		t.Fatalf("got %d: %s", rr.Code, rr.Body)
	}
	var o Overview
	if err := json.Unmarshal(rr.Body.Bytes(), &o); err != nil {
		t.Fatal(err)
	}
	if o.TotalMembers != 3 || o.AumKobo != 30000 || o.LastMonthGrossKobo != 43000000 {
		t.Fatalf("unexpected overview: %+v", o)
	}
	if len(o.KycFunnel) != 1 || o.KycFunnel[0].Sessions != 2 {
		t.Fatalf("funnel: %+v", o.KycFunnel)
	}
}

func TestTimeseries(t *testing.T) {
	h := routes(&fakeQuerier{ts: &Timeseries{Metric: "member_growth",
		Points: []TSPoint{{Label: "2024-01-05", Value: 1, Value2: 1}}}})

	rr := get(t, h, "/v1/analytics/timeseries?metric=member_growth&from=2024-01-01&to=2024-12-31")
	if rr.Code != 200 {
		t.Fatalf("got %d: %s", rr.Code, rr.Body)
	}
	var tsResp Timeseries
	if err := json.Unmarshal(rr.Body.Bytes(), &tsResp); err != nil {
		t.Fatal(err)
	}
	if len(tsResp.Points) != 1 || tsResp.Points[0].Value != 1 {
		t.Fatalf("points: %+v", tsResp.Points)
	}

	rr = get(t, h, "/v1/analytics/timeseries?metric=bogus")
	if rr.Code != 400 {
		t.Fatalf("unknown metric: got %d, want 400", rr.Code)
	}
}

func TestEmployerHealthAndFundAUM(t *testing.T) {
	h := routes(&fakeQuerier{
		employers: []EmployerHealth{
			{EmployerID: "emp-1", EmployerName: "Acme", RemittanceHealth: "HEALTHY", TotalRemittedKobo: 43000000},
			{EmployerID: "emp-2", EmployerName: "Ghost", RemittanceHealth: "DEFAULTING"},
		},
		funds: []FundAUM{
			{FundID: "FUND_II", FundName: "Fund II", AsOf: "2024-06-01", PriceKobo: 16000, UnitsRaw: 200000000, AumKobo: 32000},
			{FundID: "FUND_IV", FundName: "Fund IV", AsOf: "2024-06-01", PriceKobo: 10000, UnitsRaw: 100000000, AumKobo: 10000},
		},
	})

	rr := get(t, h, "/v1/analytics/employers/health")
	if rr.Code != 200 {
		t.Fatalf("got %d", rr.Code)
	}
	var eh struct {
		Employers []EmployerHealth `json:"employers"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &eh); err != nil {
		t.Fatal(err)
	}
	if len(eh.Employers) != 2 || eh.Employers[1].RemittanceHealth != "DEFAULTING" {
		t.Fatalf("employers: %+v", eh.Employers)
	}

	rr = get(t, h, "/v1/analytics/funds/aum")
	if rr.Code != 200 {
		t.Fatalf("got %d", rr.Code)
	}
	var fa struct {
		Funds        []FundAUM `json:"funds"`
		TotalAumKobo int64     `json:"total_aum_kobo"`
		AsOf         string    `json:"as_of"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &fa); err != nil {
		t.Fatal(err)
	}
	if fa.TotalAumKobo != 42000 || fa.AsOf != "2024-06-01" || len(fa.Funds) != 2 {
		t.Fatalf("aum: %+v", fa)
	}
}

func TestSchemaMissingMapsTo503(t *testing.T) {
	h := routes(&fakeQuerier{err: errNotReady})
	rr := get(t, h, "/v1/analytics/overview")
	if rr.Code != 503 {
		t.Fatalf("got %d, want 503", rr.Code)
	}
}

func TestQueryFailureMapsTo500(t *testing.T) {
	h := routes(&fakeQuerier{err: errors.New("boom")})
	rr := get(t, h, "/v1/analytics/overview")
	if rr.Code != 500 {
		t.Fatalf("got %d, want 500", rr.Code)
	}
}

func TestHealthz(t *testing.T) {
	rr := get(t, routes(nil), "/healthz")
	if rr.Code != 200 {
		t.Fatalf("healthz: got %d", rr.Code)
	}
}

func TestCDCStatusFailClosed(t *testing.T) {
	// nil querier => 503 like every other endpoint, even though the
	// payload itself is file-based.
	rr := get(t, routes(nil), "/v1/analytics/cdc-status")
	if rr.Code != 503 {
		t.Fatalf("got %d, want 503", rr.Code)
	}
}

func TestCDCStatusDisabledWithoutEnv(t *testing.T) {
	t.Setenv("CDC_WATERMARK_PATH", "")
	h := routes(&fakeQuerier{})
	rr := get(t, h, "/v1/analytics/cdc-status")
	if rr.Code != 200 {
		t.Fatalf("got %d", rr.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["cdc_enabled"] != false || body["mode"] != "full-refresh" {
		t.Fatalf("unexpected: %v", body)
	}
}

func TestCDCStatusNoWatermarkYet(t *testing.T) {
	t.Setenv("CDC_WATERMARK_PATH", t.TempDir()+"/missing.json")
	h := routes(&fakeQuerier{})
	rr := get(t, h, "/v1/analytics/cdc-status")
	if rr.Code != 200 {
		t.Fatalf("got %d", rr.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["cdc_enabled"] != true || body["status"] != "no_watermark" {
		t.Fatalf("unexpected: %v", body)
	}
}

func TestCDCStatusWithWatermark(t *testing.T) {
	ts := time.Now().UTC().Add(-5 * time.Second).Format(time.RFC3339)
	wm := `{"version":1,"seq":42,"lsn":777,"updated_at":"` + ts + `",
	  "offsets":{"pfaengine.public.member":{"0":12}},
	  "tables":{"member":{"events":40,"last_seq":42,"last_op":"u",
	    "last_applied_at":"` + ts + `"}}}`
	path := t.TempDir() + "/cdc_watermark.json"
	if err := os.WriteFile(path, []byte(wm), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CDC_WATERMARK_PATH", path)
	h := routes(&fakeQuerier{})
	rr := get(t, h, "/v1/analytics/cdc-status")
	if rr.Code != 200 {
		t.Fatalf("got %d", rr.Code)
	}
	var body struct {
		CDCEnabled bool    `json:"cdc_enabled"`
		Status     string  `json:"status"`
		Seq        int64   `json:"seq"`
		LagSeconds float64 `json:"lag_seconds"`
		Tables     map[string]struct {
			Events     int64   `json:"events"`
			LagSeconds float64 `json:"lag_seconds"`
		} `json:"tables"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if !body.CDCEnabled || body.Status != "ok" || body.Seq != 42 {
		t.Fatalf("unexpected: %+v", body)
	}
	if body.LagSeconds < 4 || body.Tables["member"].Events != 40 {
		t.Fatalf("lag/tables: %+v", body)
	}
}

// ---- tenant scoping (gap #7) ----

func TestTenantValidation(t *testing.T) {
	h := routes(&fakeQuerier{overview: &Overview{KycFunnel: []FunnelStage{}}})
	// Invalid tenant shapes are rejected before any query runs.
	for _, bad := range []string{
		"' OR '1'='1", "a b", "../x", "t;DROP", "", "*",
		"-lead-dash", string(make([]byte, 65)),
	} {
		if bad == "" {
			continue // empty means platform view, tested below
		}
		rr := get(t, h, "/v1/analytics/overview?tenant="+url.QueryEscape(bad))
		if rr.Code != 400 {
			t.Fatalf("tenant %q: got %d, want 400", bad, rr.Code)
		}
		var body map[string]string
		if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if body["code"] != "BAD_TENANT" {
			t.Fatalf("tenant %q: code = %q", bad, body["code"])
		}
	}
}

func TestTenantFilterPassedThrough(t *testing.T) {
	fq := &fakeQuerier{overview: &Overview{KycFunnel: []FunnelStage{}}}
	h := routes(fq)
	if rr := get(t, h, "/v1/analytics/overview"); rr.Code != 200 {
		t.Fatalf("platform view: got %d", rr.Code)
	}
	if fq.lastTenant != "" {
		t.Fatalf("default must stay the platform view, tenant=%q", fq.lastTenant)
	}
	if rr := get(t, h, "/v1/analytics/overview?tenant=acme-pfa"); rr.Code != 200 {
		t.Fatalf("tenant view: got %d", rr.Code)
	}
	if fq.lastTenant != "acme-pfa" {
		t.Fatalf("tenant filter not passed through: %q", fq.lastTenant)
	}
}

// TestPGTwoTenantNoLeak proves at the query layer that the ?tenant=
// filter can never return another tenant's rows. It needs a live
// Postgres with the analytics schema exported by analytics/run.py —
// guarded by TEST_DATABASE_URL like the Python export test.
func TestPGTwoTenantNoLeak(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()

	// Build a minimal two-tenant gold schema (dropped on cleanup), so the
	// test is idempotent and side-effect free.
	stmts := []string{
		`CREATE SCHEMA IF NOT EXISTS analytics`,
		`CREATE TABLE analytics.gold_member_growth_daily (
		    tenant_id TEXT, dt DATE, new_members BIGINT,
		    new_active_members BIGINT, total_members BIGINT,
		    total_active_members BIGINT)`,
		`INSERT INTO analytics.gold_member_growth_daily VALUES
		    ('tt-a', '2024-01-05', 1, 1, 2, 2),
		    ('tt-b', '2024-01-05', 1, 1, 1, 1)`,
		`CREATE TABLE analytics.gold_fund_aum_daily (
		    dt DATE, tenant_id TEXT, fund_id TEXT, fund_name TEXT,
		    price_kobo BIGINT, units_raw BIGINT, aum_kobo BIGINT,
		    data_quality TEXT, total_aum_kobo BIGINT)`,
		`INSERT INTO analytics.gold_fund_aum_daily VALUES
		    ('2024-06-01', 'tt-a', 'FUND_A', 'Fund A', 10000, 100000000, 10000, 'snapshot', 10000),
		    ('2024-06-01', 'tt-b', 'FUND_B', 'Fund B', 20000, 200000000, 40000, 'snapshot', 40000)`,
		`CREATE TABLE analytics.gold_contribution_monthly_by_employer (
		    tenant_id TEXT, employer_id TEXT, employer_name TEXT, month DATE,
		    contributions BIGINT, distinct_members BIGINT, gross_kobo BIGINT,
		    employee_kobo BIGINT, employer_kobo BIGINT, voluntary_kobo BIGINT)`,
		`INSERT INTO analytics.gold_contribution_monthly_by_employer VALUES
		    ('tt-a', 'emp-a', 'Acme', '2024-05-01', 2, 2, 30000, 12000, 18000, 0),
		    ('tt-b', 'emp-b', 'Zulu', '2024-05-01', 1, 1, 70000, 30000, 40000, 0)`,
		`CREATE TABLE analytics.gold_case_sla_compliance (
		    tenant_id TEXT, month DATE, case_type TEXT, queue TEXT,
		    total_cases BIGINT, open_cases BIGINT, resolved_cases BIGINT,
		    breached_cases BIGINT, sla_compliance_bps BIGINT,
		    avg_resolution_hours DOUBLE PRECISION)`,
		`INSERT INTO analytics.gold_case_sla_compliance VALUES
		    ('tt-a', '2024-06-01', 'COMPLAINT', 'service', 1, 0, 1, 0, 10000, 24.0),
		    ('tt-b', '2024-06-01', 'FRAUD', 'fraud', 1, 1, 0, 1, 0, NULL)`,
		`CREATE TABLE analytics.gold_kyc_funnel (
		    tenant_id TEXT, stage_order INT, stage TEXT, sessions BIGINT)`,
		`INSERT INTO analytics.gold_kyc_funnel VALUES
		    ('tt-a', 1, 'started', 5), ('tt-a', 5, 'auto_approved', 4),
		    ('tt-b', 1, 'started', 7), ('tt-b', 5, 'auto_approved', 1)`,
	}
	db2, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()
	db2.SetMaxOpenConns(1)
	if _, err := db2.ExecContext(ctx, `DROP TABLE IF EXISTS
	    analytics.gold_member_growth_daily, analytics.gold_fund_aum_daily,
	    analytics.gold_contribution_monthly_by_employer,
	    analytics.gold_case_sla_compliance, analytics.gold_kyc_funnel`); err != nil {
		t.Fatal(err)
	}
	for _, s := range stmts {
		if _, err := db2.ExecContext(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	q := &pgQuerier{db: db2}
	t.Cleanup(func() {
		db2.ExecContext(context.Background(), `DROP TABLE IF EXISTS
		    analytics.gold_member_growth_daily, analytics.gold_fund_aum_daily,
		    analytics.gold_contribution_monthly_by_employer,
		    analytics.gold_case_sla_compliance, analytics.gold_kyc_funnel`)
	})

	// Tenant A sees only tenant A numbers.
	ov, err := q.Overview(ctx, "tt-a")
	if err != nil {
		t.Fatal(err)
	}
	if ov.TotalMembers != 2 || ov.AumKobo != 10000 || ov.LastMonthGrossKobo != 30000 {
		t.Fatalf("tt-a overview leaked or wrong: %+v", ov)
	}
	var started int64
	for _, st := range ov.KycFunnel {
		if st.Stage == "started" {
			started = st.Sessions
		}
	}
	if started != 5 {
		t.Fatalf("tt-a funnel leaked: %+v", ov.KycFunnel)
	}

	// Tenant B sees only tenant B numbers.
	ovB, err := q.Overview(ctx, "tt-b")
	if err != nil {
		t.Fatal(err)
	}
	if ovB.TotalMembers != 1 || ovB.AumKobo != 40000 || ovB.LastMonthGrossKobo != 70000 {
		t.Fatalf("tt-b overview leaked or wrong: %+v", ovB)
	}

	// Platform view is the explicit aggregation: 2 + 1 members, and the
	// AUM of the shared NAV date summed across tenants.
	ovP, err := q.Overview(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if ovP.TotalMembers != 3 || ovP.AumKobo != 50000 {
		t.Fatalf("platform aggregation wrong: %+v", ovP)
	}

	// Unknown tenant: empty result, never a leak.
	ovU, err := q.Overview(ctx, "no-such-tenant")
	if err != nil {
		t.Fatal(err)
	}
	if ovU.TotalMembers != 0 || ovU.AumKobo != 0 || len(ovU.KycFunnel) != 0 {
		t.Fatalf("unknown tenant must be empty: %+v", ovU)
	}
	tsU, err := q.Timeseries(ctx, "member_growth", nil, nil, "no-such-tenant")
	if err != nil {
		t.Fatal(err)
	}
	if len(tsU.Points) != 0 {
		t.Fatalf("unknown tenant timeseries must be empty: %+v", tsU.Points)
	}

	// Timeseries: tenant filter vs platform view.
	tsA, err := q.Timeseries(ctx, "member_growth", nil, nil, "tt-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(tsA.Points) != 1 || tsA.Points[0].Value2 != 1 {
		t.Fatalf("tt-a member_growth wrong: %+v", tsA.Points)
	}
	fundsB, err := q.FundAUM(ctx, "tt-b")
	if err != nil {
		t.Fatal(err)
	}
	if len(fundsB) != 1 || fundsB[0].FundID != "FUND_B" {
		t.Fatalf("tt-b funds leaked: %+v", fundsB)
	}
}
