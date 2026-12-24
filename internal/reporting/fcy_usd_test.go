package reporting

import (
	"strings"
	"testing"
	"time"
)

func TestBuildFCYUSDReport(t *testing.T) {
	at := time.Date(2026, 3, 2, 10, 0, 0, 0, time.UTC)
	rep := BuildFCYUSDReport("t1", "2026-03-02", true, at,
		[]FCYUSDBalance{
			{RetirementCents: 40000, ContingentCents: 59000},
			{RetirementCents: 20000, ContingentCents: 30000},
		},
		[]FCYUSDEvent{
			{Kind: FCYUSDContribution, AmountCents: 100000, NFIUReportable: false},
			{Kind: FCYUSDContribution, AmountCents: 2_000_000, NFIUReportable: true},
			{Kind: FCYUSDWithdrawal, AmountCents: 1000, TaxCents: 100},
			{Kind: FCYUSDRetirementWithdrawal, AmountCents: 5000},
			{Kind: FCYUSDReturnInitiated, AmountCents: 250000},
			{Kind: FCYUSDReturnCompleted, AmountCents: 250000},
		},
		[]FCYUSDTaxRemittance{
			{TaxCents: 100, DueAt: at.AddDate(0, 0, 21)},
			{TaxCents: 500, DueAt: at.AddDate(0, 0, 21), Remitted: true},
		},
	)
	if rep.Code != FCYUSDDailyCode {
		t.Fatalf("code %s", rep.Code)
	}
	if rep.Accounts != 2 || rep.RetirementCents != 60000 || rep.ContingentCents != 89000 || rep.TotalCents != 149000 {
		t.Fatalf("balances: %+v", rep)
	}
	if rep.InflowCount != 2 || rep.InflowCents != 2_100_000 {
		t.Fatalf("inflows: %+v", rep)
	}
	if rep.OutflowCount != 2 || rep.OutflowCents != 6000 {
		t.Fatalf("outflows: %+v", rep)
	}
	if rep.NFIULodgmentCount != 1 || rep.NFIULodgmentCents != 2_000_000 {
		t.Fatalf("nfiu: %+v", rep)
	}
	if rep.ReturnsInitiated != 1 || rep.ReturnsCompleted != 1 {
		t.Fatalf("returns: %+v", rep)
	}
	if rep.EarlyWithdrawals != 1 || rep.TaxAssessedCents != 100 {
		t.Fatalf("early tax: %+v", rep)
	}
	if rep.TaxRemittanceDueCount != 1 || rep.TaxRemittanceDueCents != 100 ||
		rep.TaxRemittedCount != 1 || rep.TaxRemittedCents != 500 {
		t.Fatalf("remittances: %+v", rep)
	}
	// Monthly code.
	repM := BuildFCYUSDReport("t1", "2026-03", false, at, nil, nil, nil)
	if repM.Code != FCYUSDMonthlyCode {
		t.Fatalf("monthly code %s", repM.Code)
	}
	// CSV is deterministic: header + one row.
	csv := string(rep.CSV())
	lines := strings.Split(strings.TrimSpace(csv), "\n")
	if len(lines) != 2 {
		t.Fatalf("csv lines: %d", len(lines))
	}
	if !strings.HasPrefix(lines[0], "code,tenant_id,period,") {
		t.Fatalf("csv header: %s", lines[0])
	}
	if !strings.HasPrefix(lines[1], "FCY-USD-DAILY,t1,2026-03-02,") {
		t.Fatalf("csv row: %s", lines[1])
	}
	if got1, got2 := rep.CSV(), rep.CSV(); string(got1) != string(got2) {
		t.Fatal("CSV must be deterministic")
	}
}
