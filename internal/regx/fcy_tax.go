package regx

// fcy_tax.go — Wave 8 additive tax hook: the PenCom FCY Guidelines
// (Sep 2025) early-withdrawal tax for Fund VII USD accounts. A withdrawal
// within 5 years of the first contribution attracts tax on income, which
// the PFC deducts and remits within 21 days.
//
// The guideline does not gazette a numeric rate; the flat rate below is a
// documented placeholder and is policy-configurable via the
// FCY_EARLY_WITHDRAWAL_TAX_RATE_MILLE environment variable (permille of
// the withdrawal amount, e.g. "100" = 10%). The engine treats a
// non-positive rate as disabling the tax.

import (
	"os"
	"strconv"
	"strings"
)

// DefaultFCYEarlyWithdrawalTaxMille is the placeholder flat early-
// withdrawal tax rate (100 permille = 10%) applied when
// FCY_EARLY_WITHDRAWAL_TAX_RATE_MILLE is unset. PLACEHOLDER — confirm the
// gazetted rate with PenCom before production reliance.
const DefaultFCYEarlyWithdrawalTaxMille int64 = 100

// FCYEarlyWithdrawalTaxMille resolves the effective early-withdrawal tax
// rate in permille: FCY_EARLY_WITHDRAWAL_TAX_RATE_MILLE when set to a
// valid non-negative integer, else the default placeholder.
func FCYEarlyWithdrawalTaxMille() int64 {
	if v := strings.TrimSpace(os.Getenv("FCY_EARLY_WITHDRAWAL_TAX_RATE_MILLE")); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			return n
		}
	}
	return DefaultFCYEarlyWithdrawalTaxMille
}
