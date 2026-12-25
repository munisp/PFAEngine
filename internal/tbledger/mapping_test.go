package tbledger

import (
	"encoding/hex"
	"strings"
	"testing"

	tb "github.com/tigerbeetle/tigerbeetle-go"

	"github.com/munisp/pfaengine/internal/ledger"
)

func TestAccountIDDeterministic(t *testing.T) {
	a := AccountID("t1", "cash")
	b := AccountID("t1", "cash")
	if a != b {
		t.Fatalf("same input must derive same id: %v vs %v", a, b)
	}
	if a == AccountID("t1", "rsa") {
		t.Fatal("different accounts must derive different ids")
	}
	if a == AccountID("t2", "cash") {
		t.Fatal("different tenants must derive different ids")
	}
	if lo, hi := a.Uint64(); lo == 0 && hi == 0 {
		t.Fatal("derived id must never be zero")
	}
}

func TestMappingForRoundTrip(t *testing.T) {
	cases := []struct {
		acct   ledger.Account
		ledger uint32
		code   uint16
	}{
		{ledger.Account{ID: "cash", TenantID: "t1", Type: ledger.Asset, Currency: "NGN"}, LedgerNGN, CodeAsset},
		{ledger.Account{ID: "rsa", TenantID: "t1", Type: ledger.Liability, Currency: "NGN"}, LedgerNGN, CodeLiability},
		{ledger.Account{ID: "eq", TenantID: "t1", Type: ledger.Equity, Currency: "USD"}, LedgerUSD, CodeEquity},
		{ledger.Account{ID: "inc", TenantID: "t1", Type: ledger.Income, Currency: "NGN"}, LedgerNGN, CodeIncome},
		{ledger.Account{ID: "exp", TenantID: "t1", Type: ledger.Expense, Currency: "NGN"}, LedgerNGN, CodeExpense},
		{ledger.Account{ID: "sus", TenantID: "t1", Type: ledger.Suspense, Currency: "NGN"}, LedgerNGN, CodeSuspense},
	}
	for _, c := range cases {
		m, err := MappingFor(c.acct.TenantID, c.acct)
		if err != nil {
			t.Fatalf("MappingFor(%+v): %v", c.acct, err)
		}
		if uint32(m.TBLedger) != c.ledger {
			t.Fatalf("%s: tb_ledger = %d, want %d", c.acct.ID, m.TBLedger, c.ledger)
		}
		code, err := CodeForAccountType(c.acct.Type)
		if err != nil || code != c.code {
			t.Fatalf("%s: code = %d, %v; want %d", c.acct.ID, code, err, c.code)
		}
		// The hex tb_id must be the exact u128 bytes, reversible.
		if len(m.TBID) != 32 || strings.ToLower(m.TBID) != m.TBID {
			t.Fatalf("%s: tb_id not 32-char lowercase hex: %q", c.acct.ID, m.TBID)
		}
		raw, err := hex.DecodeString(m.TBID)
		if err != nil || len(raw) != 16 {
			t.Fatalf("%s: tb_id decode: %v", c.acct.ID, err)
		}
		if tb.BytesToUint128([16]byte(raw)) != AccountID(c.acct.TenantID, c.acct.ID) {
			t.Fatalf("%s: tb_id does not round-trip to AccountID", c.acct.ID)
		}
		if _, err := parseTBID(m.TBID); err != nil {
			t.Fatalf("parseTBID(%q): %v", m.TBID, err)
		}
	}
}

func TestMappingCodesFailClosed(t *testing.T) {
	if _, err := LedgerForCurrency("EUR"); err == nil {
		t.Fatal("unknown currency must fail closed")
	}
	if _, err := CodeForAccountType("UNKNOWN"); err == nil {
		t.Fatal("unknown account type must fail closed")
	}
	if _, err := MappingFor("t1", ledger.Account{ID: "x", Type: ledger.Asset, Currency: "EUR"}); err == nil {
		t.Fatal("unknown currency mapping must fail")
	}
}

func TestTransferIDDeterministic(t *testing.T) {
	a := TransferID("t1", "ref-1", "cash", "rsa", 0)
	if a != TransferID("t1", "ref-1", "cash", "rsa", 0) {
		t.Fatal("transfer id must be deterministic")
	}
	if a == TransferID("t1", "ref-1", "cash", "rsa", 1) {
		t.Fatal("seq must change the transfer id")
	}
	if a == TransferID("t1", "ref-2", "cash", "rsa", 0) {
		t.Fatal("reference must change the transfer id")
	}
	if a == TransferID("t2", "ref-1", "cash", "rsa", 0) {
		t.Fatal("tenant must change the transfer id")
	}
	if a == TransferID("t1", "ref-1", "rsa", "cash", 0) {
		t.Fatal("leg direction must change the transfer id")
	}
}
