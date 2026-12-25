package tbledger

// Real-cluster smoke test, gated on TB_ADDRESSES (skipped by default).
//
// Run a single-node dev cluster:
//
//	# download the TigerBeetle binary matching tigerbeetle-go v0.17.0, then
//	tigerbeetle format --cluster=0 --replica=0 --replica-count=1 ./tb-data
//	tigerbeetle start --addresses=3001 ./tb-data
//
// then:
//
//	TB_ADDRESSES=3001 TB_CLUSTER_ID=0 GOTOOLCHAIN=local \
//	  go test ./internal/tbledger/ -run TestSmokeRealCluster -v
//
// The test is fully deterministic-tenant-scoped (unique tenant per run)
// so it is safe against a long-lived dev cluster.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/ledger"
	"github.com/munisp/pfaengine/internal/money"
)

func TestSmokeRealCluster(t *testing.T) {
	if os.Getenv("TB_ADDRESSES") == "" {
		t.Skip("TB_ADDRESSES not set — start a single-node cluster (see file header)")
	}
	client, ok, err := NewFromEnv()
	if err != nil || !ok {
		t.Fatalf("NewFromEnv = %v, %v, %v", client, ok, err)
	}
	defer client.Close()

	ctx := context.Background()
	tenant := fmt.Sprintf("t-smoke-%d", time.Now().UnixNano())
	e := New(client)

	cash := ledger.Account{ID: "cash", TenantID: tenant, Name: "Custody Cash", Type: ledger.Asset, Currency: "NGN"}
	rsa := ledger.Account{ID: "rsa", TenantID: tenant, Name: "Member RSA", Type: ledger.Liability, Currency: "NGN"}
	for _, a := range []ledger.Account{cash, rsa} {
		if err := e.OpenAccount(ctx, a); err != nil {
			t.Fatalf("OpenAccount(%s): %v", a.ID, err)
		}
		// Exists-ok: re-open is idempotent against the real cluster.
		if err := e.OpenAccount(ctx, a); err != nil {
			t.Fatalf("re-open(%s): %v", a.ID, err)
		}
	}

	ref := fmt.Sprintf("smoke-%d", time.Now().UnixNano())
	postings := []ledger.Posting{
		{AccountID: "cash", Debit: money.NGN(1000)},
		{AccountID: "rsa", Credit: money.NGN(1000)},
	}
	if _, err := e.Post(ctx, tenant, "smoke contribution", ref, postings); err != nil {
		t.Fatalf("Post: %v", err)
	}
	if _, err := e.Post(ctx, tenant, "smoke contribution", ref, postings); !errors.Is(err, ErrDuplicateRef) {
		t.Fatalf("repost = %v, want ErrDuplicateRef (no double-apply)", err)
	}
	if bal, err := e.Balance(ctx, "cash"); err != nil || bal != money.NGN(1000) {
		t.Fatalf("cash balance = %v, %v; want 1000.00", bal, err)
	}
	if bal, err := e.Balance(ctx, "rsa"); err != nil || bal != money.NGN(1000) {
		t.Fatalf("rsa balance = %v, %v; want 1000.00", bal, err)
	}
	lines, err := e.Journal(ctx, tenant, "cash")
	if err != nil || len(lines) != 1 || lines[0].Debit != money.NGN(1000) {
		t.Fatalf("Journal = %+v, %v; want one 1000.00 debit", lines, err)
	}
}
