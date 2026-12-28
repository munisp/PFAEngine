package store

// Wave 32 live-DB coverage for the transactional outbox (migration 0044):
// the event row commits atomically with the journal entry, the relay
// bookkeeping works, and the payload-freeze / no-delete triggers hold.
// Gated on TEST_DATABASE_URL.

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/events"
	"github.com/munisp/pfaengine/internal/ledger"
)

func openOutboxRepo(t *testing.T) (*LedgerRepo, context.Context) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return NewLedgerRepo(db), context.Background()
}

func TestOutboxWrittenAtomicallyWithJournalCommit(t *testing.T) {
	repo, ctx := openOutboxRepo(t)
	tenant := "obx-" + time.Now().Format("20060102150405.000000000")
	e := ledger.Entry{
		ID: "le-" + tenant, TenantID: tenant, Memo: "m", Reference: "ref-obx-1",
		Postings: []ledger.Posting{
			{AccountID: "a", Debit: 1000}, {AccountID: "b", Credit: 1000},
		},
		PostedAt: time.Now().UTC(),
	}
	if err := repo.SaveEntry(ctx, tenant, e); err != nil {
		t.Fatal(err)
	}
	rows, err := repo.FetchUnpublishedOutbox(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	var row *OutboxRow
	for i := range rows {
		if rows[i].EntryID == e.ID {
			row = &rows[i]
		}
	}
	if row == nil {
		t.Fatal("outbox row must exist in the same commit as the journal entry")
	}
	if row.Topic != events.TopicLedgerPosted || row.TenantID != tenant {
		t.Fatalf("wrong outbox row shape: %+v", row)
	}
	// The payload must be the canonical PostedEventPayload shape — the
	// same body the direct bus publish carries.
	want, _ := json.Marshal(ledger.PostedEventPayload(e))
	var gotMap, wantMap map[string]any
	if err := json.Unmarshal(row.Payload, &gotMap); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(want, &wantMap); err != nil {
		t.Fatal(err)
	}
	if gotMap["entry_id"] != wantMap["entry_id"] || gotMap["reference"] != wantMap["reference"] {
		t.Fatalf("payload drifted from PostedEventPayload: %v vs %v", gotMap, wantMap)
	}
	if len(gotMap["postings"].([]any)) != 2 {
		t.Fatal("payload must carry both posting legs")
	}

	// Idempotent re-save queues no second event.
	if err := repo.SaveEntry(ctx, tenant, e); err != nil {
		t.Fatal(err)
	}
	again, _ := repo.FetchUnpublishedOutbox(ctx, 100)
	count := 0
	for _, r := range again {
		if r.EntryID == e.ID {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("idempotent re-save must not duplicate the event: %d rows", count)
	}

	// Relay bookkeeping: mark published, then the row leaves the pending set.
	if err := repo.MarkOutboxPublished(ctx, row.ID); err != nil {
		t.Fatal(err)
	}
	final, _ := repo.FetchUnpublishedOutbox(ctx, 100)
	for _, r := range final {
		if r.EntryID == e.ID {
			t.Fatal("published row must leave the pending set")
		}
	}
}

func TestOutboxPayloadFreezeAndNoDelete(t *testing.T) {
	repo, ctx := openOutboxRepo(t)
	tenant := "obxg-" + time.Now().Format("20060102150405.000000000")
	e := ledger.Entry{
		ID: "le-" + tenant, TenantID: tenant, Memo: "m", Reference: "ref-obxg-1",
		Postings:  []ledger.Posting{{AccountID: "a", Debit: 5}, {AccountID: "b", Credit: 5}},
		PostedAt: time.Now().UTC(),
	}
	if err := repo.SaveEntry(ctx, tenant, e); err != nil {
		t.Fatal(err)
	}
	// Payload mutation must be rejected by the freeze trigger.
	_, err := repo.db.sql.ExecContext(ctx,
		`UPDATE ledger_outbox SET payload = '{"forged":true}'::jsonb WHERE entry_id = $1`, e.ID)
	if err == nil || !strings.Contains(err.Error(), "immutable") {
		t.Fatalf("payload freeze trigger must reject content mutation: %v", err)
	}
	// DELETE must be rejected (the outbox doubles as the event audit log).
	_, err = repo.db.sql.ExecContext(ctx,
		`DELETE FROM ledger_outbox WHERE entry_id = $1`, e.ID)
	if err == nil || !strings.Contains(err.Error(), "append-only") {
		t.Fatalf("outbox rows must be undeletable: %v", err)
	}
	// Relay bookkeeping columns stay updatable (that is the relay's job).
	rows, err := repo.FetchUnpublishedOutbox(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	var id int64 = -1
	for _, r := range rows {
		if r.EntryID == e.ID {
			id = r.ID
		}
	}
	if id < 0 {
		t.Fatal("row must exist")
	}
	if err := repo.MarkOutboxFailed(ctx, id, os.ErrDeadlineExceeded); err != nil {
		t.Fatalf("bookkeeping update must be allowed: %v", err)
	}
}
