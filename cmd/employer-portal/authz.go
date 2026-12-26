package main

// Wave 21 (Permify completion): staff-authorization choke point for the
// employer-portal approval families — a minimal replication of the
// member-svc middleware (docs/PERMIFY.md). Passthrough unless PERMIFY_URL
// is set, so the default deployment and every existing test are
// byte-for-byte unchanged; shadow by default, enforce opt-in.
//
// IDENTITY CAVEAT: unlike member-svc/benefit, this service has no
// verified-claims chain (pre-existing gap — handlers trust the X-Actor
// staff identity header). The Permify subject therefore follows the
// service's existing identity convention via the dev-claims bridge; an
// anonymous request stays a passthrough. Do not read this as widening
// trust: enforce mode here gates on Permify graph membership of the
// SAME self-asserted identity the handlers already act on.

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/munisp/pfaengine/internal/appx"
	"github.com/munisp/pfaengine/internal/authn"
	"github.com/munisp/pfaengine/internal/permify"
)

// authzMiddleware mirrors cmd/member-svc's choke point: in shadow mode it
// logs divergences only; in enforce mode Permify's verdict is live with
// the class failure policy (reads fail open, approve/settle fail closed).
func authzMiddleware(authz permify.Authorizer, mode string, next http.Handler) http.Handler {
	if authz == nil || mode == "" || mode == permify.ModeInProcess {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		perm, ent, class, ok := permifyRoute(r.Method, r.URL.Path)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		claims := authn.ClaimsOf(r)
		if claims == nil {
			// No verified-claims chain on this service (see header note):
			// fall back to the service's X-Actor identity convention.
			if c := authn.DevClaimsFromHeaders(r); c != nil && c.Actor != "" {
				claims = c
			}
		}
		if claims == nil {
			next.ServeHTTP(w, r)
			return
		}
		dec := authz.Authorize(r.Context(), claims, perm, ent, class, nil)
		if mode == permify.ModeShadow {
			inproc := permify.InProcessAuthorizer{}.Authorize(r.Context(), claims, perm, ent, class, nil)
			if dec.Allowed != inproc.Allowed || dec.Err != nil {
				log.Printf("employer-portal: authz shadow %s %s (%s#%s %s): permify=%t source=%s inprocess=%t err=%v",
					r.Method, r.URL.Path, ent.Type, ent.ID, perm, dec.Allowed, dec.Source, inproc.Allowed, dec.Err)
			}
			next.ServeHTTP(w, r)
			return
		}
		// enforce
		if !dec.Allowed {
			if dec.Err != nil && class.FailClosed() {
				appx.Err(w, http.StatusServiceUnavailable, "AUTHZ_UNAVAILABLE",
					errors.New("authorization policy plane unreachable; this endpoint class is fail-closed"))
				return
			}
			appx.Err(w, http.StatusForbidden, "FORBIDDEN",
				fmt.Errorf("permify: %s on %s:%s denied", perm, ent.Type, ent.ID))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// permifyRoute classifies the employer-portal staff approval families.
// Everything else returns ok=false and keeps its existing in-handler
// checks — coverage is widened deliberately, never silently.
//
//	POST /v1/employers/{id}/penalties/settle                     -> ledger_journal#{id} post   (settle, fail-closed)
//	POST /v1/employers/{id}/pcc/applications/{appId}/review      -> employer#{id}       manage (approve, fail-closed)
//	POST /v1/employers/{id}/group-life/{policyId}/verify         -> employer#{id}       manage (approve, fail-closed)
func permifyRoute(method, path string) (perm string, ent permify.EntityRef, class permify.Class, ok bool) {
	if method != http.MethodPost {
		return "", permify.EntityRef{}, permify.ClassRead, false
	}
	s := strings.Split(strings.Trim(path, "/"), "/")
	if len(s) < 3 || s[0] != "v1" || s[1] != "employers" {
		return "", permify.EntityRef{}, permify.ClassRead, false
	}
	id := s[2]
	switch {
	// PRA s.11 penalty settlement posts WORM credits to the journal —
	// settlement decision (fail-closed).
	case len(s) == 5 && s[3] == "penalties" && s[4] == "settle":
		return "post", permify.EntityRef{Type: "ledger_journal", ID: id}, permify.ClassSettle, true
	// PenCom Clearance Certificate review (dual control in code).
	case len(s) == 7 && s[3] == "pcc" && s[4] == "applications" && s[6] == "review":
		return "manage", permify.EntityRef{Type: "employer", ID: id}, permify.ClassApprove, true
	// Group-life policy verification (PRA 2014 s.4(5)).
	case len(s) == 6 && s[3] == "group-life" && s[5] == "verify":
		return "manage", permify.EntityRef{Type: "employer", ID: id}, permify.ClassApprove, true
	}
	return "", permify.EntityRef{}, permify.ClassRead, false
}
