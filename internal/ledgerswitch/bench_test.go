package ledgerswitch

import (
	"fmt"
	"testing"

	"github.com/munisp/pfaengine/internal/ledger"
)

// benchDual returns a DualBackend (reference-engine primary + shadow)
// preloaded with n mirrored entries — the dual-write hot-path fixture.
func benchDual(b *testing.B, preload int) *DualBackend {
	b.Helper()
	primary := ledger.New()
	shadow := ledger.New()
	for _, eng := range []*ledger.Ledger{primary, shadow} {
		for _, a := range []ledger.Account{
			{ID: "custody-cash", TenantID: "t1", Name: "Custodian Cash", Type: ledger.Asset, Currency: "NGN"},
			{ID: "member-rsa:m1", TenantID: "t1", Name: "RSA Liability", Type: ledger.Liability, Currency: "NGN"},
		} {
			if err := eng.OpenAccount(a); err != nil {
				b.Fatal(err)
			}
		}
	}
	be := NewDualBackend(ModeTigerBeetle, primary, shadow)
	for i := 0; i < preload; i++ {
		if _, err := be.Post("t1", "preload", fmt.Sprintf("PRE-%d", i), contribPostings()); err != nil {
			b.Fatal(err)
		}
	}
	return be
}

// BenchmarkDualPost measures the dual-write Post at two journal depths.
// The shadow mirror dedupes by reference; the benchmark uses fresh refs,
// so any O(journal) cost in the dedupe path shows up as scaling.
func BenchmarkDualPost(b *testing.B) {
	for _, preload := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("preload-%d", preload), func(b *testing.B) {
			be := benchDual(b, preload)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := be.Post("t1", "bench", fmt.Sprintf("BENCH-%d", i), contribPostings()); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
