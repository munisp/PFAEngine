package member

// Wave 6 (NFR-10 durability): write-through persistence and boot
// rehydration for the member registry. The registry keeps its fast
// in-memory maps; every mutation writes through to the attached Repo
// (Postgres: internal/store.MemberRepo against the canonical person /
// rsa_account / nominee tables; Wave 7 added rsa_employment for the
// employment history) and, on boot, Restore loads the durable rows back.
// The store package imports member, never vice versa — the Repo contract
// is defined here and implemented there.
//
// Durability semantics:
//   - best-effort write-through: a persistence failure never breaks the
//     hot path; it is reported via persist.OnError (wired to the service
//     logger in main.go).
//   - DB wins: Restore treats Postgres as the durable authority. Tenant
//     state present in memory but absent from the database is dropped;
//     rows present in the database overwrite same-ID memory entries.
//   - Restore never publishes events (no rsa.pin.issued replays).

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/munisp/pfaengine/internal/persist"
)

// Repo is the member-registry durability contract. Implementations must
// be nil-receiver safe: a nil *store.MemberRepo (in-memory mode) is a
// no-op. All methods are tenant-scoped.
type Repo interface {
	// SavePerson upserts one person (id + tenant), including the SCM-03
	// lifecycle category.
	SavePerson(ctx context.Context, p Person) error
	// SaveRSA upserts one RSA (id + tenant), including PIN, PIN status,
	// PIN failure reason and contribution rate.
	SaveRSA(ctx context.Context, rsa RSA) error
	// SaveNominee upserts one nominee row for an RSA.
	SaveNominee(ctx context.Context, tenantID, rsaID string, n Nominee) error
	// SaveEmployment upserts one employment-history row for an RSA. The
	// record carries its registry-assigned ID (AddEmployment), so re-saves
	// (e.g. end-dating the current employment on an employer change) are
	// idempotent upserts.
	SaveEmployment(ctx context.Context, tenantID, rsaID string, e Employment) error
	// LoadPersons lists a tenant's persons (boot rehydration).
	LoadPersons(ctx context.Context, tenantID string) ([]Person, error)
	// LoadRSAs lists a tenant's RSAs (without nominees — those come from
	// LoadNominees).
	LoadRSAs(ctx context.Context, tenantID string) ([]RSA, error)
	// LoadNominees lists a tenant's nominee rows with their RSA IDs.
	LoadNominees(ctx context.Context, tenantID string) ([]NomineeRecord, error)
	// LoadEmployments lists a tenant's employment rows with their RSA IDs,
	// ordered by from_date so the rehydrated history is chronological.
	LoadEmployments(ctx context.Context, tenantID string) ([]EmploymentRecord, error)
}

// NomineeRecord is a durable nominee row plus the RSA it belongs to.
type NomineeRecord struct {
	RSAID   string  `json:"rsa_id"`
	Nominee Nominee `json:"nominee"`
}

// EmploymentRecord is a durable employment row plus the RSA it belongs to.
type EmploymentRecord struct {
	RSAID      string     `json:"rsa_id"`
	Employment Employment `json:"employment"`
}

// SetRepo attaches the write-through repository (nil-safe: persistence
// becomes a no-op, keeping the registry purely in-memory).
func (r *Registry) SetRepo(repo Repo) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.repo = repo
}

// savePerson write-through: snapshots the repo under the lock and persists
// a copy outside it. Failures are reported, never fatal (best-effort).
func (r *Registry) savePerson(p Person) {
	if r == nil {
		return
	}
	r.mu.Lock()
	repo := r.repo
	r.mu.Unlock()
	if repo == nil {
		return
	}
	if err := repo.SavePerson(context.Background(), p); err != nil {
		persist.OnError(fmt.Errorf("member: save person %s: %w", p.ID, err))
	}
}

// saveRSA write-through; same semantics as savePerson.
func (r *Registry) saveRSA(rsa RSA) {
	if r == nil {
		return
	}
	r.mu.Lock()
	repo := r.repo
	r.mu.Unlock()
	if repo == nil {
		return
	}
	if err := repo.SaveRSA(context.Background(), rsa); err != nil {
		persist.OnError(fmt.Errorf("member: save rsa %s: %w", rsa.ID, err))
	}
}

// saveNominee write-through; same semantics as savePerson.
func (r *Registry) saveNominee(tenantID, rsaID string, n Nominee) {
	if r == nil {
		return
	}
	r.mu.Lock()
	repo := r.repo
	r.mu.Unlock()
	if repo == nil {
		return
	}
	if err := repo.SaveNominee(context.Background(), tenantID, rsaID, n); err != nil {
		persist.OnError(fmt.Errorf("member: save nominee %s: %w", n.ID, err))
	}
}

