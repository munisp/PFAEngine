package ledgerswitch

import (
	"context"
	"testing"

	"github.com/munisp/pfaengine/internal/ledger"
)

// ctxFake mimics Track A's ctx-native *tbledger.Engine shape.
type ctxFake struct {
	opened int
	posted int
}

func (f *ctxFake) OpenAccount(ctx context.Context, a ledger.Account) error {
	f.opened++
	return nil
}

func (f *ctxFake) Post(ctx context.Context, tenantID, memo, reference string, postings []ledger.Posting) (ledger.Entry, error) {
	f.posted++
	return ledger.Entry{ID: "tb-1", TenantID: tenantID, Reference: reference}, nil
}

// TestAdaptTB proves the ctx bridge forwards writes and keeps nil nil
// (so ResolveBackend keeps rejecting a missing engine fail-closed).
func TestAdaptTB(t *testing.T) {
	if got := AdaptTB(nil); got != nil {
		t.Fatalf("nil must stay nil, got %T", got)
	}
	f := &ctxFake{}
	var tb TBEngine = AdaptTB(f)
	if err := tb.OpenAccount(ledger.Account{ID: "a1", TenantID: "t1"}); err != nil {
		t.Fatalf("open: %v", err)
	}
	e, err := tb.Post("t1", "m", "ref:1", nil)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if e.ID != "tb-1" || e.Reference != "ref:1" {
		t.Fatalf("entry: %+v", e)
	}
	if f.opened != 1 || f.posted != 1 {
		t.Fatalf("forwarding: opened=%d posted=%d", f.opened, f.posted)
	}
}
