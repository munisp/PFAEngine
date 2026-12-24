package store

// Regression for the e2e.sh deterministic failure: cmd/member-svc only
// constructs the CaseRepo when DATABASE_URL is set, but casemgmt.New(repo)
// is always called and the engine's typed-nil repo passes its nil check.
// A contribution upload that raises a recon exception then called
// (*CaseRepo).Save on a nil *DB and panicked (502 EOF). Every CaseRepo
// method must be nil-receiver / nil-*DB safe (snapshot_repo.go pattern).

import (
	"context"
	"errors"
	"testing"

	"github.com/munisp/pfaengine/internal/casemgmt"
	"github.com/munisp/pfaengine/internal/crm"
)

func TestCaseRepoNilReceiverSafe(t *testing.T) {
	repos := map[string]*CaseRepo{
		"nil receiver": nil,
		"nil *DB":      NewCaseRepo(nil),
	}
	for name, r := range repos {
		// Writes must return the sentinel error, not panic.
		if err := r.Save(casemgmt.Case{ID: "c-1", TenantID: "t1"}); !errors.Is(err, ErrNoDB) {
			t.Fatalf("%s: Save = %v, want ErrNoDB", name, err)
		}
		if err := r.SaveInteraction(context.Background(), crm.Interaction{ID: "ix-1", TenantID: "t1"}); !errors.Is(err, ErrNoDB) {
			t.Fatalf("%s: SaveInteraction = %v, want ErrNoDB", name, err)
		}
		if err := r.SaveCampaign(context.Background(), crm.Campaign{ID: "cp-1", TenantID: "t1"}); !errors.Is(err, ErrNoDB) {
			t.Fatalf("%s: SaveCampaign = %v, want ErrNoDB", name, err)
		}
		// Reads must return empty results and no error, not panic.
		cases, err := r.Cases(context.Background(), "t1")
		if err != nil || len(cases) != 0 {
			t.Fatalf("%s: Cases = %v, %v; want empty, nil", name, cases, err)
		}
	}
}
