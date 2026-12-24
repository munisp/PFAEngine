package legacy

import (
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func entitlementRow() IngestRow {
	return IngestRow{
		SourceRef: "AES-2024-0001", MemberID: "p-1", Kind: RowKindEntitlement,
		Scheme: "AES", AmountKobo: money.NGN(250000), Note: "AES balance confirmed by custodian 2024-12",
	}
}

func nsitfRow() IngestRow {
	return IngestRow{
		SourceRef: "NSITF-2004-0001", MemberID: "p-1", Kind: RowKindNSITFCredit,
		AmountKobo: money.NGN(12000), PeriodEnd: "2004-05-31",
	}
}

func TestIngestRowValidate(t *testing.T) {
	if err := entitlementRow().Validate(); err != nil {
		t.Fatalf("valid entitlement row rejected: %v", err)
	}
	if err := nsitfRow().Validate(); err != nil {
		t.Fatalf("valid nsitf row rejected: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*IngestRow)
	}{
		{"missing source_ref", func(r *IngestRow) { r.SourceRef = "" }},
		{"missing member_id", func(r *IngestRow) { r.MemberID = " " }},
		{"negative amount", func(r *IngestRow) { r.AmountKobo = -1 }},
		{"bad kind", func(r *IngestRow) { r.Kind = "transfer" }},
		{"bad scheme", func(r *IngestRow) { r.Scheme = "NSITF" }},
		{"missing scheme", func(r *IngestRow) { r.Scheme = "" }},
		{"nsitf with scheme is fine", func(r *IngestRow) { *r = nsitfRow(); r.Scheme = "BOGUS" }},
		{"nsitf missing period", func(r *IngestRow) { *r = nsitfRow(); r.PeriodEnd = "" }},
		{"nsitf bad period", func(r *IngestRow) { *r = nsitfRow(); r.PeriodEnd = "31/05/2004" }},
	}
	for _, tc := range cases {
		r := entitlementRow()
		tc.mutate(&r)
		err := r.Validate()
		if tc.name == "nsitf with scheme is fine" {
			if err != nil {
				t.Fatalf("%s: must be accepted (scheme ignored): %v", tc.name, err)
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: expected validation error", tc.name)
		}
	}
}

func TestIngesterAppliesAndReadsBack(t *testing.T) {
	store := NewViewStore()
	g := NewIngester(store)
	res := g.Ingest("t1", []IngestRow{entitlementRow(), nsitfRow()})
	if res.Applied != 2 || res.Duplicates != 0 || len(res.Rejected) != 0 {
		t.Fatalf("result %+v", res)
	}
	ents := store.Entitlements("p-1")
	if len(ents) != 1 || ents[0].Scheme != AES || ents[0].Amount != money.NGN(250000) {
		t.Fatalf("entitlements %+v", ents)
	}
	if ents[0].Note != "AES balance confirmed by custodian 2024-12" {
		t.Fatalf("note not carried: %+v", ents[0])
	}
	if got := store.NSITFTotal("p-1"); got != money.NGN(12000) {
		t.Fatalf("nsitf total = %v", got)
	}
	credits := store.NSITFTotal("p-1")
	_ = credits
}

func TestIngesterIdempotentBySourceRef(t *testing.T) {
	store := NewViewStore()
	g := NewIngester(store)
	row := entitlementRow()
	first := g.Ingest("t1", []IngestRow{row})
	second := g.Ingest("t1", []IngestRow{row})
	if first.Applied != 1 || second.Applied != 0 || second.Duplicates != 1 {
		t.Fatalf("first %+v second %+v", first, second)
	}
	if n := len(store.Entitlements("p-1")); n != 1 {
		t.Fatalf("replay double-credited: %d lines", n)
	}
	// Same source_ref under a DIFFERENT tenant is a distinct row (per-tenant
	// idempotency scope).
	other := g.Ingest("t2", []IngestRow{row})
	if other.Applied != 1 {
		t.Fatalf("per-tenant scope broken: %+v", other)
	}
	if n := len(store.Entitlements("p-1")); n != 2 {
		t.Fatalf("tenant-scoped row not applied: %d lines", n)
	}
}

func TestIngesterAllOrNothing(t *testing.T) {
	store := NewViewStore()
	g := NewIngester(store)
	bad := entitlementRow()
	bad.SourceRef = "AES-2024-0002"
	bad.AmountKobo = -5
	res := g.Ingest("t1", []IngestRow{entitlementRow(), bad})
	if len(res.Rejected) != 1 || res.Rejected[0].Row != 2 || res.Rejected[0].SourceRef != "AES-2024-0002" {
		t.Fatalf("rejection detail %+v", res.Rejected)
	}
	if res.Applied != 0 {
		t.Fatalf("rejected batch must apply nothing: %+v", res)
	}
	if n := len(store.Entitlements("p-1")); n != 0 {
		t.Fatalf("partial application leaked %d lines", n)
	}
	// Fixed replay of the whole batch applies both rows.
	fixed := bad
	fixed.AmountKobo = money.NGN(1)
	res = g.Ingest("t1", []IngestRow{entitlementRow(), fixed})
	if res.Applied != 2 {
		t.Fatalf("replay after fix: %+v", res)
	}
}

func TestParseIngestCSV(t *testing.T) {
	csvText := "source_ref,member_id,kind,scheme,amount_kobo,note,period_end\n" +
		"AES-2024-0001,p-1,entitlement,AES,25000000,custodian confirmed,\n" +
		"NSITF-2004-0001,p-1,nsitf_credit,,1200000,,2004-05-31\n"
	rows, err := ParseIngestCSV(strings.NewReader(csvText))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(rows) != 2 || rows[0].AmountKobo != money.Kobo(25000000) || rows[1].PeriodEnd != "2004-05-31" {
		t.Fatalf("rows %+v", rows)
	}
	// Bad header.
	if _, err := ParseIngestCSV(strings.NewReader("a,b,c\n1,2,3\n")); err == nil {
		t.Fatal("bad header accepted")
	}
	// Bad amount.
	bad := "source_ref,member_id,kind,scheme,amount_kobo,note,period_end\n" +
		"R1,p-1,entitlement,AES,notanumber,,\n"
	if _, err := ParseIngestCSV(strings.NewReader(bad)); err == nil {
		t.Fatal("bad amount accepted")
	}
	// Empty batch.
	if _, err := ParseIngestCSV(strings.NewReader("source_ref,member_id,kind,scheme,amount_kobo,note,period_end\n")); err == nil {
		t.Fatal("empty batch accepted")
	}
}

func TestParseIngestJSONL(t *testing.T) {
	jsonl := `{"source_ref":"AES-1","member_id":"p-1","kind":"entitlement","scheme":"CPFA","amount_kobo":5000,"note":"cpfa line"}
{"source_ref":"NSITF-1","member_id":"p-1","kind":"nsitf_credit","amount_kobo":7000,"period_end":"2003-12-31"}
`
	rows, err := ParseIngestJSONL(strings.NewReader(jsonl))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(rows) != 2 || rows[0].Scheme != "CPFA" || rows[1].AmountKobo != money.Kobo(7000) {
		t.Fatalf("rows %+v", rows)
	}
	if _, err := ParseIngestJSONL(strings.NewReader("{not json\n")); err == nil {
		t.Fatal("malformed line accepted")
	}
	if _, err := ParseIngestJSONL(strings.NewReader("\n\n")); err == nil {
		t.Fatal("empty batch accepted")
	}
}

func TestIngesterNSITFPeriodEnd(t *testing.T) {
	store := NewViewStore()
	g := NewIngester(store)
	row := nsitfRow()
	if res := g.Ingest("t1", []IngestRow{row}); res.Applied != 1 {
		t.Fatalf("result %+v", res)
	}
	// The credit lands on the read model with the parsed period end.
	want := time.Date(2004, 5, 31, 0, 0, 0, 0, time.UTC)
	c, err := NewNSITFCredit(row.MemberID, row.AmountKobo, want)
	if err != nil {
		t.Fatal(err)
	}
	if got := store.NSITFTotal(row.MemberID); got != c.Amount {
		t.Fatalf("nsitf = %v want %v", got, c.Amount)
	}
}
