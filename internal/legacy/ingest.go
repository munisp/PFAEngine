package legacy

// ingest.go — Wave 10 (Track C): batch ingestion tooling for the legacy
// consolidated-view read model (G10). The AES/CPFA/ABS migration tooling
// and the pre-2004 NSITF credit register feed member entitlements into
// the ViewStore through the Ingester below so that the one-view endpoint
// (GET /api/v1/members/{id}/retirement-view) serves real data.
//
// Row format (CSV or JSONL — one row per line/record):
//
//	source_ref  — durable reference from the migration source system;
//	              the idempotency anchor (scoped per tenant).
//	member_id   — internal member/person id the entitlement belongs to.
//	kind        — "entitlement" (AES/CPFA/ABS legacy-scheme line) or
//	              "nsitf_credit" (BR-28 pre-2004 NSITF credit).
//	scheme      — AES | CPFA | ABS (required for kind=entitlement).
//	amount_kobo — integer kobo; must be non-negative (never a silent
//	              debit — corrections are new rows against new refs).
//	note        — free text, e.g. "AES balance confirmed by custodian
//	              2024-12" (entitlement rows).
//	period_end  — YYYY-MM-DD end of the recognized contribution period
//	              (required for kind=nsitf_credit).
//
// CSV header: source_ref,member_id,kind,scheme,amount_kobo,note,period_end
// JSONL: one JSON object per line with the same keys.
//
// Idempotency: the Ingester tracks (tenant, source_ref); a replayed row is
// a no-op counted as a duplicate, never a double-credit. Batches are
// all-or-nothing: any invalid row rejects the whole batch before anything
// is applied, so a failed batch can be fixed and replayed safely.

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// Ingest row kinds.
const (
	RowKindEntitlement = "entitlement"
	RowKindNSITFCredit = "nsitf_credit"
)

// ingestCSVHeader is the exact CSV column order of an ingestion batch.
var ingestCSVHeader = []string{
	"source_ref", "member_id", "kind", "scheme", "amount_kobo", "note", "period_end",
}

// IngestRow is one legacy-entitlement ingestion record (see the file
// comment for the field semantics).
type IngestRow struct {
	SourceRef  string     `json:"source_ref"`
	MemberID   string     `json:"member_id"`
	Kind       string     `json:"kind"`
	Scheme     string     `json:"scheme,omitempty"`
	AmountKobo money.Kobo `json:"amount_kobo"`
	Note       string     `json:"note,omitempty"`
	PeriodEnd  string     `json:"period_end,omitempty"`
}

// RowError pinpoints one rejected row in a batch (1-based row number,
// excluding the CSV header).
type RowError struct {
	Row       int    `json:"row"`
	SourceRef string `json:"source_ref,omitempty"`
	Err       string `json:"error"`
}

// IngestResult summarizes one batch: rows applied, rows skipped as
// idempotent duplicates, and — for a rejected batch — the per-row errors
// (all-or-nothing: Rejected non-empty means nothing was applied).
type IngestResult struct {
	Applied    int        `json:"applied"`
	Duplicates int        `json:"duplicates"`
	Rejected   []RowError `json:"rejected,omitempty"`
}

// ParseSchemeKind maps an ingestion scheme token onto a SchemeKind.
// NSITF is not a valid entitlement scheme here — pre-2004 NSITF
// contributions arrive as kind=nsitf_credit rows (BR-28).
func ParseSchemeKind(s string) (SchemeKind, error) {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "AES":
		return AES, nil
	case "CPFA":
		return CPFA, nil
	case "ABS":
		return ABS, nil
	}
	return 0, fmt.Errorf("legacy: ingest: unknown scheme %q (want AES|CPFA|ABS)", s)
}

// Validate checks one row's fields without touching the store.
func (r IngestRow) Validate() error {
	if strings.TrimSpace(r.SourceRef) == "" {
		return errors.New("source_ref is required")
	}
	if strings.TrimSpace(r.MemberID) == "" {
		return errors.New("member_id is required")
	}
	if r.AmountKobo < 0 {
		return errors.New("amount_kobo must be non-negative")
	}
	switch strings.ToLower(strings.TrimSpace(r.Kind)) {
	case RowKindEntitlement:
		if _, err := ParseSchemeKind(r.Scheme); err != nil {
			return err
		}
	case RowKindNSITFCredit:
		if _, err := time.Parse("2006-01-02", strings.TrimSpace(r.PeriodEnd)); err != nil {
			return fmt.Errorf("period_end %q must be YYYY-MM-DD", r.PeriodEnd)
		}
	default:
		return fmt.Errorf("kind %q must be %s|%s", r.Kind, RowKindEntitlement, RowKindNSITFCredit)
	}
	return nil
}

// entitlement converts a validated entitlement row into a store line.
func (r IngestRow) entitlement() Entitlement {
	kind, _ := ParseSchemeKind(r.Scheme)
	return Entitlement{
		MemberID: strings.TrimSpace(r.MemberID),
		Scheme:   kind,
		Amount:   r.AmountKobo,
		Note:     strings.TrimSpace(r.Note),
	}
}

