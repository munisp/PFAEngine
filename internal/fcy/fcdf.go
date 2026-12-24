package fcy

// fcdf.go — FCDF (Foreign Currency Dollar Fund) investment-limits
// validator per the PenCom FCY Guidelines (Sep 2025). Implemented inside
// internal/fcy (not internal/investment, which is owned separately):
// the validator is a compact, pure rule set over the FCDF book so the
// Fund VII compliance gate can be checked without coupling to the naira
// investment engine.
//
// Rules enforced:
//   - FCDF investments may not exceed 20% of the global fund (by value).
//   - Every holding must carry a credit rating at or above the BBB floor
//     (investment grade); anything below is a violation.
//   - Any naira-denominated (NGN) holding must be hedged back to USD —
//     the hedging gate.

import "fmt"

// FCDFGlobalLimitPct caps FCDF investments at this share of the global
// fund value (PenCom FCY Guidelines, Sep 2025).
const FCDFGlobalLimitPct = 20

// FCDFRatingFloor is the minimum acceptable credit rating (BBB, the
// lowest investment grade).
const FCDFRatingFloor = "BBB"

// ratingRank orders credit ratings best-to-worst; unknown ratings rank 0
// and always fail the floor. Investment grade is AAA..BBB (rank >= 3).
var ratingRank = map[string]int{
	"AAA": 7, "AA+": 6, "AA": 6, "AA-": 6,
	"A+": 5, "A": 5, "A-": 5,
	"BBB+": 4, "BBB": 4, "BBB-": 4,
	"BB+": 3, "BB": 3, "BB-": 3,
	"B+": 2, "B": 2, "B-": 2,
	"CCC": 1, "CC": 1, "C": 1, "D": 1,
}

const fcdfFloorRank = 4 // BBB- and above

// FCDFHolding is one FCDF investment position (integer USD cents).
type FCDFHolding struct {
	Ref         string `json:"ref"`          // instrument/position reference
	AmountCents Cents  `json:"amount_cents"` // position value in USD cents
	Rating      string `json:"rating"`       // S&P-style credit rating
	Currency    string `json:"currency"`     // denomination, e.g. USD | NGN
	Hedged      bool   `json:"hedged"`       // naira position hedged back to USD
}

// FCDFViolation is one breached FCDF investment rule.
type FCDFViolation struct {
	Rule    string `json:"rule"`    // GLOBAL_LIMIT | RATING_FLOOR | HEDGING_GATE
	Ref     string `json:"ref"`     // holding ref (empty for book-level rules)
	Message string `json:"message"` // human-readable detail
}

// ValidateFCDF checks the FCDF book against the PenCom limits and returns
// every violation (empty slice = compliant). globalFundCents is the total
// global fund value in USD cents; investedCents is the total FCDF book
// (callers may pass the sum of holdings — the book-level limit uses
// investedCents, holding-level rules check each position independently).
func ValidateFCDF(globalFundCents, investedCents Cents, holdings []FCDFHolding) []FCDFViolation {
	var violations []FCDFViolation
	if globalFundCents <= 0 {
		if investedCents > 0 {
			violations = append(violations, FCDFViolation{
				Rule:    "GLOBAL_LIMIT",
				Message: "FCDF invested with no global fund value",
			})
		}
	} else if Cents(int64(globalFundCents)*FCDFGlobalLimitPct/100) < investedCents {
		violations = append(violations, FCDFViolation{
			Rule: "GLOBAL_LIMIT",
			Message: fmt.Sprintf("FCDF invested %d cents exceeds %d%% global fund limit (%d of %d cents)",
				investedCents, FCDFGlobalLimitPct,
				Cents(int64(globalFundCents)*FCDFGlobalLimitPct/100), globalFundCents),
		})
	}
	for _, h := range holdings {
		if ratingRank[h.Rating] < fcdfFloorRank {
			violations = append(violations, FCDFViolation{
				Rule: "RATING_FLOOR",
				Ref:  h.Ref,
				Message: fmt.Sprintf("holding rating %q is below the %s investment-grade floor",
					h.Rating, FCDFRatingFloor),
			})
		}
		if h.Currency == "NGN" && !h.Hedged {
			violations = append(violations, FCDFViolation{
				Rule:    "HEDGING_GATE",
				Ref:     h.Ref,
				Message: "naira-denominated holding must be hedged back to USD",
			})
		}
	}
	return violations
}
