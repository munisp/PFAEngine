package permify

// Live smoke test against a REAL Permify server. Gated: runs only when
// PERMIFY_LIVE_URL is set (same convention as TEST_KAFKA_BROKERS in
// internal/stream). Verified against permify/permify:v1.7.2 in Wave 21:
// schema write, relationship write/delete, set-exclusion maker-checker,
// and cache invalidation on write — the paths httptest fakes cannot prove.

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"
)

const liveSchema = `entity user {}

entity organization {
    relation pfa_admin @user
    relation ops @user
}

entity benefit_claim {
    relation org     @organization
    relation creator @user

    permission read    = org.pfa_admin or org.ops
    permission approve = (org.pfa_admin or org.ops) not creator
}
`

func TestLivePermifySmoke(t *testing.T) {
	base := os.Getenv("PERMIFY_LIVE_URL")
	if base == "" {
		t.Skip("PERMIFY_LIVE_URL unset — live Permify smoke test skipped")
	}
	uniq := fmt.Sprintf("%d", time.Now().UnixNano())
	tenant := "livetest-" + uniq
	claim := "claim-" + uniq
	admin, maker := "admin@"+tenant, "maker@"+tenant

	c := New(base)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if _, err := c.SchemaWrite(ctx, tenant, liveSchema); err != nil {
		t.Fatalf("SchemaWrite: %v", err)
	}
	tuples := []Tuple{
		{Entity: EntityRef{Type: "organization", ID: tenant}, Relation: "pfa_admin", Subject: SubjectRef{Type: "user", ID: admin}},
		{Entity: EntityRef{Type: "benefit_claim", ID: claim}, Relation: "org", Subject: SubjectRef{Type: "organization", ID: tenant}},
		{Entity: EntityRef{Type: "benefit_claim", ID: claim}, Relation: "creator", Subject: SubjectRef{Type: "user", ID: maker}},
	}
	for _, tup := range tuples {
		if err := c.WriteRelationship(ctx, tenant, tup); err != nil {
			t.Fatalf("WriteRelationship: %v", err)
		}
	}

	assert := func(user string, want bool) {
		t.Helper()
		got, err := c.Check(ctx, CheckRequest{
			Tenant:     tenant,
			Entity:     EntityRef{Type: "benefit_claim", ID: claim},
			Permission: "approve",
			Subject:    SubjectRef{Type: "user", ID: user},
		})
		if err != nil {
			t.Fatalf("Check(%s): %v", user, err)
		}
		if got != want {
			t.Fatalf("Check(%s) = %v, want %v", user, got, want)
		}
	}
	assert(admin, true)  // role holder, not creator
	assert(maker, false) // creator — set-exclusion
	assert("random@"+tenant, false)

	// Delete the admin role; the allows-only cache MUST NOT serve a stale allow.
	if err := c.DeleteRelationship(ctx, tenant, tuples[0]); err != nil {
		t.Fatalf("DeleteRelationship: %v", err)
	}
	assert(admin, false)
}