// nsitfCredit converts a validated nsitf_credit row into a store credit.
func (r IngestRow) nsitfCredit() NSITFCredit {
	periodEnd, _ := time.Parse("2006-01-02", strings.TrimSpace(r.PeriodEnd))
	return NSITFCredit{
		MemberID:  strings.TrimSpace(r.MemberID),
		Amount:    r.AmountKobo,
		PeriodEnd: periodEnd,
	}
}

// Ingester applies validated batches to a ViewStore with per-tenant
// idempotency on source_ref. Safe for concurrent use.
type Ingester struct {
	store *ViewStore
	mu    sync.Mutex
	seen  map[string]bool // tenant|source_ref
}

// NewIngester wraps a ViewStore with ingestion idempotency tracking.
func NewIngester(store *ViewStore) *Ingester {
	return &Ingester{store: store, seen: map[string]bool{}}
}

func ingestKey(tenant, sourceRef string) string {
	return tenant + "|" + sourceRef
}

// Ingest validates the whole batch first (all-or-nothing), then applies
// new rows to the store. Replayed rows (same tenant + source_ref already
// ingested) are counted as duplicates and skipped — replay is always
// safe. An invalid row rejects the entire batch (Result.Rejected,
// nothing applied).
func (g *Ingester) Ingest(tenant string, rows []IngestRow) IngestResult {
	var res IngestResult
	// Validate everything before applying anything.
	for i, r := range rows {
		if err := r.Validate(); err != nil {
			res.Rejected = append(res.Rejected, RowError{Row: i + 1, SourceRef: r.SourceRef, Err: err.Error()})
		}
	}
	if len(res.Rejected) > 0 {
		return res
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, r := range rows {
		key := ingestKey(tenant, strings.TrimSpace(r.SourceRef))
		if g.seen[key] {
			res.Duplicates++
			continue
		}
		switch strings.ToLower(strings.TrimSpace(r.Kind)) {
		case RowKindEntitlement:
			g.store.Put(r.entitlement())
		case RowKindNSITFCredit:
			g.store.CreditNSITF(r.nsitfCredit())
		}
		g.seen[key] = true
		res.Applied++
	}
	return res
}

// ParseIngestCSV reads a CSV batch with the exact header
// source_ref,member_id,kind,scheme,amount_kobo,note,period_end.
// A malformed row (wrong column count, bad amount) is a hard parse
// error — ingestion never guesses.
func ParseIngestCSV(r io.Reader) ([]IngestRow, error) {
	cr := csv.NewReader(r)
	cr.TrimLeadingSpace = true
	head, err := cr.Read()
	if err != nil {
		return nil, fmt.Errorf("legacy: ingest: CSV header: %w", err)
	}
	if len(head) != len(ingestCSVHeader) {
		return nil, fmt.Errorf("legacy: ingest: CSV header has %d columns, want %d (%s)",
			len(head), len(ingestCSVHeader), strings.Join(ingestCSVHeader, ","))
	}
	for i, want := range ingestCSVHeader {
		if strings.ToLower(strings.TrimSpace(head[i])) != want {
			return nil, fmt.Errorf("legacy: ingest: CSV column %d is %q, want %q", i+1, head[i], want)
		}
	}
	var rows []IngestRow
	line := 1
	for {
		rec, err := cr.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		line++
		if err != nil {
			return nil, fmt.Errorf("legacy: ingest: CSV line %d: %w", line, err)
		}
		amount, err := strconv.ParseInt(strings.TrimSpace(rec[4]), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("legacy: ingest: CSV line %d: amount_kobo %q is not an integer", line, rec[4])
		}
		rows = append(rows, IngestRow{
			SourceRef:  strings.TrimSpace(rec[0]),
			MemberID:   strings.TrimSpace(rec[1]),
			Kind:       strings.TrimSpace(rec[2]),
			Scheme:     strings.TrimSpace(rec[3]),
			AmountKobo: money.Kobo(amount),
			Note:       rec[5],
			PeriodEnd:  strings.TrimSpace(rec[6]),
		})
	}
	if len(rows) == 0 {
		return nil, errors.New("legacy: ingest: CSV batch has no rows")
	}
	return rows, nil
}

// ParseIngestJSONL reads a JSONL batch — one IngestRow JSON object per
// line, blank lines ignored. Malformed lines are hard parse errors.
func ParseIngestJSONL(r io.Reader) ([]IngestRow, error) {
	dec := json.NewDecoder(r)
	var rows []IngestRow
	for {
		var row IngestRow
		if err := dec.Decode(&row); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, fmt.Errorf("legacy: ingest: JSONL: %w", err)
		}
		rows = append(rows, row)
	}
	if len(rows) == 0 {
		return nil, errors.New("legacy: ingest: JSONL batch has no rows")
	}
	return rows, nil
}
