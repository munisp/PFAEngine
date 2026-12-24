package regx

import "testing"

func TestFCYEarlyWithdrawalTaxMille(t *testing.T) {
	t.Setenv("FCY_EARLY_WITHDRAWAL_TAX_RATE_MILLE", "")
	if got := FCYEarlyWithdrawalTaxMille(); got != DefaultFCYEarlyWithdrawalTaxMille {
		t.Fatalf("default: %d", got)
	}
	t.Setenv("FCY_EARLY_WITHDRAWAL_TAX_RATE_MILLE", "75")
	if got := FCYEarlyWithdrawalTaxMille(); got != 75 {
		t.Fatalf("env override: %d", got)
	}
	// Zero is a valid override (disables the tax).
	t.Setenv("FCY_EARLY_WITHDRAWAL_TAX_RATE_MILLE", "0")
	if got := FCYEarlyWithdrawalTaxMille(); got != 0 {
		t.Fatalf("zero override: %d", got)
	}
	// Invalid / negative values fall back to the default.
	t.Setenv("FCY_EARLY_WITHDRAWAL_TAX_RATE_MILLE", "abc")
	if got := FCYEarlyWithdrawalTaxMille(); got != DefaultFCYEarlyWithdrawalTaxMille {
		t.Fatalf("invalid fallback: %d", got)
	}
	t.Setenv("FCY_EARLY_WITHDRAWAL_TAX_RATE_MILLE", "-5")
	if got := FCYEarlyWithdrawalTaxMille(); got != DefaultFCYEarlyWithdrawalTaxMille {
		t.Fatalf("negative fallback: %d", got)
	}
}
