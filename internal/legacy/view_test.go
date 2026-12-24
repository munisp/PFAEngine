package legacy

import (
	"testing"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

func TestViewStore(t *testing.T) {
	s := NewViewStore()
	if got := s.Entitlements("m1"); len(got) != 0 {
		t.Fatalf("empty store returned %d entitlements", len(got))
	}
	s.Put(Entitlement{MemberID: "m1", Scheme: AES, Amount: money.NGN(250000), Note: "AES balance confirmed"})
	s.Put(Entitlement{MemberID: "m1", Scheme: CPFA, Amount: money.NGN(80000), Note: "CPFA transfer value"})
	s.Put(Entitlement{MemberID: "m2", Scheme: ABS, Amount: money.NGN(5000)})

	got := s.Entitlements("m1")
	if len(got) != 2 || got[0].Scheme != AES || got[1].Scheme != CPFA {
		t.Fatalf("entitlements = %+v", got)
	}
	// Returned slice is a copy — mutating it must not corrupt the store.
	got[0].Amount = 0
	if s.Entitlements("m1")[0].Amount != money.NGN(250000) {
		t.Fatal("store mutated through returned slice")
	}

	c1, err := NewNSITFCredit("m1", money.NGN(12000), time.Date(2004, 5, 31, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	c2, _ := NewNSITFCredit("m1", money.NGN(3000), time.Date(2003, 12, 31, 0, 0, 0, 0, time.UTC))
	s.CreditNSITF(c1)
	s.CreditNSITF(c2)
	if total := s.NSITFTotal("m1"); total != money.NGN(15000) {
		t.Fatalf("nsitf total = %s, want ₦15,000", total.Naira())
	}
	if total := s.NSITFTotal("nobody"); total != 0 {
		t.Fatalf("nsitf total = %d, want 0", total)
	}
}
