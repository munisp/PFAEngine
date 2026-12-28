package main

import (
	"context"
	"encoding/json"
	"log"
	"strconv"
	"strings"

	"github.com/munisp/pfaengine/internal/persist"
	"github.com/munisp/pfaengine/internal/store"
)

// Employers are kept as snapshots so a restart does not lose them (the
// onboarding cases, certificates and group-life policies already persist).
const employerKind = "employer.record"

var empSink persist.Sink

type employerSnap struct {
	Employer Employer `json:"employer"`
	CaseID   string   `json:"case_id"`
}

// saveEmployer writes one employer through to the snapshot store (no-op in
// memory-only mode). Call it without holding mu.
func saveEmployer(id string) {
	if empSink == nil {
		return
	}
	mu.Lock()
	e, ok := employers[id]
	var snap employerSnap
	if ok {
		snap = employerSnap{Employer: *e, CaseID: caseByEmployer[id]}
	}
	mu.Unlock()
	if ok {
		persist.Save(empSink, employerKind, snap.Employer.TenantID, id, snap)
	}
}

// restoreEmployers loads the saved employers for each tenant before the
// server accepts traffic, and moves the id counter past them.
func restoreEmployers(repo *store.SnapshotRepo, tenants string) {
	for _, t := range strings.Split(tenants, ",") {
		if t = strings.TrimSpace(t); t == "" {
			continue
		}
		snaps, err := repo.LoadSnapshots(context.Background(), t)
		if err != nil {
			log.Printf("employer-portal: employer restore %s: %v", t, err)
			continue
		}
		n := 0
		mu.Lock()
		for _, s := range persist.OfKind(snaps, employerKind) {
			var es employerSnap
			if err := json.Unmarshal(s.Payload, &es); err != nil || es.Employer.ID == "" {
				continue
			}
			e := es.Employer
			employers[e.ID] = &e
			if es.CaseID != "" {
				caseByEmployer[e.ID] = es.CaseID
			}
			if k, err := strconv.Atoi(strings.TrimPrefix(e.ID, "emp-")); err == nil && k > seq {
				seq = k
			}
			n++
		}
		mu.Unlock()
		log.Printf("employer-portal: restored %d employers for %s", n, t)
	}
}
