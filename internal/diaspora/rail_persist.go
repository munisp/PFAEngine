package diaspora

// rail_persist.go — Wave 33 Track 4: durable write-through + boot restore
// for the remittance rail (house AttachRepo/Restore pattern, ispo-style).
//
// The engine keeps its fast in-memory maps and writes through to the
// RailRepo on every mutation; a repo failure is reported via OnError and
// never fails the hot path (the ledger journal is the money authority —
// the deterministic ledger_ref is the replay anchor). Restore rehydrates
// per tenant with DB-wins-per-row semantics. FX quotes are deliberately
// ephemeral (15-minute validity) and never persisted.

import (
	"context"
	"strconv"
)

// RailRepo is the durable store contract (db/migrations/0047_diaspora.sql;
// the Postgres implementation is internal/store.DiasporaRepo). All
// methods are ctx-first; a nil concrete repo is a safe no-op (platform
// nil-safe repo convention).
type RailRepo interface {
	// SaveSponsor upserts one sponsor keyed (tenant, id); only the status
	// columns are mutable (the migration's guard trigger enforces it).
	SaveSponsor(ctx context.Context, s Sponsor) error
	// LoadSponsors lists a tenant's sponsors for boot restore.
	LoadSponsors(ctx context.Context, tenantID string) ([]Sponsor, error)
	// SaveLink upserts one consent link keyed (tenant, id).
	SaveLink(ctx context.Context, l Link) error
	// LoadLinks lists a tenant's links for boot restore.
	LoadLinks(ctx context.Context, tenantID string) ([]Link, error)
	// SaveRemittance upserts one remittance keyed (tenant, id); money
	// columns are frozen by trigger — only status/settled bookkeeping
	// changes.
	SaveRemittance(ctx context.Context, rem Remittance) error
	// LoadRemittances lists a tenant's remittances for boot restore.
	LoadRemittances(ctx context.Context, tenantID string) ([]Remittance, error)
	// SaveSchedule upserts one schedule keyed (tenant, id).
	SaveSchedule(ctx context.Context, sc Schedule) error
	// LoadSchedules lists a tenant's schedules for boot restore.
	LoadSchedules(ctx context.Context, tenantID string) ([]Schedule, error)
}

func (r *Rail) repoSnapshot() RailRepo {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.repo
}

// writeThrough* persist one row best-effort in the house persist.OnError
// style: a repo failure is reported, never fatal to the hot path. A nil
// repo is a no-op.
func (r *Rail) writeThroughSponsor(s Sponsor) {
	if repo := r.repoSnapshot(); repo != nil {
		if err := repo.SaveSponsor(context.Background(), s); err != nil {
			OnError(err)
		}
	}
}

func (r *Rail) writeThroughLink(l Link) {
	if repo := r.repoSnapshot(); repo != nil {
		if err := repo.SaveLink(context.Background(), l); err != nil {
			OnError(err)
		}
	}
}

func (r *Rail) writeThroughRemittance(rem Remittance) {
	if repo := r.repoSnapshot(); repo != nil {
		if err := repo.SaveRemittance(context.Background(), rem); err != nil {
			OnError(err)
		}
	}
}

func (r *Rail) writeThroughSchedule(sc Schedule) {
	if repo := r.repoSnapshot(); repo != nil {
		if err := repo.SaveSchedule(context.Background(), sc); err != nil {
			OnError(err)
		}
	}
}

// bumpRailSeq advances the per-tenant id counter past a restored id's
// numeric suffix so post-restore ids never collide.
func bumpRailSeq(seq map[string]int, tenant, id string) {
	i := len(id)
	for i > 0 && id[i-1] >= '0' && id[i-1] <= '9' {
		i--
	}
	if i == len(id) {
		return
	}
	if n, err := strconv.Atoi(id[i:]); err == nil && n > seq[tenant] {
		seq[tenant] = n
	}
}

// Restore rehydrates the tenant's sponsors, links, remittances and
// schedules from the durable repo with DB-wins-per-row semantics: rows
// the DB holds replace any in-memory entry under the same key (including
// transitions written by another replica), while in-memory entries the
// DB does not know are kept untouched. Idempotent per tenant; a nil repo
// is a no-op.
func (r *Rail) Restore(ctx context.Context, tenant string) error {
	repo := r.repoSnapshot()
	if repo == nil {
		return nil
	}
	sponsors, err := repo.LoadSponsors(ctx, tenant)
	if err != nil {
		return err
	}
	links, err := repo.LoadLinks(ctx, tenant)
	if err != nil {
		return err
	}
	rems, err := repo.LoadRemittances(ctx, tenant)
	if err != nil {
		return err
	}
	schedules, err := repo.LoadSchedules(ctx, tenant)
	if err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sponsors[tenant] == nil {
		r.sponsors[tenant] = map[string]Sponsor{}
	}
	for _, s := range sponsors {
		r.sponsors[tenant][s.ID] = s
		bumpRailSeq(r.seq, tenant, s.ID)
	}
	if r.links[tenant] == nil {
		r.links[tenant] = map[string]Link{}
	}
	for _, l := range links {
		r.links[tenant][l.ID] = l
		bumpRailSeq(r.seq, tenant, l.ID)
	}
	if r.remittances[tenant] == nil {
		r.remittances[tenant] = map[string]Remittance{}
	}
	for _, rem := range rems {
		r.remittances[tenant][rem.ID] = rem
		bumpRailSeq(r.seq, tenant, rem.ID)
	}
	if r.schedules[tenant] == nil {
		r.schedules[tenant] = map[string]Schedule{}
	}
	for _, sc := range schedules {
		sc.NextRun = dayOfUTC(sc.NextRun)
		r.schedules[tenant][sc.ID] = sc
		bumpRailSeq(r.seq, tenant, sc.ID)
	}
	r.restored[tenant] = true
	return nil
}

// Restored reports whether Restore has run for the tenant (lazy
// per-tenant rehydration in the services).
func (r *Rail) Restored(tenant string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.restored[tenant]
}