// saveEmployment write-through; same semantics as savePerson.
func (r *Registry) saveEmployment(tenantID, rsaID string, e Employment) {
	if r == nil {
		return
	}
	r.mu.Lock()
	repo := r.repo
	r.mu.Unlock()
	if repo == nil {
		return
	}
	if err := repo.SaveEmployment(context.Background(), tenantID, rsaID, e); err != nil {
		persist.OnError(fmt.Errorf("member: save employment %s: %w", e.ID, err))
	}
}

// Restore rehydrates the tenant's registry state from the attached repo
// (boot path). Idempotent and safe to re-run: the database is the durable
// authority, so the tenant's in-memory persons/RSAs are first dropped,
// then rebuilt from the durable rows; the byPIN index is rebuilt from
// ISSUED RSAs and the ID sequence is bumped past every restored numeric
// suffix so post-restore IDs cannot collide. Other tenants' in-memory
// state is untouched. No events are published. A nil registry or nil repo
// is a no-op (in-memory mode).
func (r *Registry) Restore(ctx context.Context, tenantID string) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	repo := r.repo
	r.mu.Unlock()
	if repo == nil {
		return nil
	}
	persons, err := repo.LoadPersons(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("member: restore persons: %w", err)
	}
	rsas, err := repo.LoadRSAs(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("member: restore rsas: %w", err)
	}
	noms, err := repo.LoadNominees(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("member: restore nominees: %w", err)
	}
	emps, err := repo.LoadEmployments(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("member: restore employments: %w", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	// DB wins: drop the tenant's volatile state, then rebuild from rows.
	for id, p := range r.persons {
		if p.TenantID == tenantID {
			delete(r.persons, id)
		}
	}
	for id, rsa := range r.rsas {
		if rsa.TenantID == tenantID {
			delete(r.rsas, id)
		}
	}
	maxSuffix := 0
	for i := range persons {
		p := persons[i]
		r.persons[p.ID] = &p
		if n := idSuffix(p.ID); n > maxSuffix {
			maxSuffix = n
		}
	}
	for i := range rsas {
		rsa := rsas[i]
		// Nominees and employment history live in their own tables; they
		// are merged from LoadNominees / LoadEmployments below.
		rsa.Nominees = nil
		rsa.Employment = nil
		r.rsas[rsa.ID] = &rsa
		if n := idSuffix(rsa.ID); n > maxSuffix {
			maxSuffix = n
		}
	}
	for _, rec := range noms {
		rsa, ok := r.rsas[rec.RSAID]
		if !ok {
			persist.OnError(fmt.Errorf("member: restore: nominee %s references unknown rsa %s", rec.Nominee.ID, rec.RSAID))
			continue
		}
		rsa.Nominees = append(rsa.Nominees, rec.Nominee)
		if n := idSuffix(rec.Nominee.ID); n > maxSuffix {
			maxSuffix = n
		}
	}
	for _, rec := range emps {
		rsa, ok := r.rsas[rec.RSAID]
		if !ok {
			persist.OnError(fmt.Errorf("member: restore: employment %s references unknown rsa %s", rec.Employment.ID, rec.RSAID))
			continue
		}
		rsa.Employment = append(rsa.Employment, rec.Employment)
		if n := idSuffix(rec.Employment.ID); n > maxSuffix {
			maxSuffix = n
		}
	}
	// Rebuild the PIN index for the whole registry: ISSUED PINs resolve
	// live; MERGED duplicates (Wave 14) keep their PIN RESERVED in the
	// index so AckPIN never recycles a retired PenCom PIN, while
	// RSAByPIN still skips them (status guard) exactly as before the
	// restart.
	r.byPIN = make(map[string]string, len(r.rsas))
	for id, rsa := range r.rsas {
		if rsa.PIN == "" || (rsa.PINStatus != PINIssued && rsa.Status != StatusMerged) {
			continue
		}
		if owner, taken := r.byPIN[rsa.PIN]; taken && owner != id {
			// Cannot happen with the UNIQUE pin constraint; never silent.
			persist.OnError(fmt.Errorf("member: restore: duplicate pin on rsas %s and %s", owner, id))
			continue
		}
		r.byPIN[rsa.PIN] = id
	}
	if maxSuffix > r.seq {
		r.seq = maxSuffix
	}
	return nil
}

// idSuffix extracts the numeric suffix of a generated ID ("prs-12" -> 12).
// Non-conforming IDs contribute 0.
func idSuffix(id string) int {
	i := strings.LastIndexByte(id, '-')
	if i < 0 || i == len(id)-1 {
		return 0
	}
	n, err := strconv.Atoi(id[i+1:])
	if err != nil {
		return 0
	}
	return n
}
