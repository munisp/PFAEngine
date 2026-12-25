package agents

// bundle.go — Wave 13 Track G (C5): APA insurance bundling. The first
// licensed Accredited Pension Agent (Awabah) sells a ~NGN 3,000/month
// pension plus partner insurance bundles (health / accident / life) at the
// point of enrolment. This file additively extends the KPI activity layer:
// an activity may carry a Bundle attachment (partner product code + the
// premium share in kobo), and the KPI assessment reports the period's
// bundle mix ({code: {count, premium_kobo}}) so PenCom and the PFA can see
// how much of an agent's mobilisation is bundled insurance.
//
// The bundle attachment is activity METADATA, not money movement: the
// premium share never feeds the KPI ladder, the mobilised-contribution
// base or the bonus — it is reported alongside them. The activity's
// amount_kobo stays the pension contribution amount (it is NOT reused for
// the premium).
//
// Durability: agent_activity has no metadata column and no migration is
// allowed this wave, so store.AgentRepo encodes the bundle into the ref
// column with a documented format (see internal/store/agent_repo.go,
// encodeActivityRef) and decodes it back on load — a restored activity is
// byte-identical to the recorded one.

import (
	"errors"
	"time"

	"github.com/munisp/pfaengine/internal/money"
)

// ErrBadBundle rejects a malformed bundle attachment: a premium without a
// product code, a negative premium, or a code outside the portable charset
// (the ref-encoded persistence format uses ':' and \x1f as separators, so
// codes are restricted to [A-Za-z0-9._-], max 64 chars).
var ErrBadBundle = errors.New("agents: invalid bundle (code charset [A-Za-z0-9._-] max 64, premium requires a code, premium >= 0)")

// BundleCodeMaxLen bounds the partner product code.
const BundleCodeMaxLen = 64

// Bundle is the insurance-bundle attachment on one activity: the partner
// product code (e.g. AWB-HEALTH, AWB-ACCIDENT, AWB-LIFE) and the premium
// share in kobo. A zero Bundle{} means no bundle.
type Bundle struct {
	Code        string     `json:"code,omitempty"`
	PremiumKobo money.Kobo `json:"premium_kobo,omitempty"`
}

// Validate enforces the bundle contract (see ErrBadBundle).
func (b Bundle) Validate() error {
	if b.Code == "" {
		if b.PremiumKobo != 0 {
			return ErrBadBundle
		}
		return nil
	}
	if b.PremiumKobo < 0 || len(b.Code) > BundleCodeMaxLen {
		return ErrBadBundle
	}
	for i := 0; i < len(b.Code); i++ {
		c := b.Code[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == '-' {
			continue
		}
		return ErrBadBundle
	}
	return nil
}

// BundleStat is the per-product aggregate reported in the assessment's
// bundle_mix: how many activities carried the product in the period and
// the total premium share.
type BundleStat struct {
	Count       int        `json:"count"`
	PremiumKobo money.Kobo `json:"premium_kobo"`
}

// RecordActivityWithBundle is RecordActivity with the Wave-13 bundle
// attachment: same validation, same idempotency-by-ref, same write-through
// persistence. The bundle is activity metadata — it never changes the KPI
// observation (amount_kobo stays the pension contribution).
func (e *Engine) RecordActivityWithBundle(tenantID, agentID, memberID string, kind ActivityKind, amount money.Kobo, ref string, bundle Bundle, at time.Time) (Activity, error) {
	if err := bundle.Validate(); err != nil {
		return Activity{}, err
	}
	return e.recordActivity(tenantID, agentID, memberID, kind, amount, ref, bundle, at)
}

// bundleMixLocked aggregates the agent's bundle attachments inside the
// half-open window [start, end): one BundleStat per product code.
// Callers hold e.mu.
func (e *Engine) bundleMixLocked(tenantID, agentID string, start, end time.Time) map[string]BundleStat {
	var mix map[string]BundleStat
	for _, a := range e.activities {
		if a.TenantID != tenantID || a.AgentID != agentID || a.BundleCode == "" ||
			a.At.Before(start) || !a.At.Before(end) {
			continue
		}
		if mix == nil {
			mix = map[string]BundleStat{}
		}
		st := mix[a.BundleCode]
		st.Count++
		st.PremiumKobo += a.BundlePremiumKobo
		mix[a.BundleCode] = st
	}
	return mix
}
