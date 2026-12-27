package main

// kyctrig.go — Wave 30 (Track B): employer.registered trigger wiring for
// the KYC/KYB event-trigger framework (internal/kyctrig,
// docs/KYC-EVENTS.md). Employer registration (POST /v1/employers)
// automatically opens a KYB business review (registry entry → review
// queue): the trigger engine drives internal/kyb, whose risk rules route
// every registration (no directors/UBOs/docs known yet) to MANUAL_REVIEW
// with a casemgmt KYC_REVIEW case — the compliance review queue.
//
// Persistence mirrors the Wave-12 self-contained pattern: a dedicated
// store.Open pool feeds the snapshot repo (kyctrig.trigger records +
// kyb.business reviews) and the casemgmt case write-through, restored
// DB-wins per tenant on boot. The KYB engine runs with ID prefix "kbp-"
// so its businesses can never collide with member-svc's "kb-" sequence
// in the shared state_snapshot table.

import (
	"context"
	"log"
	"strings"
	"sync"

	"github.com/munisp/pfaengine/internal/aml"
	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/casemgmt"
	"github.com/munisp/pfaengine/internal/kyb"
	"github.com/munisp/pfaengine/internal/kyctrig"
	"github.com/munisp/pfaengine/internal/store"
)

var (
	trigMu sync.Mutex
	trig   *kyctrig.Engine // nil when unwired (tests that skip wireKYCTrig)
)

// wireKYCTrig builds the trigger stack and attaches persistence when
// DATABASE_URL is set (Wave-12 self-contained pool pattern). Called from
// main before serving; idempotent for tests.
func wireKYCTrig() {
	a := aml.NewService()
	var caseRepo casemgmt.Repo
	var snap *store.SnapshotRepo
	if dsn := appx.Env("DATABASE_URL", ""); dsn != "" {
		db, err := store.Open(context.Background(), dsn)
		if err != nil {
			log.Fatalf("employer-portal: DATABASE_URL set but kyctrig store.Open failed: %v", err)
		}
		snap = store.NewSnapshotRepo(db)
		caseRepo = store.NewCaseRepo(db)
		log.Printf("employer-portal: kyctrig triggers + KYB reviews persist to Postgres (state_snapshot, case_record)")
	} else {
		log.Printf("employer-portal: DATABASE_URL unset — kyctrig triggers are in-memory only")
	}
	cases := casemgmt.New(caseRepo)
	kb := kyb.New(a, cases)
	kb.SetIDPrefix("kbp-")
	eng := kyctrig.New(nil, kb, cases, a)
	if snap != nil {
		eng.AttachSink(snap)
		kb.AttachSink(snap)
		for _, t := range strings.Split(appx.Env("CASEMGMT_TENANTS", appx.Env("DEFAULT_TENANT", "demo")), ",") {
			if t = strings.TrimSpace(t); t == "" {
				continue
			}
			snaps, err := snap.LoadSnapshots(context.Background(), t)
			if err != nil {
				log.Printf("employer-portal: kyctrig snapshot load %s: %v", t, err)
				continue
			}
			if err := eng.Restore(snaps); err != nil {
				log.Printf("employer-portal: kyctrig restore %s: %v", t, err)
			}
			if err := kb.Restore(snaps); err != nil {
				log.Printf("employer-portal: kyb restore %s: %v", t, err)
			}
		}
	}
	trigMu.Lock()
	trig = eng
	trigMu.Unlock()
}

// triggerEmployerRegistered fires employer.registered: open the KYB
// business review for the new employer. Best-effort and idempotent — the
// trigger dedup key pins (tenant, employer), so a retried registration
// never double-opens, and a trigger failure never fails registration.
func triggerEmployerRegistered(tenant string, e Employer) {
	trigMu.Lock()
	eng := trig
	trigMu.Unlock()
	if eng == nil {
		return
	}
	if _, err := eng.Process(kyctrig.Event{
		Type: kyctrig.EventEmployerRegistered, TenantID: tenant,
		SubjectKind: "EMPLOYER", SubjectID: e.ID,
		Name: e.Name, RCNumber: e.RCNumber,
	}); err != nil {
		log.Printf("employer-portal: kyctrig employer.registered %s: %v", e.ID, err)
	}
}
